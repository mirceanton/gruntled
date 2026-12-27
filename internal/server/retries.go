package server

import (
	"maps"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/store"
)

const (
	// maxWait is the longest wait between polls while GitHub is unavailable, and between attempts to plan a commit or to
	// post its result.
	maxWait = 15 * time.Minute
	// maxAttempts is how many plans of a commit may fail for a reason that seems to have nothing to do with it. A commit
	// can cause such failures too, for example by using up all memory, so it can't have more.
	maxAttempts = 5
)

// longer returns the wait that follows another one: twice as long, up to maxWait. shortest is the first wait. If that is
// longer than maxWait, every wait is.
func longer(wait, shortest time.Duration) time.Duration {
	return min(max(2*wait, shortest), max(maxWait, shortest))
}

// retries holds the commits for which something failed and will be tried again. It is safe for concurrent use.
type retries struct {
	// shortest is the first wait.
	shortest time.Duration

	// mu protects commits.
	mu      sync.Mutex
	commits map[store.PullRequest]retry
}

// retry says when to try a commit again.
type retry struct {
	wait  time.Duration
	after time.Time
	// attempts counts the plans that failed after the commit was fetched.
	attempts int
}

func newRetries(shortest time.Duration) *retries {
	return &retries{shortest: shortest, commits: map[store.PullRequest]retry{}}
}

// due reports whether a commit doesn't have to wait.
func (r *retries) due(pr store.PullRequest) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !time.Now().Before(r.commits[pr].after)
}

// waited returns how long the last wait of a commit was, or 0 if nothing has failed yet.
func (r *retries) waited(pr store.PullRequest) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.commits[pr].wait
}

// lastAttempt reports whether the next failure counts against the pull request.
func (r *retries) lastAttempt(pr store.PullRequest) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.commits[pr].attempts+1 >= maxAttempts
}

// postpone makes the next attempt wait longer than the last. counts says whether this attempt is one of
// maxAttempts.
func (r *retries) postpone(pr store.PullRequest, counts bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.commits[pr]
	next.wait = longer(next.wait, r.shortest)
	next.after = time.Now().Add(next.wait)
	if counts {
		next.attempts++
	}
	r.commits[pr] = next
}

// keep forgets every commit for which wanted returns false. wanted must not use r.
func (r *retries) keep(wanted func(store.PullRequest) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.commits, func(pr store.PullRequest, _ retry) bool { return !wanted(pr) })
}

// forget forgets a commit for which everything worked.
func (r *retries) forget(pr store.PullRequest) {
	r.keep(func(other store.PullRequest) bool { return other != pr })
}
