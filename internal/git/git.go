// Package git reads what is checked out, and checks out merged commits.
package git

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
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

// Fetch updates a branch of the bare repo in dir from remoteURL, and adds a commit to it. It creates the repo if needed. header
// is sent with every HTTP request, and stays out of the repo and the process list.
//
// dir must be used for nothing else, because Fetch removes what a git that was killed left behind, and replaces the repo
// if it is damaged.
func Fetch(ctx context.Context, dir, remoteURL, header, branch, commit string) error {
	return fetch(ctx, dir, remoteURL, header, branch, commit)
}

// FetchBranch is Fetch for the branch alone. It succeeds only if the remote could send something just now, even if the
// branch hasn't changed. So after a Fetch that failed, it says whether that can be because of the commit.
func FetchBranch(ctx context.Context, dir, remoteURL, header, branch string) error {
	if err := fetch(ctx, dir, remoteURL, header, branch); err != nil {
		return err
	}
	// Nothing is downloaded for a branch that is up to date. An empty repo has to download at least one commit.
	empty := filepath.Join(dir, "gruntled-probe")
	if err := os.RemoveAll(empty); err != nil {
		return err
	}
	_, err := run(ctx, "", "init", "--quiet", "--bare", empty)
	if err == nil {
		_, err = remote(ctx, empty, header, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--depth=1", "--filter=tree:0",
			remoteURL, "refs/heads/"+branch)
	}
	return errors.Join(err, os.RemoveAll(empty))
}

// RemoteHead asks a remote for the newest commit of a branch. It returns nothing if there is no such branch.
func RemoteHead(ctx context.Context, remoteURL, header, branch string) (string, error) {
	found, err := remote(ctx, "", header, "ls-remote", "--quiet", remoteURL, "refs/heads/"+branch)
	for line := range strings.Lines(found) {
		// The pattern also matches the end of longer names.
		if commit, name, _ := strings.Cut(strings.TrimSpace(line), "\t"); err == nil && name == "refs/heads/"+branch {
			return commit, nil
		}
	}
	return "", err
}

// fetch fetches a branch, and commits if there are any.
func fetch(ctx context.Context, dir, remoteURL, header, branch string, commits ...string) error {
	if err := prepare(ctx, dir); err != nil {
		return err
	}
	_, err := remote(ctx, dir, header, append([]string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", remoteURL,
		"+refs/heads/" + branch + ":refs/heads/" + branch}, commits...)...)
	switch {
	case err == nil || ctx.Err() != nil || errors.Is(err, ErrSlow):
		return err
	// Nobody else can write this message: the remote sends it, and it contains only the hash that was asked for.
	case slices.ContainsFunc(commits, func(commit string) bool { return strings.Contains(err.Error(), "not our ref "+commit) }):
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
func remote(ctx context.Context, dir, header string, args ...string) (string, error) {
	limited, cancel := context.WithTimeout(ctx, fetchLimit)
	defer cancel()
	cmd := command(limited, dir, args...)
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0="+header,
		// Fewer bytes per second than this, for this many seconds, count as stalled.
		"GIT_CONFIG_KEY_1=http.lowSpeedLimit", "GIT_CONFIG_VALUE_1=1",
		"GIT_CONFIG_KEY_2=http.lowSpeedTime", fmt.Sprintf("GIT_CONFIG_VALUE_2=%d", int(stallLimit.Seconds())))
	found, err := output(cmd)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		return "", fmt.Errorf("%w (limit %v): %w", ErrSlow, fetchLimit, err)
	}
	return found, err
}

// removeLeftovers deletes what a git that was killed left behind in the bare repo in dir, such as part of a download.
func removeLeftovers(ctx context.Context, dir string) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil || entry.IsDir():
			return err
		case leftover(strings.TrimPrefix(path, dir+"/")):
			return os.Remove(path)
		}
		return nil
	})
}

// prepare makes dir a bare repo without leftovers.
func prepare(ctx context.Context, dir string) error {
	if err := removeLeftovers(ctx, dir); err != nil {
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
	// State means that there is an unsaved state among the files. Nothing was checked out then, so that it can't be taken for one
	// that a plan left.
	State bool
}

func (e *UnusableError) Error() string { return e.Reason + ": " + e.Details }

// ErrBranch means that the branch can't be checked out even on its own.
var ErrBranch = errors.New("the branch can't be checked out")

// ErrSpace means that there isn't enough space for that, next to everything else in the clone.
var ErrSpace = errors.New("not enough space for the branch")

// CheckOutMerged merges commit into a branch of the bare repo in dir and checks the result out in checkout, replacing
// what is there. If anything has run in there, save its unsaved states first. The branch itself doesn't change. The error is an
// UnusableError if the commit is to blame. After any other, trying again can help.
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
	// The branch isn't searched for states, and nobody may take one in it for one that a plan left.
	branchErr = errors.Join(branchErr, disk.RemoveAll(context.WithoutCancel(ctx), checkout, nil))
	fit, branchFits := fits(ctx, dir, commit), fits(ctx, dir, branch)
	switch {
	// Then neither says anything about the branch or the commit.
	case ctx.Err() != nil:
		return errors.Join(ctx.Err(), err)
	case branchErr != nil && !branchFits:
		return fmt.Errorf("%w: %w: %w", ErrBranch, ErrSpace, branchErr)
	case branchErr != nil:
		return fmt.Errorf("%w: %w", ErrBranch, branchErr)
	case !fit:
		return fmt.Errorf("not enough space for the commit: %w", err)
	}
	return &UnusableError{Reason: "the merged commit can't be checked out", Details: err.Error()}
}

