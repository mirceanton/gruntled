package store

import (
	"errors"
	"io/fs"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/clock"
	"github.com/mirceanton/gruntled/internal/result"
)

const (
	// rereadAfter is how long a run that can't be used stays as it was read. Its files may be replaced, or an error may pass,
	// but reading them again each time would cost too much.
	rereadAfter = 5 * time.Minute
	// abandonedAfter is how long a run must be seen as running without being the one that this server is running. A run is on
	// disk a moment before the server says so.
	abandonedAfter = time.Minute
)

// Digest is what is worth remembering about a run.
type Digest struct {
	ID string
	// Outcome is Unknown if anything about the run can't be used, also when it says that it failed.
	Outcome Outcome
	// At is when the run ended, or started if nobody knows when it ended.
	At clock.Moment
	// Took is nil if nobody knows.
	Took *time.Duration
	// Units has the number of units for each status. It is nil if they aren't known.
	Units map[result.Status]int

	// undecided says why the run may be fine although it can't be used now. It is empty for any other.
	undecided string
	// unsaved is true if someone may need the run to recover a state.
	unsaved bool
	// unended is true if the run never said how it ended, whatever Outcome makes of that.
	unended bool
}

// History remembers the runs of a results directory that are over, so that each is read only once. It belongs to the server
// that has the directory for itself. It is safe for concurrent use, but everything waits while the directory doesn't answer.
type History struct {
	root  string
	clock clock.Clock

	// mu protects known.
	mu    sync.Mutex
	known map[string]remembered

	// runningMu protects running, the ID of the run that this server is running. It isn't held while files are read.
	runningMu sync.Mutex
	running   string
}

// remembered also holds runs that are running.
type remembered struct {
	Digest
	// read is when the server read it or, if it seems to be running, when that was last certain or first noticed.
	read time.Duration
}

// NewHistory returns what there is to know about the runs under root.
func NewHistory(root string, clock clock.Clock) *History {
	return &History{root: root, clock: clock, known: make(map[string]remembered)}
}

// SetRunning says which run this server is running now, or none if id is empty.
func (h *History) SetRunning(id string) {
	h.runningMu.Lock()
	defer h.runningMu.Unlock()
	h.running = id
}

func (h *History) isRunning(id string) bool {
	h.runningMu.Lock()
	defer h.runningMu.Unlock()
	return h.running == id
}

// Of returns the runs of a kind, or an error if one of them can't be read.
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
	runs, err := OpenRuns(h.root, h.clock.Now)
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
	_, now := h.clock()
	before, found := h.known[id.name]
	if found {
		before.At = h.clock.Settle(before.At)
		h.known[id.name] = before
		switch before.Outcome {
		case IsRunning:
		case Unknown, NotFinished:
			if now-before.read < rereadAfter {
				return before.Digest, nil
			}
		default:
			return before.Digest, nil
		}
	}
	// This comes before reading, because the run may end meanwhile.
	own := h.isRunning(id.name)
	run, err := readRun(runs.dir(id), id, h.clock.Now)
	if err != nil {
		return Digest{}, err
	}
	digest, read := Digest{ID: id.name, Outcome: run.outcome, undecided: run.undecided, unsaved: run.unsaved, unended: run.outcome == IsRunning}, now
	at := run.StartedAt
	if run.EndedAt != nil {
		// The clock may have been set back in between.
		took := max(0, run.EndedAt.Sub(run.StartedAt))
		at, digest.Took = *run.EndedAt, &took
	}
	digest.At = before.At
	if !found || !at.Equal(before.At.Written()) {
		digest.At = h.clock.Notice(at)
	}
	if len(run.Units) > 0 {
		digest.Units = make(map[result.Status]int)
		for _, unit := range run.Units {
			digest.Units[unit.Status]++
		}
	}
	if run.Problem != "" {
		digest.Outcome, digest.Took, digest.Units = Unknown, nil, nil
	}
	if run.outcome == IsRunning && !own && found {
		switch {
		case before.Outcome != IsRunning:
			digest.Outcome = NotFinished
		case now-before.read >= abandonedAfter:
			// No other server can be running it, so the one that did was killed, unless someone uses the CLI.
			digest.Outcome = NotFinished
		default:
			read = before.read
		}
	}
	h.known[id.name] = remembered{digest, read}
	return digest, nil
}
