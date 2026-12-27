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

	"github.com/mirceanton/gruntled/internal/store"
)

// answersFile is in the state directory. It holds what no run can: a run belongs to one commit, but a pull request keeps
// its comment, and some pull requests have no run at all.
const answersFile = "pull-requests.json"

// answers remembers what open pull requests were told, even after a restart. It is safe for concurrent use.
type answers struct {
	file string

	// mu protects saved.
	mu    sync.Mutex
	saved map[int]answered
}

// answered is what is known about one pull request.
type answered struct {
	// Head is the commit that the rest is about.
	Head string `json:"head"`
	// UnchangedPaths is the value of GRUNTLED_INFRA_PATHS if the commit changes nothing in it. With another value, it has
	// to be compared again.
	UnchangedPaths string `json:"unchanged_paths,omitempty"`
	// Check and Comment are the IDs of the answers that GitHub has. A run records its check itself.
	Check   string `json:"check,omitempty"`
	Comment string `json:"comment,omitempty"`
}

type savedAnswers struct {
	Schema       int              `json:"schema"`
	PullRequests map[int]answered `json:"pull_requests"`
}

// loadAnswers reads what an earlier server saved. After an error, the result can still be used. The answers are then posted
// again, which updates the old ones.
func loadAnswers(stateDir string) (*answers, error) {
	a := &answers{file: filepath.Join(stateDir, answersFile), saved: map[int]answered{}}
	data, err := os.ReadFile(a.file)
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

// about returns what is known about a pull request's commit, which can be nothing.
func (a *answers) about(pr store.PullRequest) answered {
	a.mu.Lock()
	defer a.mu.Unlock()
	if known := a.saved[pr.Number]; known.Head == pr.Head {
		return known
	}
	return answered{Head: pr.Head}
}

// update changes what is known about a pull request's commit, and forgets its other commits. If it can't be saved, this
// server remembers it all the same.
func (a *answers) update(pr store.PullRequest, change func(*answered)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	known := a.saved[pr.Number]
	if known.Head != pr.Head {
		known = answered{Head: pr.Head}
	}
	change(&known)
	a.saved[pr.Number] = known
	return a.save()
}

// keep forgets every pull request that isn't open any more.
func (a *answers) keep(open map[int]bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	before := len(a.saved)
	maps.DeleteFunc(a.saved, func(number int, _ answered) bool { return !open[number] })
	if len(a.saved) == before {
		return nil
	}
	return a.save()
}

// save replaces the file whole, so a server that is killed leaves the old or the new one.
func (a *answers) save() error {
	data, err := json.MarshalIndent(savedAnswers{1, a.saved}, "", "  ")
	if err != nil {
		return err
	}
	temporary := a.file + ".tmp"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(temporary, a.file)
}
