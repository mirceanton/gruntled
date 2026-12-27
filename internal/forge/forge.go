// Package forge is the only way to reach GitHub. Its results can only be public ones.
package forge

import (
	"context"
	"errors"

	"github.com/mirceanton/gruntled/internal/result"
)

// ErrUnavailable means that GitHub can't be used at the moment. Other errors concern one request or this machine. All of
// them can contain private details, so publish only their reason.
var ErrUnavailable = errors.New("GitHub is unavailable")

// Forge is a repo on GitHub, or on something like it. Nothing here may accept error text, resource names or plan
// contents: results are published only as a PublicSummary.
type Forge interface {
	// ListPullRequests returns the open pull requests.
	ListPullRequests(ctx context.Context) ([]PullRequest, error)
	// Fetch updates a branch of the bare repo in dir and adds a commit to it. It creates the repo if needed.
	Fetch(ctx context.Context, dir, branch, commit string) error
	// SetCheck posts a result on a commit, or updates it if it was posted before.
	SetCheck(ctx context.Context, commit string, summary result.PublicSummary) error
	// UpsertComment makes the only comment on the summary's pull request show it. If nothing had to be planned, it doesn't
	// create a comment, but still replaces the result of an earlier commit.
	UpsertComment(ctx context.Context, summary result.PublicSummary) error
}

// PullRequest is an open pull request.
type PullRequest struct {
	Number int
	// Head is the full hash of the newest commit.
	Head string
	// Base is the branch it targets.
	Base string
	// Fork means that the commit comes from another repo, so it must never be planned.
	Fork bool
}
