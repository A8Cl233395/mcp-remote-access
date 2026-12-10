//go:build !windows

package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestIsValidUnixFileAndConfigureRestartCmd(t *testing.T) {
	if isValidUnixFile(nil) {
		t.Fatal("expected nil file to be invalid")
	}

	tmpPath := filepath.Join(t.TempDir(), "probe.txt")
	f, err := os.Create(tmpPath)
	if err != nil {
		t.Fatalf("create temp file: %v", err)
	}
	if !isValidUnixFile(f) {
		_ = f.Close()
		t.Fatal("expected open file to be valid")
	}
	_ = f.Close()
	if isValidUnixFile(f) {
		t.Fatal("expected closed file to be invalid")
	}

	origStdin, origStdout, origStderr := os.Stdin, os.Stdout, os.Stderr
	t.Cleanup(func() {
		os.Stdin, os.Stdout, os.Stderr = origStdin, origStdout, origStderr
	})

	os.Stdin = f
	os.Stdout = nil
	os.Stderr = f

	cmd := exec.Command("true")
	configureRestartCmd(cmd)
	if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil {
		t.Fatalf("expected invalid std files to be left nil, got stdin=%v stdout=%v stderr=%v", cmd.Stdin, cmd.Stdout, cmd.Stderr)
	}
}
