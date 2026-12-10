//go:build !windows

package agent

import (
	"os"
	"os/exec"
)

func configureRestartCmd(cmd *exec.Cmd) {
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
}
