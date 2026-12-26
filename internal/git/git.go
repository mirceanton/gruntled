// Package git reads what is checked out, and checks out merged commits.
package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// Fetch updates a branch of the bare repo in dir from url, and adds a commit to it. It creates the repo if needed. header
// is sent with every HTTP request, and stays out of the repo and the process list.
func Fetch(ctx context.Context, dir, url, header, branch, commit string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// This does nothing to a repo that exists.
	if _, err := run(ctx, dir, "init", "--quiet", "--bare"); err != nil {
		return describe("init", err)
	}
	cmd := command(ctx, dir, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", url,
		"+refs/heads/"+branch+":refs/heads/"+branch, commit)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0="+header)
	_, err := cmd.Output()
	return describe("fetch", err)
}

// ConflictError means that a commit can't be merged. Details says where. It is private, like the files it names.
type ConflictError struct{ Details string }

func (e *ConflictError) Error() string { return "merge conflict" }

// CheckOutMerged merges commit into a branch of the bare repo in dir and checks the result out in checkout, replacing
// what is there. The branch itself doesn't change. The error is a ConflictError if they can't be merged.
func CheckOutMerged(ctx context.Context, dir, checkout, branch, commit string) error {
	branch = "refs/heads/" + branch
	tree, err := run(ctx, dir, "merge-tree", "--write-tree", "--messages", branch, commit)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return &ConflictError{tree}
	}
	if err != nil {
		return describe("merge-tree", err)
	}
	// Without a conflict, messages can still follow the tree, for example about a file that merged automatically.
	tree, _, _ = strings.Cut(tree, "\n")
	merged, err := run(ctx, dir, "-c", "user.name=gruntled", "-c", "user.email=gruntled@localhost",
		"commit-tree", "-p", branch, "-p", commit, "-m", "Merge "+commit, tree)
	if err != nil {
		return describe("commit-tree", err)
	}

	if checkout, err = filepath.Abs(checkout); err != nil {
		return err
	}
	if err := os.RemoveAll(checkout); err != nil {
		return err
	}
	if _, err := run(ctx, dir, "worktree", "prune"); err != nil {
		return describe("worktree prune", err)
	}
	_, err = run(ctx, dir, "worktree", "add", "--quiet", "--detach", checkout, merged)
	return describe("worktree add", err)
}

func run(ctx context.Context, dir string, args ...string) (string, error) {
	output, err := command(ctx, dir, args...).Output()
	return strings.TrimSpace(string(output)), err
}

func command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	// A repo mounted into a container usually belongs to another user, and git refuses to read those by default.
	return exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "safe.directory=*", "--no-optional-locks"}, args...)...)
}

// describe adds what git said to an error.
func describe(command string, err error) error {
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Errorf("git %s: %w: %s", command, err, bytes.TrimSpace(exit.Stderr))
	}
	return fmt.Errorf("git %s: %w", command, err)
}
