package store

import (
	"errors"
	"io/fs"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
)

// rereadAfter is how long a run that can't be used stays as it was read. Its files may be replaced, or an error may pass, but
// reading them again each time would cost too much.
const rereadAfter = 5 * time.Minute

// Digest is what is worth remembering about a run.
type Digest struct {
	ID string
	// Outcome is Unknown if anything about the run can't be used, also when it says that it failed.
	Outcome Outcome
	// At is when the run ended, or started if nobody knows when it ended. If that can't be right, it is when the run was
	// noticed.
	At time.Time
	// Took is nil if nobody knows.
	Took *time.Duration
	// Units has the number of units for each status. It is nil if they aren't known.
	Units map[result.Status]int
}

// History remembers the runs of a results directory that are over, so that each is read only once. It is safe for concurrent
// use, but everything waits while the directory doesn't answer.
type History struct {
	root string
	now  func() time.Time

	// mu protects known.
	mu    sync.Mutex
	known map[string]remembered
}

type remembered struct {
	Digest
	read time.Time
}

// NewHistory returns what there is to know about the runs under root. now returns the current time.
func NewHistory(root string, now func() time.Time) *History {
	return &History{root: root, now: now, known: make(map[string]remembered)}
}

// Of returns the runs of a kind, newest first, or an error if one of them can't be read.
func (h *History) Of(kind result.Kind) ([]Digest, error) {
	runs, err := h.open()
	if err != nil {
		return nil, err
	}
	var digests []Digest
	for _, id := range runs.ids {
		if id.kind != kind {
			continue
		}
		switch digest, err := h.digest(runs, id); {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, err
		default:
			digests = append(digests, digest)
		}
	}
	return digests, nil
}

// open lists the runs, and forgets those that were deleted.
func (h *History) open() (*Runs, error) {
	runs, err := OpenRuns(h.root, h.now)
	if errors.Is(err, fs.ErrNotExist) {
		return &Runs{}, nil
	}
	if err != nil {
		return nil, err
	}
	exists := make(map[string]bool)
	for _, id := range runs.ids {
		exists[id.name] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for name := range h.known {
		if !exists[name] {
			delete(h.known, name)
		}
	}
	return runs, nil
}

func (h *History) digest(runs *Runs, id runID) (Digest, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	before, found := h.known[id.name]
	settled := before.Outcome != Unknown && before.Outcome != NotFinished
	if found && (settled || time.Since(before.read) < rereadAfter) {
		return before.Digest, nil
	}
	run, err := readRun(runs.dir(id), id, h.now)
	if err != nil {
		return Digest{}, err
	}
	runs.checkFinished(run, id)
	digest := Digest{ID: id.name, Outcome: run.outcome, At: run.StartedAt}
	if run.EndedAt != nil {
		// The clock may have been set back in between.
		took := max(0, run.EndedAt.Sub(run.StartedAt))
		digest.At, digest.Took = *run.EndedAt, &took
	}
	if len(run.Units) > 0 {
		digest.Units = make(map[result.Status]int)
		for _, unit := range run.Units {
			digest.Units[unit.Status]++
		}
	}
	if run.Problem != "" {
		digest.Outcome, digest.Took, digest.Units = Unknown, nil, nil
		if now := h.now(); InFuture(digest.At, now) {
			digest.At = now
			if found {
				digest.At = before.At
			}
		}
	}
	if digest.Outcome != IsRunning {
		h.known[id.name] = remembered{digest, time.Now()}
	}
	return digest, nil
}
