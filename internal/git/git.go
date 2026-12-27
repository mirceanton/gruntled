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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/disk"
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

// Why a repo that is a copy of another can't be used. An error that is none of these comes from this machine.
var (
	// ErrRemote means that the other repo can't be read from at the moment.
	ErrRemote = errors.New("the remote can't be used")
	// ErrMissing means that the other repo doesn't have the commit.
	ErrMissing = errors.New("the commit doesn't exist")
	// ErrSlow means that the fetch made progress, but took too long.
	ErrSlow = errors.New("the fetch took too long")
	// ErrDamaged means that the copy was damaged. It has been deleted, so the next fetch starts again.
	ErrDamaged = errors.New("the clone was damaged")
)

// Fetch updates a branch of the bare repo in dir from url, and adds a commit to it. It creates the repo if needed. header
// is sent with every HTTP request, and stays out of the repo and the process list.
//
// dir must be used for nothing else, because Fetch removes what a git that was killed left behind, and replaces the repo
// if it is damaged.
func Fetch(ctx context.Context, dir, url, header, branch, commit string) error {
	if err := prepare(ctx, dir); err != nil {
		return err
	}
	// Housekeeping must not go on in the background, where the next command would remove its lock files.
	err := remote(ctx, dir, header, "-c", "gc.autoDetach=false", "-c", "maintenance.autoDetach=false",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", url,
		"+refs/heads/"+branch+":refs/heads/"+branch, commit)
	switch {
	case err == nil || ctx.Err() != nil || errors.Is(err, ErrSlow):
		return err
	// Nobody else can write this message: the remote sends it, and it contains only the hash that was asked for.
	case strings.Contains(err.Error(), "not our ref "+commit):
		return fmt.Errorf("%w: %w", ErrMissing, err)
	case process.Killed(err):
		return err
	case damaged(ctx, dir):
		return errors.Join(fmt.Errorf("%w: %w", ErrDamaged, err), os.RemoveAll(dir))
	default:
		return fmt.Errorf("%w: %w", ErrRemote, err)
	}
}

// ValidBranch reports whether a branch can have this name.
func ValidBranch(ctx context.Context, name string) bool {
	_, err := run(ctx, "", "check-ref-format", "refs/heads/"+name)
	return err == nil && !strings.HasPrefix(name, "-")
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
		return fmt.Errorf("%w (limit %v): %w", ErrSlow, fetchLimit, err)
	}
	return err
}

