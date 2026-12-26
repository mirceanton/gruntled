// Package git reads what is checked out.
package git

import (
	"context"
	"os/exec"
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

func run(ctx context.Context, dir string, args ...string) (string, error) {
	// A repo mounted into a container usually belongs to another user, and git refuses to read those by default.
	args = append([]string{"-C", dir, "-c", "safe.directory=*", "--no-optional-locks"}, args...)
	output, err := exec.CommandContext(ctx, "git", args...).Output()
	return strings.TrimSpace(string(output)), err
}
