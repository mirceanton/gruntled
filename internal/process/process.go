// Package process runs commands that start processes of their own.
package process

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// Run runs a command that has its own process group. When it returns, nothing the command started is left to write files.
func Run(cmd *exec.Cmd) error {
	err := cmd.Run()
	if cmd.Process != nil {
		KillGroup(cmd.Process.Pid)
	}
	return err
}

// Killed reports whether a command failed because it, or one that it started, was killed by a signal. That can happen to
// any command, for example when the machine runs out of memory.
func Killed(err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	// A shell, and git too, exits with 128 plus the signal that killed its child.
	const signals = 64
	return !exit.Exited() || exit.ExitCode() > 128 && exit.ExitCode() <= 128+signals
}

// KillGroup kills what is left of a process group and waits until it is gone.
func KillGroup(group int) {
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if syscall.Kill(-group, syscall.SIGKILL) != nil {
			return
		}
		// As a container's first process, gruntled becomes the parent of processes whose own parent is gone.
		_, _ = syscall.Wait4(-group, nil, syscall.WNOHANG, nil)
	}
}
