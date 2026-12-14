//go:build unix

// Package proc starts and kills child processes together with everything they
// spawned. Killing only the direct child leaves its descendants running, and
// those keep inherited output pipes open.
package proc

import (
	"errors"
	"os/exec"
	"syscall"
)

// NewGroup makes cmd the leader of its own process group. Call it before Start.
func NewGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// NewSession makes cmd the leader of its own session, and so of its own process
// group. It has no controlling terminal: a program that would prompt on
// /dev/tty (sudo, ssh) fails at once instead of waiting behind the TUI. Call it
// before Start.
func NewSession(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// Terminate asks cmd and its descendants to exit.
func Terminate(cmd *exec.Cmd) error { return signalGroup(cmd, syscall.SIGTERM) }

// Kill ends cmd and its descendants immediately.
func Kill(cmd *exec.Cmd) error { return signalGroup(cmd, syscall.SIGKILL) }

// KillLeftovers kills the descendants that outlived cmd. Call it after Wait.
func KillLeftovers(cmd *exec.Cmd) error { return Kill(cmd) }

// signalGroup signals the process group led by cmd, which also works once the
// leader itself has exited.
func signalGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.Process == nil {
		return nil
	}
	// A negative PID addresses the whole process group.
	err := syscall.Kill(-cmd.Process.Pid, sig)
	if err == nil || errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
