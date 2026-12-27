package server

import (
	"sync"

	"github.com/mirceanton/gruntled/internal/store"
)

// backlog knows which commits wait for a plan. The queue doesn't: a plan that can't start leaves it, and a later poll adds it
// again. It is safe for concurrent use.
type backlog struct {
	mu sync.Mutex
	// known is false until a poll has listed the pull requests.
	known   bool
	waiting []store.PullRequest
	// planning is the commit whose plan has started. It is the zero value if none has.
	planning store.PullRequest
}

// set replaces what waits with what a poll found. A plan that has started can be part of it.
func (b *backlog) set(waiting []store.PullRequest) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.known, b.waiting = true, waiting
}

// start says that the plan of a commit has started. If ended says that nothing was saved, the commit waits again.
func (b *backlog) start(pr store.PullRequest) (ended func(saved bool)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.planning = pr
	return func(saved bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.planning = store.PullRequest{}
		if !saved {
			return
		}
		var left []store.PullRequest
		for _, other := range b.waiting {
			if other != pr {
				left = append(left, other)
			}
		}
		b.waiting = left
	}
}

// len returns how many commits wait, and whether anybody knows.
func (b *backlog) len() (length int, known bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, pr := range b.waiting {
		if pr != b.planning {
			length++
		}
	}
	return length, b.known
}
