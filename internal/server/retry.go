package server

import (
	"context"
	"slices"
	"time"

	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

const (
	// lookForRequests is how often the server looks for requests of the private UI between polls.
	lookForRequests = 2 * time.Second
	// commentOverlap is how far back each search for comments goes, because GitHub may list a comment late.
	commentOverlap = time.Minute
)

// takeRetries finds out which finished plans somebody wants to have again. Those don't count any more, so the poll that calls this
// queues another one. A request is only about a plan that is the answer to an open pull request's newest commit. For any other commit
// it is dropped, because that one either waits for a plan already or doesn't need one.
func (s *server) takeRetries(ctx context.Context, open []pullRequest) (problems []problem) {
	plans, complete := make(map[int]*store.Run), true
	for _, pr := range s.toAnswer(open) {
		// The poll reports the error.
		found, _, err := s.find(pr)
		complete = complete && err == nil
		if found != nil && found.run != nil && found.run.NotPlanned() != result.UnsavedState {
			plans[pr.Number] = found.run
		}
	}
	requests, err := store.RetryRequests(s.config.requestsDir)
	for _, id := range requests {
		asked := false
		for number, plan := range plans {
			if plan.ID == id {
				asked = true
				s.retryPlan(plan, "private UI", 0)
				delete(plans, number)
			}
		}
		if asked || complete {
			if endErr := store.EndRetryRequest(s.config.requestsDir, id); endErr != nil {
				err = endErr
			}
		}
	}
	if err != nil {
		problems = append(problems, problem{"requests", "could not read what the private UI asks for",
			reason.Wrap("GRUNTLED_REQUESTS_DIR can't be used", err), nil})
	}
	if err := s.takeComments(ctx, plans); err != nil && ctx.Err() == nil {
		problems = append(problems, problem{"comments " + err.Error(), "could not look for comments that ask for another plan", err, nil})
	}
	return problems
}

// takeComments looks for comments that ask for another one of these plans. Only who can push to the repo may ask, because that is who
// can start a plan anyway, and everyone can comment on a public repo.
func (s *server) takeComments(ctx context.Context, plans map[int]*store.Run) error {
	if len(plans) == 0 {
		return nil
	}
	var oldest time.Time
	for _, plan := range plans {
		if oldest.IsZero() || plan.EndedAt().Before(oldest) {
			oldest = plan.EndedAt()
		}
	}
	since := s.commentsSeen.Add(-commentOverlap)
	if since.Before(oldest) {
		since = oldest
	}
	comments, newest, err := s.forge.RetryComments(ctx, since)
	if err != nil {
		return err
	}
	allowed := make(map[string]bool)
	for _, comment := range comments {
		plan := plans[comment.PR]
		// What was asked before the plan ended can't be about its result. Clocks can differ, so a comment also counts only once.
		if plan == nil || comment.CreatedAt.Before(plan.EndedAt()) || comment.ID <= s.answers.about(comment.PR).RetryComment {
			continue
		}
		may, known := allowed[comment.User]
		if !known {
			if may, err = s.forge.CanPush(ctx, comment.User); err != nil {
				// The next poll finds this comment again.
				return err
			}
			allowed[comment.User] = may
		}
		if !may {
			s.log.Warn("ignored a comment that asks for another plan, because its author can't push to the repo", "pr", comment.PR)
			s.remember(comment.PR, func(known *record) { known.RetryComment = comment.ID })
			continue
		}
		s.retryPlan(plan, "comment", comment.ID)
		delete(plans, comment.PR)
	}
	if newest.After(s.commentsSeen) {
		s.commentsSeen = newest
	}
	return nil
}

// retryPlan makes a plan not count any more, so that its commit is planned again with all its attempts. comment is the ID of the
// comment that asked for it, or 0.
func (s *server) retryPlan(plan *store.Run, from string, comment int64) {
	s.log.Info("somebody asked for another plan", "pr", plan.PR(), "commit", plan.Head(), "run", plan.ID, "from", from)
	s.remember(plan.PR(), func(known *record) {
		known.RetriedRun, known.RetryComment = plan.ID, max(comment, known.RetryComment)
		if !known.Attempts.Unsaved {
			known.Attempts = attempts{}
		}
	})
}

// watchRequests makes the next poll happen now when the private UI asks for something. It does so only once for each request, so that
// a poll that fails isn't repeated without a wait.
func (s *server) watchRequests(ctx context.Context) {
	tick := time.NewTicker(lookForRequests)
	defer tick.Stop()
	var seen []string
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		// A poll reports the error.
		requests, _ := store.RetryRequests(s.config.requestsDir)
		if slices.ContainsFunc(requests, func(id string) bool { return !slices.Contains(seen, id) }) {
			s.pollNow()
		}
		seen = requests
	}
}
