//go:build !windows

package agent

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"mcp-remoteaccess/internal/protocol"
)

//go:embed webdist/linux-gui.html
var linuxGUIHTML string

func RunGUI(opts ClientOptions) error {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		hasCreds := strings.TrimSpace(opts.UserKey) != "" || (opts.UseTempToken && IsTempTokenValid(opts.TempToken, opts.TempTokenExpiresAt))
		if !hasCreds {
			if protocol.TurnstileSiteKey != "" {
				return fmt.Errorf("no GUI display detected and no -key provided; run with -cli -key <key> or -cli -quick-auth")
			}
			return fmt.Errorf("no GUI display detected and no -key provided; run with -cli -key <key>")
		}
		client := NewClient(opts)
		return client.Run(context.Background())
	}

	var mu sync.Mutex
	curKey := opts.UserKey
	curStatus := "Idle - Enter Connection Key and click Connect."
	curError := ""
	curAuthMode := ""
	var curTempTokenExp int64
	var authInProgress bool
	var curErrorSeq uint64
	var runSeq uint64
	var cancelFn context.CancelFunc
	var authCancelFn context.CancelFunc
	var sharedClient *Client

	startAgent := func(key string, saveFile bool) {
		mu.Lock()
		if cancelFn != nil {
			cancelFn()
			cancelFn = nil
		}
		runSeq++
		mySeq := runSeq
		curError = ""
		curKey = strings.TrimSpace(key)
		if curKey == "" {
			curStatus = "Please provide Connection Key."
			mu.Unlock()
			return
		}
		curAuthMode = "key"
		curTempTokenExp = 0
		ctx, cancel := context.WithCancel(context.Background())
		cancelFn = cancel

		pCfg := LoadPersistentConfig()
		if saveFile {
			pCfg.UserKey = curKey
			if opts.MachineID != "" {
				pCfg.MachineID = opts.MachineID
			}
			_ = SavePersistentConfig(pCfg)
		} else {
			_ = RemoveConfigFile()
		}

		if sharedClient == nil {
			runOpts := opts
			runOpts.UserKey = curKey
			runOpts.UseTempToken = false
			if runOpts.MachineID == "" {
				runOpts.MachineID = pCfg.MachineID
			}
			runOpts.OnStatus = func(st string) {
				mu.Lock()
				curStatus = st
				mu.Unlock()
			}
			runOpts.OnTempTokenExpired = func() {
				mu.Lock()
				curAuthMode = ""
				curTempTokenExp = 0
				mu.Unlock()
			}
			sharedClient = NewClient(runOpts)
		} else {
			sharedClient.SetUserKey(curKey)
		}
		client := sharedClient
		mu.Unlock()

		go func(seq uint64, runCtx context.Context) {
			err := client.Run(runCtx)
			if err != nil && runCtx.Err() == nil {
				mu.Lock()
				if seq == runSeq {
					curStatus = "Error: " + err.Error()
					curError = err.Error()
					curErrorSeq++
				}
				mu.Unlock()
			}
		}(mySeq, ctx)
	}

	startAgentWithTempToken := func(token string, expiresAt int64, saveFile bool) {
		mu.Lock()
		if cancelFn != nil {
			cancelFn()
			cancelFn = nil
		}
		runSeq++
		mySeq := runSeq
		curError = ""
		token = strings.TrimSpace(token)
		if !IsTempTokenValid(token, expiresAt) {
			curStatus = "Temporary token is invalid or expired."
			mu.Unlock()
			return
		}
		curAuthMode = "temp"
		curTempTokenExp = expiresAt
		ctx, cancel := context.WithCancel(context.Background())
		cancelFn = cancel

		pCfg := LoadPersistentConfig()
		if saveFile {
			// Store in independent temp_token slot; never overwrite pCfg.UserKey
			pCfg.TempToken = token
			pCfg.TempTokenExpiresAt = expiresAt
			if opts.MachineID != "" {
				pCfg.MachineID = opts.MachineID
			}
			_ = SavePersistentConfig(pCfg)
		} else {
			_ = RemoveConfigFile()
		}

		if sharedClient == nil {
			runOpts := opts
			runOpts.TempToken = token
			runOpts.TempTokenExpiresAt = expiresAt
			runOpts.UseTempToken = true
			if runOpts.MachineID == "" {
				runOpts.MachineID = pCfg.MachineID
			}
			runOpts.OnStatus = func(st string) {
				mu.Lock()
				curStatus = st
				mu.Unlock()
			}
			runOpts.OnTempTokenExpired = func() {
				mu.Lock()
				curAuthMode = ""
				curTempTokenExp = 0
				mu.Unlock()
			}
			sharedClient = NewClient(runOpts)
		} else {
			sharedClient.SetTempToken(token, expiresAt)
		}
		client := sharedClient
		mu.Unlock()

		go func(seq uint64, runCtx context.Context) {
			err := client.Run(runCtx)
			if err != nil && runCtx.Err() == nil {
				mu.Lock()
				if seq == runSeq {
					curStatus = "Error: " + err.Error()
					curError = err.Error()
					curErrorSeq++
				}
				mu.Unlock()
			}
		}(mySeq, ctx)
	}

	if opts.UseTempToken && IsTempTokenValid(opts.TempToken, opts.TempTokenExpiresAt) {
		startAgentWithTempToken(opts.TempToken, opts.TempTokenExpiresAt, HasConfigFile())
	} else if strings.TrimSpace(curKey) != "" {
		startAgent(curKey, HasConfigFile())
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	uiURL := fmt.Sprintf("http://%s", ln.Addr().String())
	fmt.Fprintf(os.Stderr, "[user-client] GUI control panel available at %s\n", uiURL)

	go openLinuxWindow(uiURL)

	mux := http.NewServeMux()
	srv := &http.Server{Handler: mux}

	// 架构妥协与生命周期管理说明：
	// 在 Linux 上为了严格坚持纯 Go (CGO_ENABLED=0) 跨平台编译，避免引入庞大的 C 编译工具链与复杂的 GTK/Qt CGo 动态库依赖，
	// 采用了“本地回环 HTTP + 浏览器打开控制面板”提供图形界面的方案。
	// 通过心跳 + pagehide sendBeacon + 心跳看门狗实现“叉掉即退出”。
	var exitOnce sync.Once
	exitDaemon := func(reason string) {
		exitOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "[user-client] Exiting GUI (%s)...\n", reason)
			mu.Lock()
			if authCancelFn != nil {
				authCancelFn()
				authCancelFn = nil
			}
			if cancelFn != nil {
				cancelFn()
				cancelFn = nil
			}
			if sharedClient != nil {
				sharedClient.Close()
				sharedClient = nil
			}
			mu.Unlock()
			go func() {
				time.Sleep(100 * time.Millisecond)
				_ = srv.Close()
			}()
		})
	}

	var lastHeartbeat time.Time
	var receivedFirstHeartbeat bool

	touchHeartbeat := func() {
		mu.Lock()
		lastHeartbeat = time.Now()
		receivedFirstHeartbeat = true
		mu.Unlock()
	}

	mux.HandleFunc("/api/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		touchHeartbeat()
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/api/exit", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		exitDaemon("exit requested from web GUI")
	})

	// 心跳看门狗监控协程
	go func() {
		startTime := time.Now()
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()

		for range ticker.C {
			mu.Lock()
			seen := receivedFirstHeartbeat
			lh := lastHeartbeat
			mu.Unlock()

			if seen {
				if time.Since(lh) > 4*time.Second {
					exitDaemon("heartbeat timeout (web page closed)")
					return
				}
			} else {
				if time.Since(startTime) > 25*time.Second {
					exitDaemon("initial web page failed to connect within 25s")
					return
				}
			}
		}
	}()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(linuxGUIHTML))
	})
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		touchHeartbeat()
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"key":                curKey,
			"status":             curStatus,
			"error":              curError,
			"errorSeq":           curErrorSeq,
			"saveFile":           HasConfigFile(),
			"serverAddr":         opts.ServerAddr,
			"turnstileEnabled":   protocol.TurnstileSiteKey != "",
			"authMode":           curAuthMode,
			"tempTokenExpiresAt": curTempTokenExp,
			"authInProgress":     authInProgress,
		})
	})
	mux.HandleFunc("/api/connect", func(w http.ResponseWriter, r *http.Request) {
		touchHeartbeat()
		var body struct {
			Key      string `json:"key"`
			SaveFile bool   `json:"saveFile"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		startAgent(body.Key, body.SaveFile)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/turnstile-auth", func(w http.ResponseWriter, r *http.Request) {
		touchHeartbeat()
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			SaveFile bool `json:"saveFile"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		if authCancelFn != nil {
			authCancelFn()
			authCancelFn = nil
		}
		authCtx, cancel := context.WithCancel(context.Background())
		authCancelFn = cancel
		authInProgress = true
		curError = ""
		curStatus = "Opening browser for Quick Auth..."
		mu.Unlock()

		go func(ctx context.Context, save bool) {
			res, err := RunTurnstileAuth(ctx, opts.ServerAddr, opts.Insecure)
			mu.Lock()
			authInProgress = false
			if err != nil {
				if ctx.Err() == nil {
					curStatus = "Error: Quick Auth failed: " + err.Error()
					curError = "Quick Auth failed: " + err.Error()
					curErrorSeq++
				}
				mu.Unlock()
				return
			}
			mu.Unlock()
			startAgentWithTempToken(res.Token, res.ExpiresAt, save)
		}(authCtx, body.SaveFile)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})
	mux.HandleFunc("/api/save-file", func(w http.ResponseWriter, r *http.Request) {
		touchHeartbeat()
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			SaveFile bool `json:"saveFile"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !body.SaveFile {
			_ = RemoveConfigFile()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})

	err = srv.Serve(ln)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func openLinuxWindow(url string) {
	for _, bin := range []string{"google-chrome", "chromium", "chromium-browser", "microsoft-edge"} {
		if p, err := exec.LookPath(bin); err == nil {
			_ = exec.Command(p, "--app="+url).Start()
			return
		}
	}
	if p, err := exec.LookPath("xdg-open"); err == nil {
		_ = exec.Command(p, url).Start()
	}
}

func EnsureCLIConsole() {}
