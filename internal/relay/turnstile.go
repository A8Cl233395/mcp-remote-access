package relay

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"mcp-remoteaccess/internal/protocol"
)

//go:embed webdist/turnstile.html
var turnstilePageHTML string

const (
	defaultTurnstileVerifyEndpoint = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	MaxPairingDevices              = 5
	MaxPairingWindowMinutes        = 15
	DefaultPairingDevices          = 1
	DefaultPairingWindowMinutes    = 5
	TempTokenTTL                   = 24 * time.Hour
	relayConfigPlaceholder         = "<!--__RELAY_CONFIG__-->"
)

func (s *Server) turnstileSiteKey() string {
	if s.cfg.TurnstileSiteKey != "" {
		return s.cfg.TurnstileSiteKey
	}
	return protocol.TurnstileSiteKey
}

func (s *Server) turnstileVerifyEndpoint() string {
	if s.cfg.TurnstileVerifyEndpoint != "" {
		return s.cfg.TurnstileVerifyEndpoint
	}
	return defaultTurnstileVerifyEndpoint
}

func (s *Server) turnstileEnabled() bool {
	return strings.TrimSpace(s.cfg.TurnstileSecret) != ""
}

// OpenPairing opens or resets the in-memory WPS pairing window with hard upper bounds.
func (s *Server) OpenPairing(maxDevices, windowMinutes int) (protocol.OpenPairingResponse, error) {
	if !s.turnstileEnabled() {
		return protocol.OpenPairingResponse{}, fmt.Errorf("turnstile passwordless authentication is not enabled on relay-server (-turnstile-secret not configured)")
	}
	if maxDevices == 0 {
		maxDevices = DefaultPairingDevices
	}
	if windowMinutes == 0 {
		windowMinutes = DefaultPairingWindowMinutes
	}
	if maxDevices < 1 || maxDevices > MaxPairingDevices {
		return protocol.OpenPairingResponse{}, fmt.Errorf("max_devices must be between 1 and %d (got %d)", MaxPairingDevices, maxDevices)
	}
	if windowMinutes < 1 || windowMinutes > MaxPairingWindowMinutes {
		return protocol.OpenPairingResponse{}, fmt.Errorf("window_minutes must be between 1 and %d (got %d)", MaxPairingWindowMinutes, windowMinutes)
	}

	expiresAt := time.Now().Add(time.Duration(windowMinutes) * time.Minute)
	s.wpsMu.Lock()
	s.wpsExpiresAt = expiresAt
	s.wpsRemaining = maxDevices
	s.wpsMu.Unlock()

	s.cfg.Logger.Printf("WPS pairing window opened: max_devices=%d window_minutes=%d expires_at=%s",
		maxDevices, windowMinutes, expiresAt.Format(time.RFC3339))

	return protocol.OpenPairingResponse{
		MaxDevices:    maxDevices,
		Remaining:     maxDevices,
		WindowMinutes: windowMinutes,
		ExpiresAt:     expiresAt.Unix(),
	}, nil
}

func (s *Server) consumePairingSlot() bool {
	now := time.Now()
	s.wpsMu.Lock()
	defer s.wpsMu.Unlock()
	if s.wpsRemaining <= 0 || !now.Before(s.wpsExpiresAt) {
		s.wpsRemaining = 0
		return false
	}
	s.wpsRemaining--
	return true
}

func (s *Server) issueTempToken() (string, time.Time) {
	tok := randomHex(32)
	now := time.Now()
	expiresAt := now.Add(TempTokenTTL)

	s.tempTokenMu.Lock()
	for k, st := range s.tempTokens {
		if st.activeConns <= 0 && !now.Before(st.expiresAt) {
			delete(s.tempTokens, k)
		}
	}
	s.tempTokens[tok] = &tempTokenState{
		activeConns: 0,
		expiresAt:   expiresAt,
	}
	s.tempTokenMu.Unlock()

	return tok, expiresAt
}

