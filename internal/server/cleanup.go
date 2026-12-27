package server

import (
	"context"
	"time"

	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/store"
)

// expire has old runs deleted after a poll. known says whether the poll could list the pull requests in open. If not, runs
// that belong to no pull request are still deleted, because the volume may be filling up.
func (s *server) expire(open []forge.PullRequest, known bool) {
	found := store.OpenPullRequests{Known: known}
	for _, pr := range open {
		found.Commits = append(found.Commits, store.PullRequest{Number: pr.Number, Head: pr.Head})
	}
	// Only the newest list matters. Nothing else sends, so there is room for it.
	select {
	case <-s.expired:
	default:
	}
	s.expired <- found
}

// deleteExpired deletes old runs after each poll until ctx is cancelled. The first time there can be many, so polls don't
// wait for it.
func (s *server) deleteExpired(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case open := <-s.expired:
			deleted, err := store.Prune(ctx, s.config.run.Results, s.config.retention, open, time.Now)
			if deleted > 0 {
				s.log.Info("deleted old runs", "runs", deleted)
			}
			if err != nil {
				s.report("could not delete all old runs", reason.Wrap("GRUNTLED_RESULTS_DIR can't be read or changed", err))
			}
		}
	}
}
