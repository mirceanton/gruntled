package server

import (
	"maps"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/store"
)

// maxWait is the longest wait between polls while GitHub is unavailable, and between attempts to plan a commit or to post
// its result.
const maxWait = 15 * time.Minute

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
	// never means that nothing is left to try.
	never bool
}

func newRetries(shortest time.Duration) *retries {
	return &retries{shortest: shortest, commits: map[store.PullRequest]retry{}}
}

// due reports whether a commit doesn't have to wait.
func (r *retries) due(pr store.PullRequest) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.commits[pr].never && !time.Now().Before(r.commits[pr].after)
}

// waited returns how long the last wait of a commit was, or 0 if nothing has failed yet.
func (r *retries) waited(pr store.PullRequest) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.commits[pr].wait
}

// settle makes sure that nothing is tried for a commit until it is forgotten.
func (r *retries) settle(pr store.PullRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commits[pr] = retry{never: true}
}

// postpone makes the next attempt wait longer than the last.
func (r *retries) postpone(pr store.PullRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.commits[pr]
	next.wait = longer(next.wait, r.shortest)
	next.after = time.Now().Add(next.wait)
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
