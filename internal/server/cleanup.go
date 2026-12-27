package server

import (
	"context"
	"slices"

	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/store"
)

// enoughLists is how many lists in a row must lack a pull request before it counts as closed for the cleanup. GitHub sends
// long lists in pages, and if a pull request closes between two of them, another one can be missing.
const enoughLists = 3

// deleteOldRuns deletes runs whose period is over after each poll until ctx is cancelled. The first time there can be many,
// so polls don't wait for it.
func (s *server) deleteOldRuns(ctx context.Context) {
	var lists [][]store.PullRequest
	for {
		select {
		case <-ctx.Done():
			return
		case poll := <-s.polled:
			if poll.worked {
				lists = append(lists, allCommits(poll.open))
				lists = lists[max(0, len(lists)-enoughLists):]
			}
			// While GitHub is unavailable, runs that belong to no pull request can still be deleted. The volume may be filling up.
			open := store.OpenPullRequests{Known: poll.worked && len(lists) == enoughLists}
			for _, pr := range slices.Concat(lists...) {
				if !slices.Contains(open.Commits, pr) {
					open.Commits = append(open.Commits, pr)
				}
			}
			deleted, err := s.history.Prune(ctx, s.config.retention, open)
			if deleted > 0 {
				s.log.Info("deleted old runs", "runs", deleted)
			}
			s.reportOnce("cleanup", "could not delete all old runs", err)
		}
	}
}

// poll is what a poll found. open means nothing if it didn't work.
type poll struct {
	open   []forge.PullRequest
	worked bool
}

func allCommits(open []forge.PullRequest) (commits []store.PullRequest) {
	for _, pr := range open {
		commits = append(commits, store.PullRequest{Number: pr.Number, Head: pr.Head})
	}
	return commits
}

// replace puts a value into a channel with room for one, in place of an older one that nobody has taken. Only one goroutine
// may send to the channel.
func replace[T any](channel chan T, value T) {
	select {
	case <-channel:
	default:
	}
	channel <- value
}
