package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mcp-remoteaccess/internal/protocol"
)

func TestResolveTurnstileVerifyURLPriority(t *testing.T) {
	origVerify := protocol.TurnstileVerifyURL
	origDefault := protocol.DefaultServerAddr
	defer func() {
		protocol.TurnstileVerifyURL = origVerify
		protocol.DefaultServerAddr = origDefault
	}()

	protocol.DefaultServerAddr = "compile-time.example.com:20055"
	protocol.TurnstileVerifyURL = ""

	// Must use runtime ServerAddr, never hardcoded DefaultServerAddr
	got, err := ResolveTurnstileVerifyURL("runtime-override.example.com:2443", false)
	if err != nil {
		t.Fatalf("ResolveTurnstileVerifyURL failed: %v", err)
	}
	if got != "https://runtime-override.example.com:2443/auth/turnstile" {
		t.Fatalf("expected runtime server URL, got %q", got)
	}

	// Explicit TURNSTILE_VERIFY_URL takes precedence
	protocol.TurnstileVerifyURL = "https://auth.workers.dev/"
	got2, err := ResolveTurnstileVerifyURL("runtime-override.example.com:2443", false)
	if err != nil {
		t.Fatalf("ResolveTurnstileVerifyURL failed: %v", err)
	}
	if got2 != "https://auth.workers.dev/" {
		t.Fatalf("expected custom TurnstileVerifyURL, got %q", got2)
	}
}

func TestTurnstileCallbackServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	redirectURI, state, wait, cleanup, err := StartTurnstileCallbackServer(ctx)
	if err != nil {
		t.Fatalf("StartTurnstileCallbackServer failed: %v", err)
	}
	defer cleanup()

	// Wrong state must be rejected with 400
	badResp, err := http.Get(fmt.Sprintf("%s?state=wrong&token=abc&expires_at=9999999999", redirectURI))
	if err != nil {
		t.Fatalf("GET bad state failed: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for wrong state, got %d", badResp.StatusCode)
	}

	exp := time.Now().Add(24 * time.Hour).Unix()
	go func() {
		u, _ := url.Parse(redirectURI)
		q := u.Query()
		q.Set("state", state)
		q.Set("token", "temp-tok-123")
		q.Set("expires_at", fmt.Sprintf("%d", exp))
		u.RawQuery = q.Encode()
		resp, err := http.Get(u.String())
		if err == nil {
			_ = resp.Body.Close()
		}
	}()

	res, err := wait()
	if err != nil {
		t.Fatalf("wait failed: %v", err)
	}
	if res.Token != "temp-tok-123" || res.ExpiresAt != exp {
		t.Fatalf("unexpected callback result: %+v", res)
	}
}

func TestTempTokenIndependentStorageAndAutoCleanup(t *testing.T) {
	tmpDir := t.TempDir()
	configPathOverride = filepath.Join(tmpDir, "mcp-remoteaccess", "user-client.json")
	defer func() { configPathOverride = "" }()

	// Save both fixed UserKey and valid TempToken in independent slots
	futureExp := time.Now().Add(2 * time.Hour).Unix()
	err := SavePersistentConfig(PersistentConfig{
		UserKey:            "my-fixed-key",
		MachineID:          "m1",
		TempToken:          "temp-abc",
		TempTokenExpiresAt: futureExp,
	})
	if err != nil {
		t.Fatalf("SavePersistentConfig failed: %v", err)
	}

	loaded := LoadPersistentConfig()
	if loaded.UserKey != "my-fixed-key" || loaded.TempToken != "temp-abc" || loaded.TempTokenExpiresAt != futureExp {
		t.Fatalf("unexpected loaded config: %+v", loaded)
	}

	// ClearPersistentTempToken must clear ONLY TempToken and preserve UserKey
	ClearPersistentTempToken()
	afterClear := LoadPersistentConfig()
	if afterClear.UserKey != "my-fixed-key" {
		t.Fatalf("expected fixed UserKey to be preserved, got %q", afterClear.UserKey)
	}
	if afterClear.TempToken != "" || afterClear.TempTokenExpiresAt != 0 {
		t.Fatalf("expected TempToken slot to be cleared, got %+v", afterClear)
	}

	// Expired TempToken must be auto-cleaned on LoadPersistentConfig
	err = SavePersistentConfig(PersistentConfig{
		UserKey:            "my-fixed-key",
		MachineID:          "m1",
		TempToken:          "expired-tok",
		TempTokenExpiresAt: time.Now().Add(-10 * time.Second).Unix(),
	})
	if err != nil {
		t.Fatalf("SavePersistentConfig failed: %v", err)
	}
	reloaded := LoadPersistentConfig()
	if reloaded.UserKey != "my-fixed-key" {
		t.Fatalf("expected fixed UserKey to remain intact, got %q", reloaded.UserKey)
	}
	if reloaded.TempToken != "" || reloaded.TempTokenExpiresAt != 0 {
		t.Fatalf("expected expired TempToken to be auto-cleaned, got %+v", reloaded)
	}
}

