package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"mcp-remoteaccess/internal/agent"
	"mcp-remoteaccess/internal/protocol"
)

func main() {
	if len(os.Args) > 1 {
		agent.EnsureCLIConsole()
		flag.CommandLine.SetOutput(os.Stderr)
	}
	saved := agent.LoadPersistentConfig()
	handoff := agent.ConsumeRestartState()

	defaultServer := envOrDefault("MCP_SERVER_ADDR", protocol.DefaultServerAddr)
	defaultKey := envOrDefault("MCP_USER_KEY", saved.UserKey)
	defaultTempToken := saved.TempToken
	defaultTempTokenExp := saved.TempTokenExpiresAt
	defaultUseTempToken := false
	defaultID := envOrDefault("MCP_MACHINE_ID", saved.MachineID)
	defaultShell := envOrDefault("MCP_SHELL", "")
	defaultWorkdir := envOrDefault("MCP_WORKDIR", "")
	defaultInsecure := envOrDefault("MCP_INSECURE", "") == "1"
	defaultNoProxy := envOrDefault("MCP_NO_PROXY", "") == "1"
	if handoff != nil {
		if handoff.ServerAddr != "" {
			defaultServer = handoff.ServerAddr
		}
		if handoff.UserKey != "" {
			defaultKey = handoff.UserKey
		}
		if handoff.TempToken != "" && agent.IsTempTokenValid(handoff.TempToken, handoff.TempTokenExpiresAt) {
			defaultTempToken = handoff.TempToken
			defaultTempTokenExp = handoff.TempTokenExpiresAt
			defaultUseTempToken = handoff.UsingTempToken
		}
		if handoff.MachineID != "" {
			defaultID = handoff.MachineID
		}
		if handoff.Shell != "" {
			defaultShell = handoff.Shell
		}
		if handoff.Workdir != "" {
			defaultWorkdir = handoff.Workdir
		}
		if handoff.Insecure {
			defaultInsecure = true
		}
		if handoff.NoProxy {
			defaultNoProxy = true
		}
	}

	cliMode := flag.Bool("cli", false, "Run in headless CLI mode instead of GUI mode")
	guiMode := flag.Bool("gui", false, "Force GUI mode")
	serverAddr := flag.String("server", defaultServer, "Relay server address (CLI override; defaults to built-in DefaultServerAddr)")
	userKey := flag.String("key", defaultKey, "Connection key for user-client")
	machineID := flag.String("id", defaultID, "Custom machine ID")
	shellSpec := flag.String("shell", defaultShell, "Preferred shell (pwsh, powershell, cmd, bash, sh, ash)")
	workdir := flag.String("workdir", defaultWorkdir, "Initial working directory")
	noUpdate := flag.Bool("no-update", false, "Disable automatic binary self-update check")
	insecure := flag.Bool("insecure", defaultInsecure, "Skip SSL certificate verification and allow insecure connections")
	noProxy := flag.Bool("no-proxy", defaultNoProxy, "Disable system and environment proxy and connect directly")
	quickAuth := flag.Bool("quick-auth", false, "Authenticate via Turnstile passwordless flow in CLI mode (manual token paste)")
	saveFile := flag.Bool("save", agent.HasConfigFile(), "Save configuration to file (defaults to true if previous config exists)")
	flag.Parse()

	explicitKeyFlag := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "key" {
			explicitKeyFlag = true
		}
	})

	useTempToken := defaultUseTempToken
	if !useTempToken && *userKey == "" && agent.IsTempTokenValid(defaultTempToken, defaultTempTokenExp) {
		useTempToken = true
	}

	opts := agent.ClientOptions{
		ServerAddr:         *serverAddr,
		UserKey:            *userKey,
		TempToken:          defaultTempToken,
		TempTokenExpiresAt: defaultTempTokenExp,
		UseTempToken:       useTempToken,
		MachineID:          *machineID,
		Shell:              *shellSpec,
		Workdir:            *workdir,
		AutoUpdate:         !*noUpdate,
		Insecure:           *insecure,
		NoProxy:            *noProxy,
	}

	if *cliMode && !*guiMode {
		agent.EnsureCLIConsole()
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		if *quickAuth {
			if explicitKeyFlag {
				fmt.Fprintf(os.Stderr, "[user-client] fatal: -quick-auth cannot be used together with -key\n")
				os.Exit(1)
			}
			// Reuse handed-off temporary token across self-update restarts without prompting again.
			if !(handoff != nil && handoff.UsingTempToken && agent.IsTempTokenValid(opts.TempToken, opts.TempTokenExpiresAt)) {
				res, err := agent.RunCLITurnstileAuth(ctx, opts.ServerAddr, opts.Insecure, os.Stdin, os.Stderr)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					fmt.Fprintf(os.Stderr, "[user-client] fatal: quick auth failed: %v\n", err)
					os.Exit(1)
				}
				opts.TempToken = res.Token
				opts.TempTokenExpiresAt = res.ExpiresAt
				opts.UseTempToken = true
			}
		} else if opts.UserKey == "" && !opts.UseTempToken {
			if protocol.TurnstileSiteKey != "" {
				fmt.Fprintf(os.Stderr, "[user-client] 提示：未提供连接密钥（-key），当前客户端支持免密认证，可使用 -cli -quick-auth 获取临时令牌。\n")
			}
			opts.UserKey = "default-user-key"
		}

		if *saveFile {
			if opts.UseTempToken && agent.IsTempTokenValid(opts.TempToken, opts.TempTokenExpiresAt) {
				saved.TempToken = opts.TempToken
				saved.TempTokenExpiresAt = opts.TempTokenExpiresAt
			} else if opts.UserKey != "" {
				saved.UserKey = opts.UserKey
			}
			if opts.MachineID != "" {
				saved.MachineID = opts.MachineID
			}
			_ = agent.SavePersistentConfig(saved)
		}

		client := agent.NewClient(opts)
		if err := client.Run(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "[user-client] fatal: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := agent.RunGUI(opts); err != nil {
		fmt.Fprintf(os.Stderr, "[user-client] GUI error: %v\n", err)
		os.Exit(1)
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
