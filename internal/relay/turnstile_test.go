package relay

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"mcp-remoteaccess/internal/dev"
	"mcp-remoteaccess/internal/protocol"
)

func TestValidateLoopbackRedirectURI(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:12345/callback",
		"http://localhost:8080/cb",
		"http://LOCALHOST:1/a/b?x=1",
	}
	for _, raw := range valid {
		if _, err := ValidateLoopbackRedirectURI(raw); err != nil {
			t.Fatalf("expected valid redirect_uri %q, got error: %v", raw, err)
		}
	}

	invalid := []string{
		"",
		"https://127.0.0.1:8080/callback",
		"http://127.0.0.1/callback",
		"http://localhost/callback",
		"http://evil.com:8080/callback",
		"http://127.0.0.1@evil.com:8080/callback",
		"http://127.0.0.1.evil.com:8080/callback",
		"javascript:alert(1)",
		"http://127.0.0.1:99999/callback",
	}
	for _, raw := range invalid {
		if _, err := ValidateLoopbackRedirectURI(raw); err == nil {
			t.Fatalf("expected invalid redirect_uri %q to be rejected", raw)
		}
	}
}

func TestOpenPairingLimitsAndDisabled(t *testing.T) {
	disabledSrv := NewServer(Config{
		UserKey: "u-key",
		DevKey:  "d-key",
		Logger:  log.New(io.Discard, "", 0),
	})
	if _, err := disabledSrv.OpenPairing(1, 5); err == nil {
		t.Fatal("expected OpenPairing to fail when TurnstileSecret is empty")
	}

	srv := NewServer(Config{
		UserKey:          "u-key",
		DevKey:           "d-key",
		TurnstileSecret:  "test-secret",
		TurnstileSiteKey: "test-site-key",
		Logger:           log.New(io.Discard, "", 0),
	})
	if _, err := srv.OpenPairing(MaxPairingDevices+1, 5); err == nil {
		t.Fatal("expected error when max_devices exceeds hard limit")
	}
	if _, err := srv.OpenPairing(1, MaxPairingWindowMinutes+1); err == nil {
		t.Fatal("expected error when window_minutes exceeds hard limit")
	}
	res, err := srv.OpenPairing(0, 0)
	if err != nil {
		t.Fatalf("expected default OpenPairing to succeed, got: %v", err)
	}
	if res.MaxDevices != DefaultPairingDevices || res.WindowMinutes != DefaultPairingWindowMinutes || res.Remaining != DefaultPairingDevices {
		t.Fatalf("unexpected default OpenPairing response: %+v", res)
	}
}

func TestTurnstilePageDisabledVsClosedWPS(t *testing.T) {
	// 1. Disabled server must reject GET /auth/turnstile
	disabledSrv := NewServer(Config{
		UserKey: "u-key",
		DevKey:  "d-key",
		Logger:  log.New(io.Discard, "", 0),
	})
	req := httptest.NewRequest(http.MethodGet, "/auth/turnstile?redirect_uri=http://127.0.0.1:9999/callback&state=abc", nil)
	rec := httptest.NewRecorder()
	disabledSrv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when Turnstile is disabled, got %d", rec.Code)
	}

	// 2. Enabled server with CLOSED WPS window must still render Turnstile page (200)
	srv := NewServer(Config{
		UserKey:          "u-key",
		DevKey:           "d-key",
		TurnstileSecret:  "test-secret",
		TurnstileSiteKey: "site-key-123",
		Logger:           log.New(io.Discard, "", 0),
	})
	req2 := httptest.NewRequest(http.MethodGet, "/auth/turnstile?redirect_uri=http://127.0.0.1:9999/callback&state=abc", nil)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 for Turnstile page even when WPS is closed, got %d", rec2.Code)
	}
	if !strings.Contains(rec2.Body.String(), "site-key-123") {
		t.Fatalf("expected rendered page to inject siteKey")
	}
}

