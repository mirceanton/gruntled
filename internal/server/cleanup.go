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

// recentLists holds what the last polls that worked found, oldest first.
type recentLists [][]store.PullRequest

// add adds what a poll found, and returns what the cleanup may believe now. Every poll must be added, also while a cleanup
// takes long.
func (r *recentLists) add(open []forge.PullRequest, worked bool) store.OpenPullRequests {
	if worked {
		var commits []store.PullRequest
		for _, pr := range open {
			commits = append(commits, store.PullRequest{Number: pr.Number, Head: pr.Head})
		}
		*r = append(*r, commits)
		*r = slices.Clone((*r)[max(0, len(*r)-enoughLists):])
	}
	// While GitHub is unavailable, runs that belong to no pull request can still be deleted. The volume may be filling up.
	known := store.OpenPullRequests{Known: worked && len(*r) == enoughLists}
	for _, pr := range slices.Concat(*r...) {
		if !slices.Contains(known.Commits, pr) {
			known.Commits = append(known.Commits, pr)
		}
	}
	return known
}

// deleteOldRuns deletes runs whose period is over after each poll until ctx is cancelled. The first time there can be many,
// so polls don't wait for it.
func (s *server) deleteOldRuns(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case open := <-s.polled:
			deleted, found, complete := s.history.Prune(ctx, s.config.retention, open)
			if deleted > 0 {
				s.log.Info("deleted old runs", "runs", deleted)
			}
			if ctx.Err() != nil {
				return
			}
			var current []problem
			for _, p := range found {
				current = append(current, problem{key: p.Key, message: "could not delete all old runs", err: p.Err})
			}
			s.cleanupProblems.update(s, current, complete)
		}
	}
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