func TestRefreshPersistentTempTokenExpiry(t *testing.T) {
	tmpDir := t.TempDir()
	configPathOverride = filepath.Join(tmpDir, "mcp-remoteaccess", "user-client.json")
	defer func() { configPathOverride = "" }()

	// Must NOT create config file when Save Login State is disabled
	RefreshPersistentTempTokenExpiry("temp-abc", time.Now().Add(24*time.Hour).Unix())
	if HasConfigFile() {
		t.Fatal("expected RefreshPersistentTempTokenExpiry not to create config file when absent")
	}

	initialExp := time.Now().Add(1 * time.Hour).Unix()
	if err := SavePersistentConfig(PersistentConfig{
		UserKey:            "fixed-key",
		MachineID:          "m1",
		TempToken:          "temp-abc",
		TempTokenExpiresAt: initialExp,
	}); err != nil {
		t.Fatalf("SavePersistentConfig failed: %v", err)
	}

	// Mismatched token must not update expiry
	RefreshPersistentTempTokenExpiry("other-token", time.Now().Add(24*time.Hour).Unix())
	cfg := LoadPersistentConfig()
	if cfg.TempTokenExpiresAt != initialExp {
		t.Fatalf("expected mismatched token not to update expiry, got %d want %d", cfg.TempTokenExpiresAt, initialExp)
	}

	// Matching token extends expiry while preserving fixed UserKey
	newExp := time.Now().Add(24 * time.Hour).Unix()
	RefreshPersistentTempTokenExpiry("temp-abc", newExp)
	cfg = LoadPersistentConfig()
	if cfg.UserKey != "fixed-key" || cfg.TempToken != "temp-abc" || cfg.TempTokenExpiresAt != newExp {
		t.Fatalf("unexpected config after refresh: %+v", cfg)
	}
}

