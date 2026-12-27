package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/store"
)

// answersFile is in the state directory. It holds what no run can: a run belongs to one commit, but a pull request keeps
// its comment, and some pull requests have no run at all.
const answersFile = "pull-requests.json"

// answers remembers what open pull requests were told, even after a restart. It is safe for concurrent use.
type answers struct {
	dir string
	// shortest is the first wait between two attempts to plan a commit.
	shortest time.Duration

	// mu protects saved and unsaved.
	mu    sync.Mutex
	saved map[int]answered
	// unsaved means that the file lacks something that is in saved.
	unsaved bool
}

// answered is what is known about one pull request. Each part names the commit that it is about, because they are written at
// different times: one that comes late must not undo another.
type answered struct {
	// Check and Comment are what GitHub shows. A run records its check itself.
	Check   shown `json:"check,omitzero"`
	Comment shown `json:"comment,omitzero"`
	// NoComment means that GitHub was searched and the pull request has no comment. If neither this nor Comment is set,
	// there can be one.
	NoComment bool `json:"no_comment,omitempty"`
	// Unchanged is a commit that changes no infrastructure files.
	Unchanged unchanged `json:"unchanged,omitzero"`
	// Attempts is about the attempts to plan the newest commit, while that has no result.
	Attempts attempts `json:"attempts,omitzero"`
}

// shown is an answer that GitHub has.
type shown struct {
	Head string `json:"head"`
	// Answer is the ID of a run, or the reason why there is none.
	Answer string `json:"answer"`
}

// unchanged says that a commit changes nothing in Paths, which is a value of GRUNTLED_INFRA_PATHS. With another value, it has
// to be compared again.
type unchanged struct {
	Head  string `json:"head"`
	Paths string `json:"paths"`
}

type savedAnswers struct {
	Schema       int              `json:"schema"`
	PullRequests map[int]answered `json:"pull_requests"`
}

// loadAnswers reads what an earlier server saved. After an error, the result can still be used. The answers are then posted
// again, which updates the old ones.
func loadAnswers(stateDir string, shortest time.Duration) (*answers, error) {
	a := &answers{dir: stateDir, shortest: shortest, saved: map[int]answered{}}
	data, err := os.ReadFile(filepath.Join(stateDir, answersFile))
	if errors.Is(err, fs.ErrNotExist) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	var saved savedAnswers
	if err := json.Unmarshal(data, &saved); err != nil {
		return a, fmt.Errorf("%s: %w", answersFile, err)
	}
	if saved.Schema != 1 {
		return a, fmt.Errorf("%s has schema %d, want 1", answersFile, saved.Schema)
	}
	if saved.PullRequests != nil {
		a.saved = saved.PullRequests
	}
	return a, nil
}

// about returns what is known about a pull request, which can be nothing.
func (a *answers) about(number int) answered {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saved[number]
}

// update changes what is known about a pull request. If it can't be saved, this server remembers it all the same.
func (a *answers) update(number int, change func(*answered)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	known := a.saved[number]
	change(&known)
	if known == a.saved[number] && !a.unsaved {
		return nil
	}
	a.saved[number] = known
	return a.save()
}

// keep forgets every pull request that isn't open any more.
func (a *answers) keep(open map[int]bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	before := len(a.saved)
	maps.DeleteFunc(a.saved, func(number int, _ answered) bool { return !open[number] })
	if len(a.saved) == before && !a.unsaved {
		return nil
	}
	return a.save()
}

// save replaces the file. It needs a.mu to be held.
func (a *answers) save() error {
	err := store.SaveJSON(a.dir, answersFile, savedAnswers{1, a.saved})
	a.unsaved = err != nil
	return err
}