func (s *Server) validateTempToken(token string) bool {
	if token == "" {
		return false
	}
	now := time.Now()
	s.tempTokenMu.Lock()
	defer s.tempTokenMu.Unlock()
	st, ok := s.tempTokens[token]
	if !ok {
		return false
	}
	if st.activeConns > 0 {
		return true
	}
	if !now.Before(st.expiresAt) {
		delete(s.tempTokens, token)
		return false
	}
	return true
}

func (s *Server) acquireTempTokenSession(token string) bool {
	if token == "" {
		return false
	}
	now := time.Now()
	s.tempTokenMu.Lock()
	defer s.tempTokenMu.Unlock()
	st, ok := s.tempTokens[token]
	if !ok {
		return false
	}
	if st.activeConns <= 0 && !now.Before(st.expiresAt) {
		delete(s.tempTokens, token)
		return false
	}
	st.activeConns++
	return true
}

func (s *Server) releaseTempTokenSession(token string) {
	if token == "" {
		return
	}
	now := time.Now()
	s.tempTokenMu.Lock()
	defer s.tempTokenMu.Unlock()
	st, ok := s.tempTokens[token]
	if !ok {
		return
	}
	if st.activeConns > 0 {
		st.activeConns--
	}
	if st.activeConns == 0 {
		st.expiresAt = now.Add(TempTokenTTL)
	}
}

// ValidateLoopbackRedirectURI strictly allows only http://127.0.0.1:<port>/... or http://localhost:<port>/...
// to prevent Open Redirect / token phishing.
func ValidateLoopbackRedirectURI(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("missing redirect_uri")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid redirect_uri")
	}
	if u.Scheme != "http" {
		return nil, fmt.Errorf("redirect_uri must use http scheme")
	}
	if u.User != nil {
		return nil, fmt.Errorf("redirect_uri must not contain userinfo")
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" {
		return nil, fmt.Errorf("redirect_uri host must be 127.0.0.1 or localhost")
	}
	portStr := u.Port()
	if portStr == "" {
		return nil, fmt.Errorf("redirect_uri must specify an explicit port")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("redirect_uri port is invalid")
	}
	return u, nil
}

