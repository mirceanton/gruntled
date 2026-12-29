package terragrunt

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/process"
)

// interruptGrace is how long a command may take to stop after an interrupt. Docker kills a container 10 seconds after
// asking it to stop, and plan files must be deleted before that. This is only right for plans and other commands that
// change nothing: an apply needs longer, because it has to save its state. See runApplies.
const interruptGrace = 5 * time.Second

// command prepares a command in its own process group, so a signal reaches everything it starts and Ctrl-C reaches only
// gruntled. Cancelling ctx interrupts the group. env is its whole environment, or nil for the one of
// this process, and settings that would narrow the run are removed from either. Start it with process.Run or output.
func command(ctx context.Context, dir string, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(withoutCoverageSettings(environment(env)), "TG_NO_COLOR=true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) }
	cmd.WaitDelay = interruptGrace
	return cmd
}

// environment returns env, or the environment of this process if that is nil.
func environment(env []string) []string {
	if env == nil {
		return os.Environ()
	}
	return env
}

// getenv returns the value of a variable in env, which is used like in command.
func getenv(env []string, name string) string {
	for _, variable := range slices.Backward(environment(env)) {
		if value, found := strings.CutPrefix(variable, name+"="); found {
			return value
		}
	}
	return ""
}

// output runs a command and returns what it prints. The error doesn't include what it wrote to stderr, which is private.
func output(ctx context.Context, dir string, env []string, stderr io.Writer, name string, args ...string) ([]byte, error) {
	var stdout bytes.Buffer
	if err := outputTo(ctx, dir, env, &stdout, stderr, name, args...); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

func outputTo(ctx context.Context, dir string, env []string, stdout, stderr io.Writer, name string, args ...string) error {
	cmd := command(ctx, dir, env, name, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := process.Run(cmd); err != nil {
		if strings.HasPrefix(args[0], "-chdir=") {
			args = args[1:]
		}
		return fmt.Errorf("%s %s: %w", name, args[0], err)
	}
	return nil
}