// fits reports whether the files of a commit fit on the volume that holds dir, or true if it can't tell.
func fits(ctx context.Context, dir, commit string) bool {
	free, err := disk.Free(dir)
	if err != nil {
		return true
	}
	needed := uint64(disk.Low)
	full := errors.New("full")
	err = eachRecord(command(ctx, dir, "ls-tree", "-r", "-l", "-z", commit), 0, func(file string) error {
		// Each is "<mode> <type> <hash> <size>", a tab and the name.
		attributes, _, _ := strings.Cut(file, "\t")
		if fields := strings.Fields(attributes); len(fields) == 4 {
			// Submodules have no size.
			if size, err := strconv.ParseUint(fields[3], 10, 64); err == nil {
				const block = 4096
				needed += (size/block + 1) * block
			}
		}
		if needed > free {
			return full
		}
		return nil
	})
	return !errors.Is(err, full)
}

// mergeTree merges commit into branch and returns the tree of the result.
func mergeTree(ctx context.Context, dir, branch, commit string) (string, error) {
	var stdout start
	err := outputTo(command(ctx, dir, "merge-tree", "--write-tree", "--messages", branch, commit), &stdout)
	tree := strings.TrimSpace(stdout.String())
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return "", &UnusableError{Reason: "merge conflict", Details: tree, Conflict: true}
	}
	// Without a conflict, messages can still follow the tree, for example about a file that merged automatically.
	tree, _, _ = strings.Cut(tree, "\n")
	return tree, err
}

// refuseStates returns an UnusableError if a tree has a file or link with the name of an unsaved state at any depth.
func refuseStates(ctx context.Context, dir, tree string) error {
	const enough = 20
	var found []string
	err := eachRecord(command(ctx, dir, "ls-tree", "-r", "-z", "--name-only", tree), 0, func(file string) error {
		if path.Base(file) == block.StateFile && len(found) < enough {
			found = append(found, file)
		}
		return nil
	})
	if err != nil || len(found) == 0 {
		return err
	}
	return &UnusableError{Reason: "the commit contains an " + block.StateFile, State: true,
		Details: fmt.Sprintf("Recover the states in these files and remove them from the commit: %q", found)}
}

func checkOutMerged(ctx context.Context, dir, checkout, branch, commit string) error {
	tree, err := mergeTree(ctx, dir, branch, commit)
	if err != nil {
		return err
	}
	if commit != branch {
		// Nobody can blame a commit for what the branch alone has.
		if err := refuseStates(ctx, dir, tree); err != nil {
			return err
		}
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
	if err := errors.Join(disk.RemoveAll(ctx, checkout, nil), os.RemoveAll(filepath.Join(dir, "worktrees"))); err != nil {
		return err
	}
	_, err = run(ctx, dir, "worktree", "add", "--quiet", "--detach", checkout, merged)
	return err
}

// Head returns the full hash of the newest commit of a branch in the bare repo in dir.
func Head(ctx context.Context, dir, branch string) (string, error) {
	return run(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
}

// CheckOut checks a commit of the bare repo in dir out in checkout, which must not exist. The result is a repo of its own, so it
// goes on working if dir is deleted. The error is an UnusableError if the commit contains an unsaved state.
func CheckOut(ctx context.Context, dir, checkout, commit string) error {
	err := checkOut(ctx, dir, checkout, commit)
	var exit *exec.ExitError
	if err != nil && ctx.Err() == nil && errors.As(err, &exit) && !process.Killed(err) && damaged(ctx, dir) {
		return errors.Join(fmt.Errorf("%w: %w", ErrDamaged, err), os.RemoveAll(dir))
	}
	return err
}

func checkOut(ctx context.Context, dir, checkout, commit string) error {
	if err := refuseStates(ctx, dir, commit); err != nil {
		return err
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if _, err := run(ctx, "", "init", "--quiet", checkout); err != nil {
		return err
	}
	from := url.URL{Scheme: "file", Path: dir}
	if _, err := run(ctx, checkout, "fetch", "--quiet", "--no-tags", "--depth=1", from.String(), commit); err != nil {
		return err
	}
	_, err = run(ctx, checkout, "checkout", "--quiet", "--detach", "FETCH_HEAD")
	return err
}

func run(ctx context.Context, dir string, args ...string) (string, error) {
	return output(command(ctx, dir, args...))
}

// command prepares a git command in its own process group, because git starts others that would outlive it. Cancelling
// ctx stops the group. Start it with output.
func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	// A repo mounted into a container usually belongs to another user, and git refuses to read those by default.
	// Housekeeping must not go on in the background. The next command would remove its lock files, and a process that leaves the
	// group stays as a zombie in a container, where its parent is gruntled, which waits only for its own commands and their groups.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "safe.directory=*",
		"-c", "gc.autoDetach=false", "-c", "maintenance.autoDetach=false", "--no-optional-locks"}, args...)...)
	// Fetch reads one of git's messages.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	return cmd
}
