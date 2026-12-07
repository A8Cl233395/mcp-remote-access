package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"mcp-remoteaccess/internal/protocol"
)

const turnstileCallbackTimeout = 5 * time.Minute

type TurnstileAuthResult struct {
	Token     string `json:"token"`
	ExpiresAt int64  `json:"expires_at"`
}

// ResolveTurnstileVerifyURL returns the verification page URL to open in the system browser.
// If protocol.TurnstileVerifyURL is set at build time, it takes precedence; otherwise it constructs
// <runtime ServerAddr>/auth/turnstile using the active ServerAddr (never hardcoded DefaultServerAddr).
func ResolveTurnstileVerifyURL(serverAddr string, insecure bool) (string, error) {
	if custom := strings.TrimSpace(protocol.TurnstileVerifyURL); custom != "" {
		return custom, nil
	}
	base, err := NormalizeHTTPBaseURLWithInsecure(serverAddr, insecure)
	if err != nil {
		return "", err
	}
	return base + "/auth/turnstile", nil
}

// BuildTurnstileAuthURL appends redirect_uri and state query parameters to verifyURL.
func BuildTurnstileAuthURL(verifyURL, redirectURI, state string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(verifyURL))
	if err != nil {
		return "", fmt.Errorf("invalid verify URL %q: %w", verifyURL, err)
	}
	q := u.Query()
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// RunCLITurnstileAuth prints the verification URL without opening a browser and reads
// the temporary token pasted back by the user from in.
func RunCLITurnstileAuth(ctx context.Context, serverAddr string, insecure bool, in io.Reader, out io.Writer) (TurnstileAuthResult, error) {
	verifyURL, err := ResolveTurnstileVerifyURL(serverAddr, insecure)
	if err != nil {
		return TurnstileAuthResult{}, err
	}

	fmt.Fprintf(out, "[user-client] 请在浏览器中打开以下链接完成免密验证（支持本机或其他设备）：\n  %s\n", verifyURL)
	fmt.Fprintf(out, "[user-client] 验证完成后，请将页面显示的临时令牌粘贴到下方并回车（Ctrl+C 取消）：\n")

	type lineResult struct {
		line string
		err  error
	}
	reader := bufio.NewReader(in)
	readLine := func() (string, error) {
		ch := make(chan lineResult, 1)
		go func() {
			s, rerr := reader.ReadString('\n')
			ch <- lineResult{line: s, err: rerr}
		}()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case res := <-ch:
			return res.line, res.err
		}
	}

	for {
		fmt.Fprint(out, "Token: ")
		line, rerr := readLine()
		token := strings.TrimSpace(line)
		if token != "" {
			return TurnstileAuthResult{
				Token:     token,
				ExpiresAt: time.Now().Add(tempTokenOfflineTTL).Unix(),
			}, nil
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return TurnstileAuthResult{}, fmt.Errorf("no temporary token provided")
			}
			return TurnstileAuthResult{}, rerr
		}
		fmt.Fprintf(out, "[user-client] 令牌不能为空，请重新粘贴（或按 Ctrl+C 取消）。\n")
	}
}

// OpenSystemBrowser launches the OS default web browser without CGo (Win7+ compatible).
func OpenSystemBrowser(targetURL string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL).Start()
	case "darwin":
		return exec.Command("open", targetURL).Start()
	default:
		return exec.Command("xdg-open", targetURL).Start()
	}
}

func randomStateHex() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

const callbackSuccessHTML = `<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>认证成功</title>
<style>:root{--bg:#f8f8f8;--card:#ffffff;--bd:#e5e5e5;--fg:#3b3b3b;--muted:#767676;--ok:#107c10}@media(prefers-color-scheme:dark){:root{--bg:#181818;--card:#1f1f1f;--bd:#2b2b2b;--fg:#cccccc;--muted:#9d9d9d;--ok:#3fb950}}*{box-sizing:border-box;border-radius:0}body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:var(--bg);margin:0;padding:48px 16px;color:var(--fg)}.panel{max-width:400px;margin:0 auto;background:var(--card);border:1px solid var(--bd);border-top:2px solid var(--ok);padding:20px 24px}h2{margin:0 0 8px;color:var(--ok);font-size:15px;font-weight:600}p{margin:0;color:var(--muted);font-size:13px;line-height:1.5}</style>
</head><body><div class="panel"><h2>免密认证成功</h2><p>已将临时访问令牌同步到本地客户端，您现在可以关闭此页面。</p></div></body></html>`