// ExtractClientIP prioritizes CF-Connecting-IP (Cloudflare Proxy), then X-Forwarded-For, then RemoteAddr.
func ExtractClientIP(r *http.Request) string {
	if cfIP := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cfIP != "" {
		return cfIP
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		if first := strings.TrimSpace(parts[0]); first != "" {
			return first
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (s *Server) verifyTurnstileToken(ctx context.Context, cfToken, remoteIP string) (bool, string, error) {
	form := url.Values{}
	form.Set("secret", s.cfg.TurnstileSecret)
	form.Set("response", cfToken)
	if remoteIP != "" {
		form.Set("remoteip", remoteIP)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.turnstileVerifyEndpoint(), strings.NewReader(form.Encode()))
	if err != nil {
		return false, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	httpClient := s.cfg.TurnstileHTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()

	var result struct {
		Success    bool     `json:"success"`
		ErrorCodes []string `json:"error-codes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, "", err
	}
	if !result.Success {
		return false, strings.Join(result.ErrorCodes, ", "), nil
	}
	return true, "", nil
}

func renderTurnstileHTML(cfg map[string]any) string {
	b, _ := json.Marshal(cfg)
	// Prevent </script> injection inside inline script block
	safeJSON := strings.ReplaceAll(string(b), "<", `\u003c`)
	inject := fmt.Sprintf("<script>window.__RELAY_CONFIG__=%s;</script>", safeJSON)
	if strings.Contains(turnstilePageHTML, relayConfigPlaceholder) {
		return strings.Replace(turnstilePageHTML, relayConfigPlaceholder, inject, 1)
	}
	return inject + turnstilePageHTML
}

func (s *Server) writeTurnstileError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	accept := strings.ToLower(r.Header.Get("Accept"))
	if strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html") {
		writeJSON(w, status, map[string]any{
			"ok":    false,
			"error": msg,
		})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(renderTurnstileHTML(map[string]any{
		"error": msg,
	})))
}

func (s *Server) handleTurnstilePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.turnstileEnabled() {
		s.writeTurnstileError(w, r, http.StatusForbidden, "服务端未启用 Turnstile 免密认证（未配置 -turnstile-secret）。")
		return
	}
	siteKey := s.turnstileSiteKey()
	if siteKey == "" {
		s.writeTurnstileError(w, r, http.StatusForbidden, "服务端未嵌入 Turnstile Site Key，无法提供自托管验证页。")
		return
	}

	redirectURI := strings.TrimSpace(r.URL.Query().Get("redirect_uri"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if redirectURI != "" || state != "" {
		if _, err := ValidateLoopbackRedirectURI(redirectURI); err != nil {
			s.writeTurnstileError(w, r, http.StatusBadRequest, fmt.Sprintf("无效的回调地址：%v", err))
			return
		}
		if state == "" {
			s.writeTurnstileError(w, r, http.StatusBadRequest, "缺少 state 参数，请从客户端重新发起免密认证。")
			return
		}
	}

	// Intentionally render Turnstile even when WPS window is closed, so external callers cannot probe window state;
	// WPS window check is enforced uniformly in POST /auth/turnstile/exchange after siteverify.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(renderTurnstileHTML(map[string]any{
		"siteKey":     siteKey,
		"exchangeUrl": "/auth/turnstile/exchange",
	})))
}

func writeTurnstileJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]any{
		"ok":    false,
		"error": msg,
	})
}

func (s *Server) handleTurnstileExchange(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.turnstileEnabled() {
		writeTurnstileJSONError(w, http.StatusForbidden, "服务端未启用 Turnstile 免密认证（未配置 -turnstile-secret）。")
		return
	}

	var cfToken string
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var body struct {
			CFToken string `json:"cf-turnstile-response"`
			Token   string `json:"token"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&body); err != nil {
			writeTurnstileJSONError(w, http.StatusBadRequest, "请求格式错误。")
			return
		}
		cfToken = strings.TrimSpace(body.CFToken)
		if cfToken == "" {
			cfToken = strings.TrimSpace(body.Token)
		}
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
		if err := r.ParseForm(); err != nil {
			writeTurnstileJSONError(w, http.StatusBadRequest, "表单解析失败。")
			return
		}
		cfToken = strings.TrimSpace(r.FormValue("cf-turnstile-response"))
	}

	if cfToken == "" {
		writeTurnstileJSONError(w, http.StatusBadRequest, "缺少 Turnstile 验证凭证，请重试。")
		return
	}

	// Step 1: Always verify with Cloudflare Turnstile BEFORE touching WPS remaining slots
	remoteIP := ExtractClientIP(r)
	ok, errCodes, err := s.verifyTurnstileToken(r.Context(), cfToken, remoteIP)
	if err != nil {
		s.cfg.Logger.Printf("turnstile siteverify request failed: %v", err)
		writeTurnstileJSONError(w, http.StatusBadGateway, "Turnstile 校验服务暂时不可用，请稍后重试。")
		return
	}
	if !ok {
		s.cfg.Logger.Printf("turnstile siteverify rejected: remoteip=%s codes=%s", remoteIP, errCodes)
		writeTurnstileJSONError(w, http.StatusForbidden, "人机验证未通过，请返回重试。")
		return
	}

	// Step 2: Atomically check & decrement WPS window slot
	if !s.consumePairingSlot() {
		writeTurnstileJSONError(w, http.StatusForbidden, "当前未开启 WPS 免密配对窗口，或配对名额已用完，请联系管理员开启后重试。")
		return
	}

	// Step 3: Issue in-memory temp token (retained while online, destroyed 24h after offline)
	token, expiresAt := s.issueTempToken()
	s.cfg.Logger.Printf("issued temporary user token via Turnstile+WPS (remoteip=%s, offline_ttl=%s, initial_expires_at=%s)",
		remoteIP, TempTokenTTL, expiresAt.Format(time.RFC3339))

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"token":      token,
		"expires_at": expiresAt.Unix(),
	})
}
