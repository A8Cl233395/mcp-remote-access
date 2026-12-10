package dev

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sync"

	"mcp-remoteaccess/internal/protocol"
)

type ToolBackend interface {
	ListMachinesFormatted() (string, map[string]any, error)
	SwitchMachine(targetID string) (string, map[string]any, error)
	CallRPC(method string, params any) (*protocol.RPCResponse, error)
	OpenPairing(maxDevices, windowMinutes int) (string, map[string]any, error)
}

type LocalToolBackend interface {
	ToolBackend
	Upload(localPath, remotePath string) (string, map[string]any, error)
	Download(remotePath, localPath string) (string, map[string]any, error)
	Forwarding(action, id, proto, direction, localAddr, remoteAddr string) (string, map[string]any, error)
}

type MCPServerOptions struct {
	DisableLocalTools bool
	EnablePairingTool bool
}

type JSONRPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *JSONRPCError   `json:"error,omitempty"`
}

type JSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type MCPToolDefinition struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type MCPContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type MCPCallToolResult struct {
	Content []MCPContentBlock `json:"content"`
	IsError bool              `json:"isError,omitempty"`
	Meta    map[string]any    `json:"_meta,omitempty"`
}

type MCPServer struct {
	backend ToolBackend
	opts    MCPServerOptions
	writeMu sync.Mutex
}

func NewMCPServer(session *Session) *MCPServer {
	return &MCPServer{backend: session}
}

func NewMCPServerWithBackend(backend ToolBackend, opts MCPServerOptions) *MCPServer {
	return &MCPServer{
		backend: backend,
		opts:    opts,
	}
}

func (m *MCPServer) pairingToolEnabled() bool {
	return m.opts.EnablePairingTool || protocol.TurnstileSiteKey != ""
}

func (m *MCPServer) ToolDefinitions() []MCPToolDefinition {
	all := ToolDefinitions()
	if m.opts.EnablePairingTool && protocol.TurnstileSiteKey == "" {
		all = append(all, openPairingToolDefinition())
	}
	if !m.opts.DisableLocalTools {
		return all
	}
	filtered := make([]MCPToolDefinition, 0, len(all))
	for _, t := range all {
		switch t.Name {
		case "upload", "download", "forwarding":
			continue
		default:
			filtered = append(filtered, t)
		}
	}
	return filtered
}

func (m *MCPServer) ServeStdio(r io.Reader, w io.Writer) error {
	scanner := bufio.NewScanner(r)
	// Support up to 32MB JSON-RPC messages
	buf := make([]byte, 64*1024)
	scanner.Buffer(buf, 32*1024*1024)

	var wg sync.WaitGroup
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		rawCopy := append([]byte(nil), line...)
		wg.Add(1)
		go func(payload []byte) {
			defer wg.Done()
			m.handleRawMessage(payload, w)
		}(rawCopy)
	}
	wg.Wait()
	return scanner.Err()
}

func (m *MCPServer) sendResponse(w io.Writer, msg JSONRPCMessage) {
	msg.JSONRPC = "2.0"
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	data = append(data, '\n')
	m.writeMu.Lock()
	_, _ = w.Write(data)
	m.writeMu.Unlock()
}

func (m *MCPServer) handleRawMessage(payload []byte, w io.Writer) {
	resp, parseErr := m.HandleJSONRPC(payload)
	if parseErr != nil || resp == nil {
		return
	}
	m.sendResponse(w, *resp)
}