func TestTurnstileExchangeAtomicOrderIPAndTempToken(t *testing.T) {
	var lastRemoteIP string
	var allowVerify bool

	mockCF := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		lastRemoteIP = r.FormValue("remoteip")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": allowVerify,
		})
	}))
	defer mockCF.Close()

	srv := NewServer(Config{
		UserKey:                 "fixed-user-key",
		DevKey:                  "fixed-dev-key",
		TurnstileSecret:         "secret-xyz",
		TurnstileSiteKey:        "site-xyz",
		TurnstileVerifyEndpoint: mockCF.URL,
		TurnstileHTTPClient:     mockCF.Client(),
		Logger:                  log.New(io.Discard, "", 0),
	})

	// Open WPS for 1 device
	if _, err := srv.OpenPairing(1, 5); err != nil {
		t.Fatalf("OpenPairing failed: %v", err)
	}

	postExchange := func(cfResp, cfIP, xff string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{
			"cf-turnstile-response": cfResp,
		})
		req := httptest.NewRequest(http.MethodPost, "/auth/turnstile/exchange", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if cfIP != "" {
			req.Header.Set("CF-Connecting-IP", cfIP)
		}
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Open redirect attempt on GET /auth/turnstile must be blocked
	recEvil := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recEvil, httptest.NewRequest(http.MethodGet, "/auth/turnstile?redirect_uri=http://evil.com:8080/steal&state=st1", nil))
	if recEvil.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for open redirect attempt on /auth/turnstile, got %d", recEvil.Code)
	}

	// 2. Failed siteverify must NOT consume the 1 remaining WPS slot
	allowVerify = false
	recBadCF := postExchange("bad-cf-token", "203.0.113.10", "198.51.100.2, 10.0.0.1")
	if recBadCF.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for failed siteverify, got %d", recBadCF.Code)
	}
	if lastRemoteIP != "203.0.113.10" {
		t.Fatalf("expected CF-Connecting-IP to take priority, got %q", lastRemoteIP)
	}

	// 3. Valid siteverify must succeed, decrement slot, return JSON with token+expires_at
	allowVerify = true
	recOK := postExchange("valid-cf-token", "", "198.51.100.5, 10.0.0.1")
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 JSON on valid exchange, got %d: %s", recOK.Code, recOK.Body.String())
	}
	if lastRemoteIP != "198.51.100.5" {
		t.Fatalf("expected X-Forwarded-For first IP when CF-Connecting-IP absent, got %q", lastRemoteIP)
	}

	var exchangeRes struct {
		OK        bool   `json:"ok"`
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.NewDecoder(recOK.Body).Decode(&exchangeRes); err != nil {
		t.Fatalf("decode exchange JSON failed: %v", err)
	}
	tempToken := exchangeRes.Token
	if !exchangeRes.OK || tempToken == "" {
		t.Fatalf("missing token in exchange JSON: %+v", exchangeRes)
	}
	if exchangeRes.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("invalid expires_at %d", exchangeRes.ExpiresAt)
	}

	// 4. Temp token AND fixed UserKey must both pass checkUserAuth
	authReqTemp := httptest.NewRequest(http.MethodGet, "/ws/user", nil)
	authReqTemp.Header.Set(protocol.HeaderUserKey, tempToken)
	if !srv.checkUserAuth(authReqTemp) {
		t.Fatal("expected issued temp token to pass checkUserAuth")
	}
	authReqFixed := httptest.NewRequest(http.MethodGet, "/ws/user", nil)
	authReqFixed.Header.Set(protocol.HeaderUserKey, "fixed-user-key")
	if !srv.checkUserAuth(authReqFixed) {
		t.Fatal("expected fixed UserKey to still pass checkUserAuth")
	}

	// 5. Slot was 1, so a second exchange must be rejected as exhausted
	recExhausted := postExchange("valid-cf-token-2", "", "")
	if recExhausted.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when WPS slots exhausted, got %d", recExhausted.Code)
	}

	// 6. Expired offline temp token must fail checkUserAuth
	srv.tempTokenMu.Lock()
	srv.tempTokens[tempToken].expiresAt = time.Now().Add(-1 * time.Second)
	srv.tempTokenMu.Unlock()
	if srv.checkUserAuth(authReqTemp) {
		t.Fatal("expected expired temp token to fail checkUserAuth")
	}
}

