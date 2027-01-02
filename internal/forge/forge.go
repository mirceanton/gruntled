// Package forge is the only way to reach GitHub. Its results can only be public ones.
package forge

import (
	"context"
	"errors"
	"time"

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
	// BranchHead returns the full hash of a branch's newest commit.
	BranchHead(ctx context.Context, branch string) (commit string, err error)
	// FetchHead returns the same, but asks where the commits are fetched from. That takes longer, and is never outdated.
	FetchHead(ctx context.Context, branch string) (commit string, err error)
	// Fetch updates a branch of the bare repo in dir and adds a commit to it. It creates the repo if needed.
	Fetch(ctx context.Context, dir, branch, commit string) error
	// FetchBranch is Fetch without a commit. After a Fetch that failed, an error means that the commit isn't the reason.
	FetchBranch(ctx context.Context, dir, branch string) error
	// SetCheck posts a result on a commit, or updates it if it was posted before. A check that only says that a fork isn't
	// planned never joins another one, which it would hide. Then posted is false. A commit has only one check for all applies,
	// which shows the last attempt.
	SetCheck(ctx context.Context, commit string, summary result.PublicSummary) (posted bool, err error)
	// UpsertComment makes the only comment on the summary's pull request show it. If nothing had to be planned, it doesn't
	// create a comment, but still replaces the result of an earlier commit. posted is false if there is no comment.
	UpsertComment(ctx context.Context, summary result.PublicSummary) (posted bool, err error)
	// UpsertDriftIssue makes the only issue about drift show a drift check that wasn't clean. If the issue is closed, it is opened
	// again.
	UpsertDriftIssue(ctx context.Context, summary result.PublicSummary) error
	// CloseDriftIssue closes that issue, if there is one. Only a clean drift check may do that.
	CloseDriftIssue(ctx context.Context) error
	// RetryComments returns the comments changed since then that ask for another plan, oldest first, and when the newest comment of any
	// kind was changed. Anyone can write them, so ask CanPush about their authors.
	RetryComments(ctx context.Context, since time.Time) (found []RetryComment, newest time.Time, err error)
	// CanPush reports whether a user may push to the repo.
	CanPush(ctx context.Context, user string) (bool, error)
}

// RetryCommand is the first line of a comment that asks for another plan.
const RetryCommand = "/gruntled-retry"

// RetryComment is a comment that asks for another plan. What else it says doesn't matter.
type RetryComment struct {
	// ID is higher than that of every older comment.
	ID int64
	// PR can also be the number of an issue.
	PR int
	// User is empty if the account is gone.
	User      string
	CreatedAt time.Time
}

// PullRequest is an open pull request.
type PullRequest struct {
	Number int
	// Title is untrusted text.
	Title string
	// Head is the full hash of the newest commit.
	Head string
	// Base is the branch it targets.
	Base string
	// Fork means that the commit comes from another repo, so it must never be planned.
	Fork bool
}