// HandleJSONRPC processes one JSON-RPC 2.0 request/notification payload.
// Notifications return (nil, nil). Malformed JSON returns a -32700 error response and a non-nil error.
func (m *MCPServer) HandleJSONRPC(payload []byte) (*JSONRPCMessage, error) {
	var req JSONRPCMessage
	if err := json.Unmarshal(payload, &req); err != nil {
		return &JSONRPCMessage{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error: &JSONRPCError{
				Code:    -32700,
				Message: fmt.Sprintf("parse error: %v", err),
			},
		}, err
	}
	// Notifications have no ID
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return nil, nil
	}

	switch req.Method {
	case "initialize":
		var initParams struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &initParams)
		protoVer := initParams.ProtocolVersion
		if protoVer == "" {
			protoVer = "2024-11-05"
		}
		return &JSONRPCMessage{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protoVer,
				"capabilities": map[string]any{
					"tools": map[string]any{
						"listChanged": false,
					},
				},
				"serverInfo": map[string]any{
					"name":    "mcp-remoteaccess",
					"version": "1.0.0",
				},
			},
		}, nil

	case "ping":
		return &JSONRPCMessage{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{},
		}, nil

	case "tools/list":
		return &JSONRPCMessage{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": m.ToolDefinitions(),
			},
		}, nil

	case "tools/call":
		var callParams struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &callParams); err != nil {
			return &JSONRPCMessage{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error: &JSONRPCError{
					Code:    -32602,
					Message: fmt.Sprintf("invalid tools/call params: %v", err),
				},
			}, nil
		}
		res := m.CallTool(callParams.Name, callParams.Arguments)
		return &JSONRPCMessage{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  res,
		}, nil

	case "resources/list":
		return &JSONRPCMessage{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"resources": []any{}},
		}, nil

	case "prompts/list":
		return &JSONRPCMessage{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"prompts": []any{}},
		}, nil

	default:
		return &JSONRPCMessage{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error: &JSONRPCError{
				Code:    -32601,
				Message: fmt.Sprintf("method not found: %s", req.Method),
			},
		}, nil
	}
}

func (m *MCPServer) CallTool(name string, rawArgs json.RawMessage) MCPCallToolResult {
	if len(rawArgs) == 0 || string(rawArgs) == "null" {
		rawArgs = []byte("{}")
	}

	text, meta, err := m.dispatchTool(name, rawArgs)
	if err != nil {
		return MCPCallToolResult{
			Content: []MCPContentBlock{{Type: "text", Text: err.Error()}},
			IsError: true,
		}
	}
	return MCPCallToolResult{
		Content: []MCPContentBlock{{Type: "text", Text: text}},
		IsError: false,
		Meta:    meta,
	}
}