// prepare makes dir a bare repo without leftovers.
func prepare(ctx context.Context, dir string) error {
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil || entry.IsDir():
			return err
		case leftover(strings.TrimPrefix(path, dir+"/")):
			return os.Remove(path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	isRepo := func() error {
		bare, err := run(ctx, "", "--git-dir="+dir, "rev-parse", "--is-bare-repository")
		if err == nil && bare != "true" {
			err = errors.New("not a bare repo")
		}
		return err
	}
	if err := isRepo(); err != nil {
		if ctx.Err() != nil || process.Killed(err) {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	// This does nothing to a repo that is complete.
	if _, err := run(ctx, dir, "init", "--quiet", "--bare"); err != nil {
		return err
	}
	// If a new repo isn't usable either, git itself has a problem, and fetching everything again wouldn't help.
	return isRepo()
}

// leftover reports whether a file of a repo is one that git deletes itself, unless it is killed. No ref can be named
// *.lock, but one can be called tmp_something.
func leftover(file string) bool {
	name := filepath.Base(file)
	if strings.HasSuffix(name, ".lock") {
		return true
	}
	if strings.HasPrefix(file, "refs/") {
		return false
	}
	switch file {
	case "packed-refs.new", "gc.pid", "gc.log":
		return true
	}
	return strings.HasPrefix(name, "tmp_") || strings.HasPrefix(name, ".tmp-") ||
		strings.HasPrefix(file, "objects/pack/") && strings.HasSuffix(name, ".keep")
}

// damaged reports whether the repo in dir has objects or refs that can't be read. It reads all of them, so call it only
// after something failed.
func damaged(ctx context.Context, dir string) bool {
	_, err := run(ctx, dir, "fsck", "--full", "--no-dangling", "--no-progress")
	return err != nil && ctx.Err() == nil && !process.Killed(err)
}

// UnusableError means that a commit itself is the reason why it can't be checked out as merged.
type UnusableError struct {
	Reason string
	// Details says where the problem is. It is private.
	Details string
	// Conflict means that the commit and the branch can't be merged.
	Conflict bool
}

func (e *UnusableError) Error() string { return e.Reason + ": " + e.Details }

// ErrBranch means that the branch can't be checked out even on its own.
var ErrBranch = errors.New("the branch can't be checked out")

// CheckOutMerged merges commit into a branch of the bare repo in dir and checks the result out in checkout, replacing
// what is there. The branch itself doesn't change. The error is an UnusableError if the commit is to blame. After any
// other, trying again can help.
//
// git doesn't say whose fault a failure is, and what it prints contains names from the commit. So this finds out by
// trying what doesn't involve the commit.
func CheckOutMerged(ctx context.Context, dir, checkout, branch, commit string) error {
	branch = "refs/heads/" + branch
	err := checkOutMerged(ctx, dir, checkout, branch, commit)
	var exit *exec.ExitError
	var unusable *UnusableError
	switch {
	case err == nil || ctx.Err() != nil || errors.As(err, &unusable) || !errors.As(err, &exit) || process.Killed(err):
		return err
	case damaged(ctx, dir):
		return errors.Join(fmt.Errorf("%w: %w", ErrDamaged, err), os.RemoveAll(dir))
	}
	branchErr := checkOutMerged(ctx, dir, checkout, branch, branch)
	fit := fits(ctx, dir, commit)
	switch {
	// Then neither says anything about the branch or the commit.
	case ctx.Err() != nil:
		return errors.Join(ctx.Err(), err)
	case branchErr != nil:
		return fmt.Errorf("%w: %w", ErrBranch, branchErr)
	case !fit:
		return fmt.Errorf("not enough space for the commit: %w", err)
	}
	return &UnusableError{Reason: "the merged commit can't be checked out", Details: err.Error()}
}

// fits reports whether the files of a commit fit on the volume that holds dir, or true if it can't tell.
func fits(ctx context.Context, dir, commit string) bool {
	files, err := run(ctx, dir, "ls-tree", "-r", "-l", "-z", commit)
	if err != nil {
		return true
	}
	var needed uint64
	for file := range strings.SplitSeq(files, "\x00") {
		// Each is "<mode> <type> <hash> <size>", a tab and the name.
		attributes, _, _ := strings.Cut(file, "\t")
		if fields := strings.Fields(attributes); len(fields) == 4 {
			// Submodules have no size.
			if size, err := strconv.ParseUint(fields[3], 10, 64); err == nil {
				const block = 4096
				needed += (size/block + 1) * block
			}
		}
	}
	free, err := disk.Free(dir)
	return err != nil || needed+disk.Low <= free
}

// mergeTree merges commit into branch and returns the tree of the result.
func mergeTree(ctx context.Context, dir, branch, commit string) (string, error) {
	tree, err := run(ctx, dir, "merge-tree", "--write-tree", "--messages", branch, commit)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", &UnusableError{Reason: "merge conflict", Details: tree, Conflict: true}
	}
	// Without a conflict, messages can still follow the tree, for example about a file that merged automatically.
	tree, _, _ = strings.Cut(tree, "\n")
	return tree, err
}

func checkOutMerged(ctx context.Context, dir, checkout, branch, commit string) error {
	tree, err := mergeTree(ctx, dir, branch, commit)
	if err != nil {
		return err
	}
	merged, err := run(ctx, dir, "-c", "user.name=gruntled", "-c", "user.email=gruntled@localhost",
		"commit-tree", "-p", branch, "-p", commit, "-m", "Merge "+commit, tree)
	if err != nil {
		return err
	}

	if checkout, err = filepath.Abs(checkout); err != nil {
		return err
	}
	// git would refuse to replace a checkout that was killed halfway, so forget every earlier one.
	if err := errors.Join(disk.RemoveAll(checkout), os.RemoveAll(filepath.Join(dir, "worktrees"))); err != nil {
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
	// Fetch reads one of git's messages.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	return cmd
}

// output runs a command and returns what it prints. The error includes what it wrote to stderr, so it is private.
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
