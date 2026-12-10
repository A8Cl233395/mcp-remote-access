//go:build !windows

package agent

import (
	"os"
	"os/exec"
)

// isValidUnixFile reports whether f refers to an open OS file descriptor.
// Leaving cmd.Stdin/Stdout/Stderr nil when a descriptor is closed lets os/exec
// safely attach /dev/null instead of failing fork/exec with EBADF.
func isValidUnixFile(f *os.File) bool {
	if f == nil {
		return false
	}
	_, err := f.Stat()
	return err == nil
}

func configureRestartCmd(cmd *exec.Cmd) {
	if isValidUnixFile(os.Stdin) {
		cmd.Stdin = os.Stdin
	}
	if isValidUnixFile(os.Stdout) {
		cmd.Stdout = os.Stdout
	}
	if isValidUnixFile(os.Stderr) {
		cmd.Stderr = os.Stderr
	}
}