func TestTempTokenRetainedWhileOnlineAndExpires24hAfterOffline(t *testing.T) {
	srv := NewServer(Config{
		UserKey: "fixed-user-key",
		DevKey:  "fixed-dev-key",
		Logger:  log.New(io.Discard, "", 0),
	})

	tok, _ := srv.issueTempToken()
	authReq := httptest.NewRequest(http.MethodGet, "/update/manifest", nil)
	authReq.Header.Set(protocol.HeaderUserKey, tok)

	// Device comes online (session 1)
	if !srv.acquireTempTokenSession(tok) {
		t.Fatal("expected acquireTempTokenSession to succeed for fresh token")
	}

	// Simulate device staying online past initial 24h expiry
	srv.tempTokenMu.Lock()
	srv.tempTokens[tok].expiresAt = time.Now().Add(-2 * time.Hour)
	srv.tempTokenMu.Unlock()

	// While online, token must stay valid and must not be evicted by new token issuance
	if !srv.checkUserAuth(authReq) {
		t.Fatal("expected online temp token to remain valid past initial 24h")
	}
	_, _ = srv.issueTempToken()
	if !srv.checkUserAuth(authReq) {
		t.Fatal("expected online temp token not to be evicted during sweep")
	}

	// Overlapping reconnect (session 2 joins while session 1 is still closing)
	if !srv.acquireTempTokenSession(tok) {
		t.Fatal("expected overlapping reconnect with online temp token to succeed")
	}
	// Session 1 closes: still 1 active connection
	srv.releaseTempTokenSession(tok)
	srv.tempTokenMu.Lock()
	if srv.tempTokens[tok].activeConns != 1 {
		srv.tempTokenMu.Unlock()
		t.Fatalf("expected activeConns=1 after first session closes, got %d", srv.tempTokens[tok].activeConns)
	}
	srv.tempTokenMu.Unlock()

	// Last session closes: device is now offline, expiry resets to ~now + 24h
	beforeOffline := time.Now()
	srv.releaseTempTokenSession(tok)
	afterOffline := time.Now()

	srv.tempTokenMu.Lock()
	st, ok := srv.tempTokens[tok]
	if !ok {
		srv.tempTokenMu.Unlock()
		t.Fatal("expected temp token to remain after going offline")
	}
	if st.activeConns != 0 {
		srv.tempTokenMu.Unlock()
		t.Fatalf("expected activeConns=0 after disconnect, got %d", st.activeConns)
	}
	minExp := beforeOffline.Add(TempTokenTTL - time.Second)
	maxExp := afterOffline.Add(TempTokenTTL + time.Second)
	if st.expiresAt.Before(minExp) || st.expiresAt.After(maxExp) {
		gotExp := st.expiresAt
		srv.tempTokenMu.Unlock()
		t.Fatalf("expected offline expiry near now+24h (%s..%s), got %s", minExp, maxExp, gotExp)
	}
	srv.tempTokenMu.Unlock()

	// Device can still reconnect within 24h after going offline
	if !srv.checkUserAuth(authReq) {
		t.Fatal("expected temp token to remain valid within 24h after going offline")
	}

	// Once 24h offline elapses, token is rejected and destroyed
	srv.tempTokenMu.Lock()
	srv.tempTokens[tok].expiresAt = time.Now().Add(-1 * time.Second)
	srv.tempTokenMu.Unlock()

	if srv.checkUserAuth(authReq) {
		t.Fatal("expected temp token to fail after 24h offline")
	}
	srv.tempTokenMu.Lock()
	_, stillExists := srv.tempTokens[tok]
	srv.tempTokenMu.Unlock()
	if stillExists {
		t.Fatal("expected expired offline temp token to be deleted from memory")
	}
}

