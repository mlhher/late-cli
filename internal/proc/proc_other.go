//go:build !unix

// Package proc starts and kills child processes together with everything they
// spawned. Killing only the direct child leaves its descendants running, and
// those keep inherited output pipes open.
package proc

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
)

// NewGroup is a no-op: there are no Unix process groups here.
func NewGroup(cmd *exec.Cmd) {}

// NewSession is a no-op: there are no Unix sessions here.
func NewSession(cmd *exec.Cmd) {}

// Terminate is the same as Kill: console programs cannot be asked to exit here.
func Terminate(cmd *exec.Cmd) error { return Kill(cmd) }

// Kill ends cmd and, on Windows, its descendants. Call it only while cmd is
// running, because its PID may be reused afterwards.
func Kill(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if runtime.GOOS == "windows" {
		pid := strconv.Itoa(cmd.Process.Pid)
		if exec.Command("taskkill", "/T", "/F", "/PID", pid).Run() == nil {
			return nil
		}
	}
	err := cmd.Process.Kill()
	if err == nil || errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

// KillLeftovers does nothing: once cmd has exited, its descendants can no longer
// be found by PID. Reaching them would need a Windows Job Object.
func KillLeftovers(cmd *exec.Cmd) error { return nil }
