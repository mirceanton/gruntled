// Package process runs commands that start processes of their own.
package process

import (
	"os/exec"
	"syscall"
	"time"
)

// Run runs a command that has its own process group. When it returns, nothing the command started is left to write files.
func Run(cmd *exec.Cmd) error {
	err := cmd.Run()
	if cmd.Process != nil {
		killGroup(cmd.Process.Pid)
	}
	return err
}

// killGroup kills what is left of a process group and waits until it is gone.
func killGroup(group int) {
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if syscall.Kill(-group, syscall.SIGKILL) != nil {
			return
		}
		// As a container's first process, gruntled becomes the parent of processes whose own parent is gone.
		_, _ = syscall.Wait4(-group, nil, syscall.WNOHANG, nil)
	}
}
