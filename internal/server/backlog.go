package server

import (
	"slices"
	"sync"

	"github.com/mirceanton/gruntled/internal/store"
)

// backlog knows which commits wait for a plan, an apply or a drift check, see toApply and toCheck. The queue doesn't: work that can't
// start leaves it, and a later poll adds it again. It is safe for concurrent use.
type backlog struct {
	mu sync.Mutex
	// known is false until a poll has listed the pull requests.
	known   bool
	waiting []store.PullRequest
	// planning is the commit whose plan, apply or drift check has started. It is the zero value if none has.
	planning store.PullRequest
	// saved holds commits whose run was saved since the last call of set. The poll that calls it may not have seen that.
	saved []store.PullRequest
}

// set replaces what waits with what a poll found. A plan that has started can be part of it.
func (b *backlog) set(waiting []store.PullRequest) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.known, b.waiting = true, slices.DeleteFunc(waiting, func(pr store.PullRequest) bool { return slices.Contains(b.saved, pr) })
	b.saved = nil
}

// start says that the plan, apply or drift check of a commit has started.
func (b *backlog) start(pr store.PullRequest) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.planning = pr
}

// end says that an attempt is over, whether or not Terragrunt had started. If nothing was saved, the commit
// waits again.
func (b *backlog) end(pr store.PullRequest, saved bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.planning = store.PullRequest{}
	if saved {
		b.saved = append(b.saved, pr)
		b.waiting = slices.DeleteFunc(b.waiting, func(other store.PullRequest) bool { return other == pr })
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
