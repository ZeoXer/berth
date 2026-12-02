//go:build !windows

package main

import (
	"errors"
	"os/exec"
	"syscall"
)

// alive reports whether a process with this pid exists.
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// detachProcess starts cmd in its own session, so it keeps running after the
// terminal that started it closes.
func detachProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
