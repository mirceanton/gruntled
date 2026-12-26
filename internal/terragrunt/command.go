package terragrunt

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"
)

// interruptGrace is how long a command may take to stop after an interrupt. Docker kills a container 10 seconds after
// asking it to stop, and plan files must be deleted before that. This is only right for plans and other commands that
// change nothing: an apply needs longer, because it has to save its state.
const interruptGrace = 5 * time.Second

// command prepares a command in its own process group, so a signal reaches everything it starts and Ctrl-C reaches only
// gruntled. Cancelling ctx interrupts the group. env is its whole environment, or nil for the one of
// this process. Start it with run or output.
func command(ctx context.Context, dir string, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = append(slices.Clone(env), "TG_NO_COLOR=true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) }
	cmd.WaitDelay = interruptGrace
	return cmd
}

// run runs the command. When it returns, nothing the command started is left to write files.
func run(cmd *exec.Cmd) error {
	err := cmd.Run()
	if cmd.Process != nil {
		killGroup(cmd.Process.Pid)
	}
	return err
}

// output runs a command and returns what it prints. The error doesn't include what it wrote to stderr, which is private.
func output(ctx context.Context, dir string, env []string, stderr io.Writer, name string, args ...string) ([]byte, error) {
	cmd := command(ctx, dir, env, name, args...)
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, stderr
	if err := run(cmd); err != nil {
		return nil, fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return stdout.Bytes(), nil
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