func (m *MCPServer) dispatchTool(name string, rawArgs json.RawMessage) (string, map[string]any, error) {
	switch name {
	case "list_machines":
		return m.backend.ListMachinesFormatted()

	case "switch_machine":
		var args struct {
			MachineID string `json:"machine_id"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", nil, err
		}
		return m.backend.SwitchMachine(args.MachineID)

	case "open_pairing":
		if !m.pairingToolEnabled() {
			return "", nil, fmt.Errorf("open_pairing tool is disabled (TurnstileSiteKey not configured)")
		}
		var args struct {
			MaxDevices    int `json:"max_devices"`
			WindowMinutes int `json:"window_minutes"`
		}
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", nil, err
		}
		return m.backend.OpenPairing(args.MaxDevices, args.WindowMinutes)

	case "switch_workdir", "read", "write", "edit", "glob", "grep", "shell", "manage_job":
		var generic any
		_ = json.Unmarshal(rawArgs, &generic)
		resp, err := m.backend.CallRPC(name, generic)
		if err != nil {
			return "", nil, err
		}
		if !resp.OK {
			return "", nil, fmt.Errorf("%s", resp.Error)
		}
		return resp.Content, resp.Metadata, nil

	case "upload", "download", "forwarding":
		if m.opts.DisableLocalTools {
			return "", nil, fmt.Errorf("tool %q is disabled on server-side MCP endpoint", name)
		}
		localBackend, ok := m.backend.(LocalToolBackend)
		if !ok {
			return "", nil, fmt.Errorf("tool %q is not supported by this MCP backend", name)
		}
		switch name {
		case "upload":
			var args struct {
				LocalPath  string `json:"local_path"`
				RemotePath string `json:"remote_path"`
			}
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return "", nil, err
			}
			if args.LocalPath == "" || args.RemotePath == "" {
				return "", nil, fmt.Errorf("upload requires both `local_path` and `remote_path`")
			}
			return localBackend.Upload(args.LocalPath, args.RemotePath)

		case "download":
			var args struct {
				RemotePath string `json:"remote_path"`
				LocalPath  string `json:"local_path"`
			}
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return "", nil, err
			}
			if args.RemotePath == "" || args.LocalPath == "" {
				return "", nil, fmt.Errorf("download requires both `remote_path` and `local_path`")
			}
			return localBackend.Download(args.RemotePath, args.LocalPath)

		case "forwarding":
			var args struct {
				Action     string `json:"action"`
				ID         string `json:"id,omitempty"`
				Protocol   string `json:"protocol,omitempty"`
				Direction  string `json:"direction,omitempty"`
				LocalAddr  string `json:"local_addr,omitempty"`
				RemoteAddr string `json:"remote_addr,omitempty"`
			}
			if err := json.Unmarshal(rawArgs, &args); err != nil {
				return "", nil, err
			}
			return localBackend.Forwarding(args.Action, args.ID, args.Protocol, args.Direction, args.LocalAddr, args.RemoteAddr)
		}

	default:
		return "", nil, fmt.Errorf("unknown tool: %s", name)
	}
	return "", nil, fmt.Errorf("unknown tool: %s", name)
}

func openPairingToolDefinition() MCPToolDefinition {
	return MCPToolDefinition{
		Name:        "open_pairing",
		Description: "Open, adjust, or inspect the temporary in-memory WPS pairing window on the relay server so user-client devices can authenticate via Cloudflare Turnstile and receive a temporary token (kept alive while online, destroyed 24 hours after the device goes offline) without needing the fixed user key.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"max_devices": map[string]any{
					"type":        "integer",
					"minimum":     -50,
					"maximum":     50,
					"description": "Device pairing slot delta (-50 to 50, default: 0). Positive (1-50) adds pairing slots (total active slots capped at 50); 0 inspects current pairing window status without modifying it; negative (-50 to -1) reduces remaining slots (closing the window if reduced to 0).",
				},
				"window_minutes": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"maximum":     1440,
					"description": "Duration of the pairing window in minutes (1-1440, up to 24 hours). When omitted: defaults to 5 minutes if opening a closed window, or preserves the existing expiration if adjusting an already-active window. Ignored when max_devices is 0.",
				},
			},
		},
	}
}

func ToolDefinitions() []MCPToolDefinition {
	defs := []MCPToolDefinition{
		{
			Name:        "list_machines",
			Description: "List all remote target machines currently connected to the relay server, showing their machine_id, OS, architecture, user, active shell, available shells, current working directory, and running background jobs.",
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		{
			Name:        "switch_machine",
			Description: "Switch the active target machine for all subsequent remote tool calls and return its full environment snapshot.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"machine_id": map[string]any{
						"type":        "string",
						"description": "Target machine_id or hostname (from list_machines).",
					},
				},
				"required": []string{"machine_id"},
			},
		},
		{
			Name:        "switch_workdir",
			Description: "Change the default working directory on the active remote target machine. Relative paths in read, write, edit, glob, grep, upload, download, and shell resolve against this directory.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Target directory path on the remote machine (absolute, relative, or ~).",
					},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "read",
			Description: "Read the contents of a file or directory on the remote machine. Each text line is prefixed by its 1-based line number as <line>: <content>. Automatically detects UTF-8, UTF-8-BOM, UTF-16LE/BE, and system encodings (e.g. GBK/GB18030, Big5, Shift-JIS, EUC-KR, Windows-1252). Directory entries are returned one per line. Use offset and limit to read large files or directories in sections.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "File or directory to read on the remote machine.",
					},
					"offset": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"description": "The line or directory entry to start reading from (1-based).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"description": "The maximum number of lines or directory entries to read (defaults to and capped at 2000).",
					},
					"encoding": map[string]any{
						"type":        "string",
						"description": "Optional text encoding override (default: \"auto\"). Examples: \"auto\", \"utf-8\", \"gbk\", \"gb18030\", \"big5\", \"shift_jis\", \"euc-kr\", \"utf-16le\", \"utf-16be\", \"windows-1252\".",
					},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "write",
			Description: "Writes a file to the remote machine's filesystem, overwriting if one exists. Missing parent directories are created automatically. Defaults to UTF-8 unless an explicit encoding is specified.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "Path to the file to write to on the remote machine.",
					},
					"content": map[string]any{
						"type":        "string",
						"description": "Content to write to the file.",
					},
					"encoding": map[string]any{
						"type":        "string",
						"description": "Optional output encoding (default: \"utf-8\"; \"auto\" is not allowed). Examples: \"utf-8\", \"utf-8-bom\", \"gbk\", \"gb18030\", \"big5\", \"shift_jis\", \"euc-kr\", \"utf-16le\", \"utf-16be\", \"windows-1252\".",
					},
				},
				"required": []string{"path", "content"},
			},
		},
		{
			Name:        "edit",
			Description: "Edit the contents of a file on the remote machine by finding and replacing exact text. Omit line-number prefixes from Read output. Preserves existing encoding, BOM, and CRLF/LF line endings. Retries ignoring typographic quote/dash/space variants and trailing whitespace if exact match misses.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":        "string",
						"description": "File to edit on the remote machine.",
					},
					"oldString": map[string]any{
						"type":        "string",
						"description": "Exact text to find and replace.",
					},
					"newString": map[string]any{
						"type":        "string",
						"description": "Text to replace oldString with (must differ from oldString).",
					},
					"replaceAll": map[string]any{
						"type":        "boolean",
						"description": "Whether to replace every occurrence of oldString. Defaults to false.",
					},
					"encoding": map[string]any{
						"type":        "string",
						"description": "Optional text encoding override (default: \"auto\", which detects and preserves the file's original encoding).",
					},
				},
				"required": []string{"path", "oldString", "newString"},
			},
		},
		{
			Name:        "glob",
			Description: "Search file paths on the remote machine using a glob pattern (examples: \"**/*.ts\", \"src/**/*.py\").",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "Glob pattern to match files against.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "Directory to search on the remote machine. Defaults to the current working directory.",
					},
					"hidden": map[string]any{
						"type":        "boolean",
						"description": "Include hidden files and directories (default: false).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of matching files to return (default: 100).",
					},
				},
				"required": []string{"pattern"},
			},
		},
		{
			Name:        "grep",
			Description: "Search file contents on the remote machine using regular expression syntax or literal text matching. Automatically detects file encodings (UTF-8, UTF-16LE/BE, GBK/GB18030, etc.). Returns matching file paths, line numbers, and line previews.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{
						"type":        "string",
						"description": "Regular expression or literal text to match in file contents.",
					},
					"path": map[string]any{
						"type":        "string",
						"description": "File or directory to search on the remote machine. Defaults to the current working directory.",
					},
					"include": map[string]any{
						"type":        "string",
						"description": "Glob pattern to filter files (for example, \"*.js\" or \"*.{ts,tsx}\").",
					},
					"literal": map[string]any{
						"type":        "boolean",
						"description": "Treat `pattern` as exact text instead of a regular expression (default: false).",
					},
					"caseSensitive": map[string]any{
						"type":        "boolean",
						"description": "Use case-sensitive matching (default: true).",
					},
					"limit": map[string]any{
						"type":        "integer",
						"description": "Maximum number of matching lines to return (default: 100).",
					},
					"encoding": map[string]any{
						"type":        "string",
						"description": "Optional text encoding override (default: \"auto\").",
					},
				},
				"required": []string{"pattern"},
			},
		},
		{
			Name:        "shell",
			Description: "Execute a shell command on the remote machine and return its output (automatically decoding non-UTF-8 console output such as Windows GBK/CP936 to UTF-8). Each call runs in a fresh shell session; working directory changes and environment variables do not persist across calls. Quote file paths containing spaces or special characters. Prefer dedicated tools over shell commands when possible. Commands still running after their timeout move to the background instead of being stopped, and background jobs survive network reconnects. Use background: true for long-running commands (dev servers, watchers, long builds) instead of detaching with &, nohup, tmux, or screen. Manage background jobs with manage_job.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "Shell command string to execute.",
					},
					"workdir": map[string]any{
						"type":        "string",
						"description": "Working directory to execute the command in. Defaults to the remote machine's current working directory. When possible, avoid changing directories in the command and set the working directory here instead.",
					},
					"shell": map[string]any{
						"type":        "string",
						"description": "Optional shell override (e.g. pwsh, powershell, cmd, bash, sh, ash).",
					},
					"timeout": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"maximum":     900000,
						"description": "Optional wait time in milliseconds before moving a still-running command to the background (default 30000, or 5000 when background is true; max 900000). Set to 0 to move to the background immediately. Background jobs are not stopped by this timeout.",
					},
					"background": map[string]any{
						"type":        "boolean",
						"description": "Start a long-running command in the background (useful for dev servers, watchers, and long builds), waiting up to 5000 ms by default to capture startup output or immediate failures before returning. You do not need to use '&' at the end of the command when using this parameter.",
					},
					"encoding": map[string]any{
						"type":        "string",
						"description": "Optional stdout/stderr encoding override (default: \"auto\", which detects UTF-8 vs the target console codepage).",
					},
				},
				"required": []string{"command"},
			},
		},
		{
			Name:        "manage_job",
			Description: "Manage background shell jobs on the active remote machine: list running and recent jobs, read job output, send input to a running job's stdin pipe, or stop a job and its child processes. Background jobs do not push completion notifications; use read (optionally with wait_for_exit: true to block indefinitely until exit) to wait for a job to finish or check its latest output, send_input to write to stdin, and kill to stop it.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"list", "read", "send_input", "kill"},
						"description": "Action to perform.\n\"list\": list background jobs on the active remote machine with their ID, status, elapsed time, exit code, and command.\n\"read\": wait up to timeout for the job to exit (or return immediately if already finished or timeout is 0) and return its status and unread output.\n\"send_input\": write text to a running job's stdin pipe, then wait up to timeout and return its status and output.\n\"kill\": stop a running job and its child processes, returning its final status and any unread output.",
					},
					"id": map[string]any{
						"type":        "string",
						"description": "Job ID returned by the shell tool or manage_job list. Required for read, send_input, and kill.",
					},
					"offset": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"description": "Byte offset to start reading from (only for action \"read\"). Omit to read unread output from the previous read position; pass 0 to read from the beginning.",
					},
					"timeout": map[string]any{
						"type":        "integer",
						"minimum":     0,
						"maximum":     900000,
						"description": "Optional wait time in milliseconds for action \"read\" or \"send_input\" before returning while the job continues in the background (default 5000, max 900000). Set to 0 to return immediately without waiting. Ignored when wait_for_exit is true.",
					},
					"wait_for_exit": map[string]any{
						"type":        "boolean",
						"description": "If true (for action \"read\" or \"send_input\"), wait indefinitely until the job exits without a timeout limit (overrides timeout). Use when you want to block until a long-running build, test, or script finishes.",
					},
					"input": map[string]any{
						"type":        "string",
						"description": "Text to write to the job's stdin pipe (required for action \"send_input\"). Include a trailing newline (\\n) when submitting a line.",
					},
				},
				"required": []string{"action"},
			},
		},
		{
			Name:        "upload",
			Description: "Upload a file or directory from the developer's local machine to the active remote target machine over a binary stream with SHA256 verification.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"local_path": map[string]any{
						"type":        "string",
						"description": "Path to the source file or directory on the developer's local machine.",
					},
					"remote_path": map[string]any{
						"type":        "string",
						"description": "Destination file or directory path on the remote target machine.",
					},
				},
				"required": []string{"local_path", "remote_path"},
			},
		},
		{
			Name:        "download",
			Description: "Download a file or directory from the active remote target machine to the developer's local machine over a binary stream with SHA256 verification.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"remote_path": map[string]any{
						"type":        "string",
						"description": "Source file or directory path on the remote target machine.",
					},
					"local_path": map[string]any{
						"type":        "string",
						"description": "Destination file or directory path on the developer's local machine.",
					},
				},
				"required": []string{"remote_path", "local_path"},
			},
		},
		{
			Name:        "forwarding",
			Description: "Manage bidirectional TCP and UDP port forwarding tunnels between the developer's local machine and the active remote target machine.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action": map[string]any{
						"type":        "string",
						"enum":        []string{"add", "remove", "list"},
						"description": "Action to perform: \"add\" a tunnel, \"remove\" a tunnel by id, or \"list\" active tunnels.",
					},
					"id": map[string]any{
						"type":        "string",
						"description": "Tunnel ID (required when action is \"remove\").",
					},
					"protocol": map[string]any{
						"type":        "string",
						"enum":        []string{"tcp", "udp"},
						"description": "Transport protocol: \"tcp\" (default) or \"udp\".",
					},
					"direction": map[string]any{
						"type":        "string",
						"enum":        []string{"remote_to_local", "local_to_remote"},
						"description": "\"remote_to_local\" listens on local_addr and forwards to remote_addr on the target machine; \"local_to_remote\" listens on remote_addr on the target machine and forwards to local_addr on the developer machine.",
					},
					"local_addr": map[string]any{
						"type":        "string",
						"description": "Developer machine address (e.g. \"127.0.0.1:8080\" or \"127.0.0.1:0\" for dynamic port).",
					},
					"remote_addr": map[string]any{
						"type":        "string",
						"description": "Remote target machine address (e.g. \"127.0.0.1:3000\" or \"127.0.0.1:0\").",
					},
				},
				"required": []string{"action"},
			},
		},
	}
	if protocol.TurnstileSiteKey != "" {
		defs = append(defs, openPairingToolDefinition())
	}
	return defs
}
