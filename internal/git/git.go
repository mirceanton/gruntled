// Package git reads what is checked out, and checks out merged commits.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/process"
)

// Commit returns the short hash of the commit checked out in dir. It returns nothing if there is no commit, or if there
// are uncommitted changes, because then no commit matches the files.
func Commit(ctx context.Context, dir string) string {
	status, err := run(ctx, dir, "status", "--porcelain")
	if err != nil || status != "" {
		return ""
	}
	commit, err := run(ctx, dir, "rev-parse", "--short=7", "HEAD")
	if err != nil {
		return ""
	}
	return commit
}

// A fetch stops when nothing has arrived for stallLimit, and in any case after fetchLimit.
var (
	stallLimit = 30 * time.Second
	fetchLimit = 5 * time.Minute
)

// stopGrace is how long git may take to clean up after it is told to stop. Docker kills a container after 10 seconds.
const stopGrace = 2 * time.Second

// Fetch updates a branch of the bare repo in dir from url, and adds a commit to it. It creates the repo if needed. header
// is sent with every HTTP request, and stays out of the repo and the process list.
//
// Nothing else may use dir at the same time, because Fetch first removes what a git that was killed left behind.
func Fetch(ctx context.Context, dir, url, header, branch, commit string) error {
	if err := prepare(ctx, dir); err != nil {
		return err
	}
	// Housekeeping must not go on in the background, where the next command would remove its lock files.
	return remote(ctx, dir, header, "-c", "gc.autoDetach=false", "-c", "maintenance.autoDetach=false",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", url,
		"+refs/heads/"+branch+":refs/heads/"+branch, commit)
}

// Reach returns an error if a branch can't be read from url. header is the same as for Fetch.
func Reach(ctx context.Context, url, header, branch string) error {
	return remote(ctx, os.TempDir(), header, "ls-remote", "--exit-code", url, "refs/heads/"+branch)
}

// remote runs a git command that uses the network.
func remote(ctx context.Context, dir, header string, args ...string) error {
	limited, cancel := context.WithTimeout(ctx, fetchLimit)
	defer cancel()
	cmd := command(limited, dir, args...)
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0="+header,
		// Fewer bytes per second than this, for this many seconds, count as stalled.
		"GIT_CONFIG_KEY_1=http.lowSpeedLimit", "GIT_CONFIG_VALUE_1=1",
		"GIT_CONFIG_KEY_2=http.lowSpeedTime", fmt.Sprintf("GIT_CONFIG_VALUE_2=%d", int(stallLimit.Seconds())))
	_, err := output(cmd)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		return fmt.Errorf("%w (stopped after %v)", err, fetchLimit)
	}
	return err
}

// prepare makes dir a usable bare repo without leftovers. A repo that isn't usable is replaced, because it is only a
// copy.
func prepare(ctx context.Context, dir string) error {
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".lock") && !strings.HasPrefix(name, "tmp_") && name != "gc.pid" {
			return nil
		}
		return os.Remove(path)
	})
	if err != nil {
		return err
	}
	if bare, err := run(ctx, "", "--git-dir="+dir, "rev-parse", "--is-bare-repository"); err != nil || bare != "true" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// This does nothing to a repo that is complete.
	_, err = run(ctx, dir, "init", "--quiet", "--bare")
	return err
}

// UnusableError means that a commit can never be checked out as merged, whatever happens on this machine.
type UnusableError struct {
	Reason string
	// Details says where the problem is. It is private.
	Details string
}

func (e *UnusableError) Error() string { return e.Reason }

// CheckOutMerged merges commit into a branch of the bare repo in dir and checks the result out in checkout, replacing
// what is there. The branch itself doesn't change. The error is an UnusableError if the commit is to blame. Any other
// can be temporary.
func CheckOutMerged(ctx context.Context, dir, checkout, branch, commit string) error {
	branch = "refs/heads/" + branch
	err := checkOutMerged(ctx, dir, checkout, branch, commit)
	var exit *exec.ExitError
	var unusable *UnusableError
	if err == nil || ctx.Err() != nil || errors.As(err, &unusable) || !errors.As(err, &exit) || !exit.Exited() {
		return err
	}
	// git doesn't say whose fault it is. If the branch alone works and there is enough space, it must be the commit's.
	for _, temporary := range []string{
		"unable to write", "No space left on device", "Disk quota exceeded", "Cannot allocate memory", "out of memory",
		"Input/output error", "Too many open files",
	} {
		if strings.Contains(err.Error(), temporary) {
			return err
		}
	}
	if checkOutMerged(ctx, dir, checkout, branch, branch) != nil {
		return err
	}
	return &UnusableError{"the merged commit can't be checked out", err.Error()}
}

func checkOutMerged(ctx context.Context, dir, checkout, branch, commit string) error {
	tree, err := run(ctx, dir, "merge-tree", "--write-tree", "--messages", branch, commit)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return &UnusableError{"merge conflict", tree}
	}
	if err != nil {
		return err
	}
	// Without a conflict, messages can still follow the tree, for example about a file that merged automatically.
	tree, _, _ = strings.Cut(tree, "\n")
	merged, err := run(ctx, dir, "-c", "user.name=gruntled", "-c", "user.email=gruntled@localhost",
		"commit-tree", "-p", branch, "-p", commit, "-m", "Merge "+commit, tree)
	if err != nil {
		return err
	}

	if checkout, err = filepath.Abs(checkout); err != nil {
		return err
	}
	// git would refuse to replace a checkout that was killed halfway, so forget every earlier one.
	if err := errors.Join(os.RemoveAll(checkout), os.RemoveAll(filepath.Join(dir, "worktrees"))); err != nil {
		return err
	}
	_, err = run(ctx, dir, "worktree", "add", "--quiet", "--detach", checkout, merged)
	return err
}

func run(ctx context.Context, dir string, args ...string) (string, error) {
	return output(command(ctx, dir, args...))
}

// command prepares a git command in its own process group, because git starts others that would outlive it. Cancelling
// ctx stops the group. Start it with output.
func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	// A repo mounted into a container usually belongs to another user, and git refuses to read those by default.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "safe.directory=*", "--no-optional-locks"}, args...)...)
	// CheckOutMerged reads git's messages.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	return cmd
}

// output runs a command and returns what it prints. The error includes what it wrote to stderr.
func output(cmd *exec.Cmd) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := process.Run(cmd)
	text := strings.TrimSpace(stdout.String())
	if err != nil {
		return text, fmt.Errorf("git: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return text, nil
}
