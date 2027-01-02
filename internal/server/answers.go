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

// damagedSuffix is added to the name of an answersFile that can't be used.
const damagedSuffix = ".damaged"

// answers remembers what open pull requests were told, even after a restart. It is safe for concurrent use.
type answers struct {
	dir string
	// shortest is the first wait between two attempts to plan a commit.
	shortest time.Duration

	// mu protects saved and unsaved.
	mu    sync.Mutex
	saved map[int]record
	// unsaved means that the file lacks something that is in saved.
	unsaved bool
}

// record is what is known about one pull request. Each part names the commit that it is about, because they are written at
// different times: one that comes late must not undo another.
type record struct {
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
	// RetriedRun is the ID of a finished plan that doesn't count any more, because somebody asked for another one.
	RetriedRun string `json:"retried_run,omitempty"`
	// RetryComment is the ID of the last comment that asked for that, whether or not its author may.
	RetryComment int64 `json:"retry_comment,omitempty"`
}

// shown is an answer that GitHub has.
type shown struct {
	Head string `json:"head"`
	// Answer is the ID of a run, or the reason why there is none.
	Answer string `json:"answer"`
}

// unchanged says that a commit changes no infrastructure files. That depends on Settings, see config.comparison. With other
// settings, it has to be compared again.
type unchanged struct {
	Head     string `json:"head"`
	Settings string `json:"settings"`
	// AppliedRun is the last successful apply before the comparison. After another one, it has to be compared again too.
	AppliedRun string `json:"applied_run,omitempty"`
}

type savedAnswers struct {
	Schema       int            `json:"schema"`
	PullRequests map[int]record `json:"pull_requests"`
}

// loadAnswers reads what an earlier server saved. After an error, the result can still be used. The answers are then posted
// again, which updates the old ones, and every commit has all its attempts again. The damaged file stays under another name.
func loadAnswers(stateDir string, shortest time.Duration) (*answers, error) {
	a := &answers{dir: stateDir, shortest: shortest, saved: map[int]record{}}
	data, err := os.ReadFile(filepath.Join(stateDir, answersFile))
	if errors.Is(err, fs.ErrNotExist) {
		return a, nil
	}
	if err != nil {
		return a, err
	}
	var saved savedAnswers
	if err = json.Unmarshal(data, &saved); err == nil && saved.Schema != 1 {
		err = fmt.Errorf("it has schema %d, want 1", saved.Schema)
	}
	if err != nil {
		file := filepath.Join(stateDir, answersFile)
		return a, errors.Join(fmt.Errorf("%s: %w", answersFile, err), os.Rename(file, file+damagedSuffix))
	}
	if saved.PullRequests != nil {
		a.saved = saved.PullRequests
	}
	return a, nil
}

// about returns what is known about a pull request, which can be nothing.
func (a *answers) about(number int) record {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saved[number]
}

// update changes what is known about a pull request. If it can't be saved, this server remembers it all the same.
func (a *answers) update(number int, change func(*record)) error {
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
	maps.DeleteFunc(a.saved, func(number int, _ record) bool { return !open[number] })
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