func TestOpenPairingViaMCPAndDevSession(t *testing.T) {
	srv := NewServer(Config{
		UserKey:          "u-key",
		DevKey:           "d-key",
		EnableMCP:        true,
		TurnstileSecret:  "secret-1",
		TurnstileSiteKey: "site-1",
		Logger:           log.New(io.Discard, "", 0),
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Path 1: Server-side HTTP MCP (/mcp)
	callBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"open_pairing","arguments":{"max_devices":2,"window_minutes":10}}}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewBufferString(callBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(protocol.HeaderDevKey, "d-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /mcp, got %d", resp.StatusCode)
	}
	var rpcResp struct {
		Result dev.MCPCallToolResult `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		t.Fatalf("decode /mcp response failed: %v", err)
	}
	if rpcResp.Result.IsError || len(rpcResp.Result.Content) == 0 || !strings.Contains(rpcResp.Result.Content[0].Text, "Max devices:    2") {
		t.Fatalf("unexpected /mcp open_pairing result: %+v", rpcResp.Result)
	}

	// Path 2: dev-client Session over Yamux StreamTypeOpenPairing
	devSess := dev.NewSession(dev.SessionConfig{
		ServerAddr: ts.URL,
		DevKey:     "d-key",
		Insecure:   true,
		NoProxy:    true,
		Logger:     log.New(io.Discard, "", 0),
	})
	defer devSess.Close()

	text, meta, err := devSess.OpenPairing(3, 8)
	if err != nil {
		t.Fatalf("dev.Session.OpenPairing failed: %v", err)
	}
	if !strings.Contains(text, "Max devices:    3") || meta["window_minutes"] != 8 {
		t.Fatalf("unexpected dev.Session.OpenPairing output: text=%q meta=%+v", text, meta)
	}
}

func TestTurnstileDirectPageAndCORSJSONExchange(t *testing.T) {
	cfServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		ok := r.FormValue("response") == "good-cf-token"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success":     ok,
			"error-codes": []string{},
		})
	}))
	defer cfServer.Close()

	srv := NewServer(Config{
		UserKey:                 "fixed-user-key",
		DevKey:                  "fixed-dev-key",
		TurnstileSecret:         "secret-1",
		TurnstileSiteKey:        "site-1",
		TurnstileVerifyEndpoint: cfServer.URL,
		TurnstileHTTPClient:     cfServer.Client(),
		Logger:                  log.New(io.Discard, "", 0),
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. GET /auth/turnstile (no params) renders page cleanly even before WPS is opened
	pageResp, err := http.Get(ts.URL + "/auth/turnstile")
	if err != nil {
		t.Fatalf("GET turnstile page failed: %v", err)
	}
	pageBody, _ := io.ReadAll(pageResp.Body)
	_ = pageResp.Body.Close()
	if pageResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for GET /auth/turnstile, got %d: %s", pageResp.StatusCode, string(pageBody))
	}

	// Open WPS pairing window with 1 slot
	if _, err := srv.OpenPairing(1, 5); err != nil {
		t.Fatalf("OpenPairing failed: %v", err)
	}

	// 2. Bad Turnstile token must fail with 403 JSON and NOT consume the WPS slot
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/auth/turnstile/exchange", strings.NewReader(`{"cf-turnstile-response":"bad-token"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("POST bad exchange failed: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for bad turnstile token, got %d", badResp.StatusCode)
	}

	// 3. CORS preflight (OPTIONS) and JSON POST from external Workers origin
	optReq, _ := http.NewRequest(http.MethodOptions, ts.URL+"/auth/turnstile/exchange", nil)
	optReq.Header.Set("Origin", "https://auth.workers.dev")
	optReq.Header.Set("Access-Control-Request-Method", "POST")
	optReq.Header.Set("Access-Control-Request-Headers", "content-type")
	optResp, err := http.DefaultClient.Do(optReq)
	if err != nil {
		t.Fatalf("OPTIONS /auth/turnstile/exchange failed: %v", err)
	}
	_ = optResp.Body.Close()
	if optResp.StatusCode != http.StatusNoContent || optResp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("unexpected CORS preflight response: status=%d allow-origin=%q", optResp.StatusCode, optResp.Header.Get("Access-Control-Allow-Origin"))
	}

	// Good Turnstile token via JSON CORS POST returns 200 JSON with valid temp token and consumes slot
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/auth/turnstile/exchange", strings.NewReader(`{"cf-turnstile-response":"good-cf-token"}`))
	req.Header.Set("Origin", "https://auth.workers.dev")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	goodResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST good exchange failed: %v", err)
	}
	defer goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK || goodResp.Header.Get("Access-Control-Allow-Origin") != "*" {
		b, _ := io.ReadAll(goodResp.Body)
		t.Fatalf("expected 200 + CORS for good exchange, got %d (allow-origin=%q): %s", goodResp.StatusCode, goodResp.Header.Get("Access-Control-Allow-Origin"), string(b))
	}
	var out struct {
		OK        bool   `json:"ok"`
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.NewDecoder(goodResp.Body).Decode(&out); err != nil {
		t.Fatalf("decode exchange JSON failed: %v", err)
	}
	if !out.OK || out.Token == "" || out.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("unexpected exchange output: %+v", out)
	}
	if !srv.validateTempToken(out.Token) {
		t.Fatal("expected issued temp token to be valid on relay-server")
	}
}