func callbackErrorHTML(msg string) string {
	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>认证失败</title>
<style>:root{--bg:#f8f8f8;--card:#ffffff;--bd:#e5e5e5;--fg:#3b3b3b;--muted:#767676;--err:#c53030}@media(prefers-color-scheme:dark){:root{--bg:#181818;--card:#1f1f1f;--bd:#2b2b2b;--fg:#cccccc;--muted:#9d9d9d;--err:#f85149}}*{box-sizing:border-box;border-radius:0}body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:var(--bg);margin:0;padding:48px 16px;color:var(--fg)}.panel{max-width:400px;margin:0 auto;background:var(--card);border:1px solid var(--bd);border-top:2px solid var(--err);padding:20px 24px}h2{margin:0 0 8px;color:var(--err);font-size:15px;font-weight:600}p{margin:0;color:var(--muted);font-size:13px;line-height:1.5;word-break:break-word}</style>
</head><body><div class="panel"><h2>免密认证失败</h2><p>%s</p></div></body></html>`, html.EscapeString(msg))
}

type callbackOutcome struct {
	res TurnstileAuthResult
	err error
}

// StartTurnstileCallbackServer starts a one-shot loopback HTTP callback server on 127.0.0.1:0.
func StartTurnstileCallbackServer(ctx context.Context) (redirectURI, state string, wait func() (TurnstileAuthResult, error), cleanup func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", nil, nil, fmt.Errorf("listen loopback callback failed: %w", err)
	}

	expectedState := randomStateHex()
	redirectURI = fmt.Sprintf("http://%s/callback", ln.Addr().String())
	resCh := make(chan callbackOutcome, 1)
	var once sync.Once

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		gotState := strings.TrimSpace(q.Get("state"))
		if gotState == "" || gotState != expectedState {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(callbackErrorHTML("state 校验失败，请从客户端重新发起认证。")))
			return
		}
		if errMsg := strings.TrimSpace(q.Get("error")); errMsg != "" {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(callbackErrorHTML(errMsg)))
			once.Do(func() {
				resCh <- callbackOutcome{err: errors.New(errMsg)}
			})
			return
		}
		token := strings.TrimSpace(q.Get("token"))
		expStr := strings.TrimSpace(q.Get("expires_at"))
		exp, parseErr := strconv.ParseInt(expStr, 10, 64)
		if token == "" || parseErr != nil || exp <= 0 {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(callbackErrorHTML("回调缺少有效的 token 或 expires_at 参数。")))
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(callbackSuccessHTML))

		once.Do(func() {
			resCh <- callbackOutcome{res: TurnstileAuthResult{
				Token:     token,
				ExpiresAt: exp,
			}}
		})
	})

	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(ln)
	}()

	var closeOnce sync.Once
	cleanup = func() {
		closeOnce.Do(func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
			_ = ln.Close()
		})
	}

	wait = func() (TurnstileAuthResult, error) {
		defer cleanup()
		timer := time.NewTimer(turnstileCallbackTimeout)
		defer timer.Stop()
		select {
		case out := <-resCh:
			// Give browser a brief moment to receive the HTML response before closing server
			time.Sleep(150 * time.Millisecond)
			return out.res, out.err
		case <-ctx.Done():
			return TurnstileAuthResult{}, ctx.Err()
		case <-timer.C:
			return TurnstileAuthResult{}, fmt.Errorf("authentication timed out waiting for browser callback")
		}
	}

	return redirectURI, expectedState, wait, cleanup, nil
}

// RunTurnstileAuth starts the one-shot callback server, opens the system browser to the Turnstile
// verification page, and waits for the verified temporary token callback.
func RunTurnstileAuth(ctx context.Context, serverAddr string, insecure bool) (TurnstileAuthResult, error) {
	verifyURL, err := ResolveTurnstileVerifyURL(serverAddr, insecure)
	if err != nil {
		return TurnstileAuthResult{}, err
	}
	redirectURI, state, wait, cleanup, err := StartTurnstileCallbackServer(ctx)
	if err != nil {
		return TurnstileAuthResult{}, err
	}
	fullURL, err := BuildTurnstileAuthURL(verifyURL, redirectURI, state)
	if err != nil {
		cleanup()
		return TurnstileAuthResult{}, err
	}
	if err := OpenSystemBrowser(fullURL); err != nil {
		cleanup()
		return TurnstileAuthResult{}, fmt.Errorf("failed to open system browser: %w", err)
	}
	return wait()
}