func TestTempToken401TriggersFatalErrorAndClearsSlot(t *testing.T) {
	tmpDir := t.TempDir()
	configPathOverride = filepath.Join(tmpDir, "mcp-remoteaccess", "user-client.json")
	defer func() { configPathOverride = "" }()

	futureExp := time.Now().Add(1 * time.Hour).Unix()
	if err := SavePersistentConfig(PersistentConfig{
		UserKey:            "fixed-key-keep",
		MachineID:          "m1",
		TempToken:          "revoked-temp-token",
		TempTokenExpiresAt: futureExp,
	}); err != nil {
		t.Fatalf("SavePersistentConfig failed: %v", err)
	}

	var attempts int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer ts.Close()

	var expiredCallbackFired int32
	client := NewClient(ClientOptions{
		ServerAddr:         ts.URL,
		UserKey:            "fixed-key-keep",
		TempToken:          "revoked-temp-token",
		TempTokenExpiresAt: futureExp,
		UseTempToken:       true,
		AutoUpdate:         false,
		Insecure:           true,
		NoProxy:            true,
		Logger:             log.New(io.Discard, "", 0),
		OnTempTokenExpired: func() {
			atomic.StoreInt32(&expiredCallbackFired, 1)
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := client.Run(ctx)
	if !IsFatalError(err) {
		t.Fatalf("expected FatalError on 401 with temp token, got: %v", err)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "temporary") {
		t.Fatalf("expected temporary token expiry message, got: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("expected client to stop immediately without reconnecting (1 attempt), got %d", got)
	}
	if atomic.LoadInt32(&expiredCallbackFired) != 1 {
		t.Fatal("expected OnTempTokenExpired callback to be invoked")
	}

	// Disk config must have temp token cleared while preserving fixed UserKey
	cfg := LoadPersistentConfig()
	if cfg.UserKey != "fixed-key-keep" {
		t.Fatalf("expected fixed UserKey to be preserved on disk, got %q", cfg.UserKey)
	}
	if cfg.TempToken != "" || cfg.TempTokenExpiresAt != 0 {
		t.Fatalf("expected temp token slot on disk to be cleared, got %+v", cfg)
	}
}

func TestRestartStateHandoffWithTempToken(t *testing.T) {
	origEnv := os.Getenv(handoffStateEnv)
	defer func() {
		if origEnv == "" {
			_ = os.Unsetenv(handoffStateEnv)
		} else {
			_ = os.Setenv(handoffStateEnv, origEnv)
		}
	}()

	state := RestartState{
		ServerAddr:         "example.com:20055",
		UserKey:            "fixed-key",
		TempToken:          "temp-token-xyz",
		TempTokenExpiresAt: time.Now().Add(12 * time.Hour).Unix(),
		UsingTempToken:     true,
		MachineID:          "node-1",
	}
	env := buildHandoffEnv(nil, state)
	var raw string
	for _, e := range env {
		if strings.HasPrefix(e, handoffStateEnv+"=") {
			raw = strings.TrimPrefix(e, handoffStateEnv+"=")
		}
	}
	_ = os.Setenv(handoffStateEnv, raw)
	got := ConsumeRestartState()
	if got == nil || *got != state {
		t.Fatalf("handoff mismatch: got %+v, want %+v", got, state)
	}
}

func TestRunCLITurnstileAuthManualFlow(t *testing.T) {
	origVerify := protocol.TurnstileVerifyURL
	defer func() { protocol.TurnstileVerifyURL = origVerify }()
	protocol.TurnstileVerifyURL = ""

	var out bytes.Buffer
	in := strings.NewReader("\n  cli-temp-token-123  \n")
	res, err := RunCLITurnstileAuth(context.Background(), "relay.example.com:20055", false, in, &out)
	if err != nil {
		t.Fatalf("RunCLITurnstileAuth failed: %v", err)
	}
	if res.Token != "cli-temp-token-123" {
		t.Fatalf("expected trimmed token cli-temp-token-123, got %q", res.Token)
	}
	if res.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("expected future ExpiresAt, got %d", res.ExpiresAt)
	}
	if !strings.Contains(out.String(), "https://relay.example.com:20055/auth/turnstile") {
		t.Fatalf("expected verify URL in prompt output, got:\n%s", out.String())
	}

	// Custom TurnstileVerifyURL takes precedence
	protocol.TurnstileVerifyURL = "https://auth.example.com/"
	out.Reset()
	res2, err := RunCLITurnstileAuth(context.Background(), "relay.example.com:20055", false, strings.NewReader("tok-2\n"), &out)
	if err != nil {
		t.Fatalf("RunCLITurnstileAuth with custom verify URL failed: %v", err)
	}
	if res2.Token != "tok-2" {
		t.Fatalf("expected tok-2, got %q", res2.Token)
	}
	if !strings.Contains(out.String(), "https://auth.example.com/") {
		t.Fatalf("expected custom verify URL in output, got:\n%s", out.String())
	}

	// EOF with no token must return error
	out.Reset()
	if _, err := RunCLITurnstileAuth(context.Background(), "relay.example.com:20055", false, strings.NewReader(""), &out); err == nil {
		t.Fatal("expected error on EOF with no token")
	}
}
