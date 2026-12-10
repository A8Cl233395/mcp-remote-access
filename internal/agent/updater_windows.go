//go:build windows

package agent

import (
	"os"
	"os/exec"
	"syscall"
)

const (
	createNoWindow  = 0x08000000
	stdInputHandle  = ^uintptr(10 - 1) // STD_INPUT_HANDLE  ((DWORD)-10)
	stdOutputHandle = ^uintptr(11 - 1) // STD_OUTPUT_HANDLE ((DWORD)-11)
	stdErrorHandle  = ^uintptr(12 - 1) // STD_ERROR_HANDLE  ((DWORD)-12)
)

var procSetStdHandle = kernel32.NewProc("SetStdHandle")

// isValidWindowsHandle reports whether f refers to a live, duplicatable OS handle.
// After FreeConsole(), inherited console handles become invalid and fail DuplicateHandle
// with ERROR_INVALID_HANDLE when passed to exec.Cmd.
func isValidWindowsHandle(f *os.File) bool {
	if f == nil {
		return false
	}
	h := syscall.Handle(f.Fd())
	if h == 0 || h == syscall.InvalidHandle {
		return false
	}
	ft, err := syscall.GetFileType(h)
	return err == nil && ft != syscall.FILE_TYPE_UNKNOWN
}

// detachInvalidStdHandlesToNull replaces any invalidated standard handles (such as
// console handles invalidated by FreeConsole) with NUL so subsequent os/exec calls
// and standard loggers do not encounter ERROR_INVALID_HANDLE.
func detachInvalidStdHandlesToNull() {
	if !isValidWindowsHandle(os.Stdin) {
		if nul, err := os.Open(os.DevNull); err == nil {
			os.Stdin = nul
			_, _, _ = procSetStdHandle.Call(stdInputHandle, nul.Fd())
		}
	}
	if !isValidWindowsHandle(os.Stdout) {
		if nul, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
			os.Stdout = nul
			_, _, _ = procSetStdHandle.Call(stdOutputHandle, nul.Fd())
		}
	}
	if !isValidWindowsHandle(os.Stderr) {
		if nul, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
			os.Stderr = nul
			_, _, _ = procSetStdHandle.Call(stdErrorHandle, nul.Fd())
		}
	}
}

func configureRestartCmd(cmd *exec.Cmd) {
	if isValidWindowsHandle(os.Stdin) {
		cmd.Stdin = os.Stdin
	}
	if isValidWindowsHandle(os.Stdout) {
		cmd.Stdout = os.Stdout
	}
	if isValidWindowsHandle(os.Stderr) {
		cmd.Stderr = os.Stderr
	}
	// If the current process has no attached console (e.g. GUI mode after FreeConsole),
	// spawn the restarted binary with CREATE_NO_WINDOW to avoid flashing a console window.
	hConsole, _, _ := procGetConsoleWindow.Call()
	if hConsole == 0 {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.CreationFlags |= createNoWindow
	}
}
