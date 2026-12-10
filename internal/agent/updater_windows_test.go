//go:build windows

package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestIsValidWindowsHandle(t *testing.T) {
	if isValidWindowsHandle(nil) {
		t.Fatal("expected nil file to be invalid")
	}

	tmpPath := filepath.Join(t.TempDir(), "probe.txt")
	f, err := os.Create(tmpPath)
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	if !isValidWindowsHandle(f) {
		_ = f.Close()
		t.Fatal("expected open file handle to be valid")
	}
	_ = f.Close()
	if isValidWindowsHandle(f) {
		t.Fatal("expected closed file handle to be invalid")
	}
}

func TestRestartAfterFreeConsole(t *testing.T) {
	dir := t.TempDir()
	markerDirect := filepath.Join(dir, "child_direct.txt")
	markerDetached := filepath.Join(dir, "child_detached.txt")
	errFile := filepath.Join(dir, "parent_err.txt")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	// Launch helper with CREATE_NEW_CONSOLE so it owns a fresh console with real
	// console std handles, just like double-clicking user-client.exe in Explorer.
	const createNewConsole = 0x00000010
	cmd := exec.Command(exe, "-test.run=^TestHelperFreeConsoleRestart$")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNewConsole,
	}
	cmd.Env = append(os.Environ(),
		"MCP_TEST_FREECONSOLE_ROLE=parent",
		"MCP_TEST_MARKER_DIRECT="+markerDirect,
		"MCP_TEST_MARKER_DETACHED="+markerDetached,
		"MCP_TEST_ERR_FILE="+errFile,
	)
	if err := cmd.Run(); err != nil {
		errDetail, _ := os.ReadFile(errFile)
		t.Fatalf("parent helper failed: %v (detail: %s)", err, strings.TrimSpace(string(errDetail)))
	}

	if errDetail, err := os.ReadFile(errFile); err == nil && len(strings.TrimSpace(string(errDetail))) > 0 {
		t.Fatalf("parent helper recorded error: %s", strings.TrimSpace(string(errDetail)))
	}

	waitForFile := func(path string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) == "ok" {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for child marker %s", path)
	}

	waitForFile(markerDirect)
	waitForFile(markerDetached)
}

func TestHelperFreeConsoleRestart(t *testing.T) {
	role := os.Getenv("MCP_TEST_FREECONSOLE_ROLE")
	if role == "" {
		return
	}
	if role == "child" {
		marker := os.Getenv("MCP_TEST_MARKER")
		if err := os.WriteFile(marker, []byte("ok"), 0644); err != nil {
			t.Fatalf("write marker: %v", err)
		}
		return
	}
	if role != "parent" {
		return
	}

	errFile := os.Getenv("MCP_TEST_ERR_FILE")
	recordErr := func(msg string) {
		_ = os.WriteFile(errFile, []byte(msg), 0644)
		t.Fatal(msg)
	}

	// Simulate hideConsoleWindow() calling FreeConsole(), which invalidates console std handles.
	_, _, _ = procFreeConsole.Call()

	exe, err := os.Executable()
	if err != nil {
		recordErr("os.Executable: " + err.Error())
	}

	// Case 1: configureRestartCmd alone must succeed even when std handles are still invalid.
	cmd1 := exec.Command(exe, "-test.run=^TestHelperFreeConsoleRestart$")
	configureRestartCmd(cmd1)
	cmd1.Env = append(os.Environ(),
		"MCP_TEST_FREECONSOLE_ROLE=child",
		"MCP_TEST_MARKER="+os.Getenv("MCP_TEST_MARKER_DIRECT"),
	)
	if err := cmd1.Start(); err != nil {
		recordErr("configureRestartCmd after FreeConsole failed: " + err.Error())
	}

	// Case 2: detachInvalidStdHandlesToNull() restores valid NUL handles so standard exec works too.
	detachInvalidStdHandlesToNull()
	if !isValidWindowsHandle(os.Stdin) || !isValidWindowsHandle(os.Stdout) || !isValidWindowsHandle(os.Stderr) {
		recordErr("expected std handles to be valid after detachInvalidStdHandlesToNull")
	}
	cmd2 := exec.Command(exe, "-test.run=^TestHelperFreeConsoleRestart$")
	configureRestartCmd(cmd2)
	cmd2.Env = append(os.Environ(),
		"MCP_TEST_FREECONSOLE_ROLE=child",
		"MCP_TEST_MARKER="+os.Getenv("MCP_TEST_MARKER_DETACHED"),
	)
	if err := cmd2.Start(); err != nil {
		recordErr("restart after detachInvalidStdHandlesToNull failed: " + err.Error())
	}
}
