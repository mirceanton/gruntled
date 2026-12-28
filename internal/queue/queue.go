// Package queue decides what the server does next. It does one thing at a time and drops work that is outdated. The
// rules are in section 5 of docs/design.md.
package queue

import (
	"context"
	"slices"
	"sync"
)

// Kind is a kind of work. Lower ones go first.
type Kind int

const (
	// Apply applies the main branch.
	Apply Kind = iota
	// Plan plans a pull request.
	Plan
	// Drift checks for drift.
	Drift
)

// Item is something to do. Two items that are equal are the same work.
type Item struct {
	Kind Kind
	// PR is the pull request to plan. It is 0 for any other kind.
	PR int
	// Commit is what to apply or plan. It can be empty.
	Commit string
}

// replaces reports whether an item is for the same thing as another one, which is therefore outdated if it isn't equal.
func (i Item) replaces(other Item) bool { return i.Kind == other.Kind && i.PR == other.PR }

// Queue holds the work that waits. It is safe for concurrent use.
type Queue struct {
	do func(context.Context, Item)
	// last reports whether an item goes behind all others of its kind.
	last func(Item) bool
	// added wakes Run up.
	added chan struct{}

	// mu protects waiting, running and what running points to.
	mu      sync.Mutex
	waiting []Item
	running *running
}

type running struct {
	item Item
	stop context.CancelFunc
	// stopping means that stop was called, so the work won't be completed.
	stopping bool
}

// cancel needs Queue.mu to be held.
func (r *running) cancel() {
	r.stopping = true
	r.stop()
}

// New returns an empty queue. Run calls do for each item. do must return soon after its context is cancelled, but not
// before everything it started is gone. Items for which last returns true go behind all others of their kind. last must not
// use the queue. It can be nil.
func New(do func(context.Context, Item), last func(Item) bool) *Queue {
	if last == nil {
		last = func(Item) bool { return false }
	}
	return &Queue{do: do, last: last, added: make(chan struct{}, 1)}
}

// Add queues an item, unless the same work is already waiting or running. It takes the place of older work for the same
// pull request, or of an older apply, that is still waiting. A running plan of an older commit of the same pull request
// is cancelled. It had its turn, so the new plan goes behind the work that waits.
//
// New work never cancels anything else, because an apply that is cut short can leave infrastructure half changed. Only
// stopping can, see Run.
func (q *Queue) Add(item Item) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if r := q.running; r != nil && !r.stopping {
		if r.item == item {
			// Whatever was going to follow it is older than this.
			q.waiting = slices.DeleteFunc(q.waiting, item.replaces)
			return
		}
		if item.Kind == Plan && item.replaces(r.item) {
			r.cancel()
		}
	}
	if i := slices.IndexFunc(q.waiting, item.replaces); i >= 0 {
		q.waiting[i] = item
		return
	}
	q.waiting = append(q.waiting, item)
	select {
	case q.added <- struct{}{}:
	default:
	}
}

// KeepPlans drops every plan for which keep returns false. If it is running, it is cancelled. keep must not use the queue,
// which is locked while it runs.
func (q *Queue) KeepPlans(keep func(Item) bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	outdated := func(item Item) bool { return item.Kind == Plan && !keep(item) }
	q.waiting = slices.DeleteFunc(q.waiting, outdated)
	if r := q.running; r != nil && outdated(r.item) {
		r.cancel()
	}
}

// Run does the queued work until ctx is cancelled. That also cancels what is running, and Run returns once it is gone. An apply is
// only cancelled with applies, so that it can finish after ctx was cancelled.
//
// Call Run only once, because each call does one item at a time.
func (q *Queue) Run(ctx, applies context.Context) {
	for ctx.Err() == nil {
		item, itemCtx, found := q.start(ctx, applies)
		if found {
			q.do(itemCtx, item)
			q.finish()
			continue
		}
		select {
		case <-ctx.Done():
		case <-q.added:
		}
	}
}

// start takes the next item out of the queue, if there is one. Nothing starts after ctx was cancelled.
func (q *Queue) start(ctx, applies context.Context) (Item, context.Context, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if ctx.Err() != nil || len(q.waiting) == 0 {
		return Item{}, nil, false
	}
	next := 0
	for i, item := range q.waiting {
		best := q.waiting[next]
		if item.Kind < best.Kind || item.Kind == best.Kind && q.last(best) && !q.last(item) {
			next = i
		}
	}
	item := q.waiting[next]
	q.waiting = slices.Delete(q.waiting, next, next+1)
	if item.Kind == Apply {
		ctx = applies
	}
	itemCtx, stop := context.WithCancel(ctx)
	q.running = &running{item: item, stop: stop}
	return item, itemCtx, true
}

func (q *Queue) finish() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.running.stop()
	q.running = nil
}
