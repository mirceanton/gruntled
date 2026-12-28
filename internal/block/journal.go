package block

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// A missing block proves nothing after a crash, because someone can have cleared it before anyone looked. So a server has a journal
// for each of its applies as well. It says which ones began and which ones are known to have saved their state. Nothing but the next
// apply replaces it, and gruntled unblock leaves it alone. Whatever damages it can only take proof away, never add any.

// journalName is a file in the state directory, next to the records.
const journalName = "apply-journal"

// The journal has a line for each of these. The first one is journalRun with the run's ID.
const (
	journalRun = "run"
	// journalHidden says that something can change a state without a line in here.
	journalHidden = "hidden"
	// journalLocked has the random ID of an apply, the quoted name of its unit and the ID of the lock that it holds.
	journalLocked = "locked"
	// journalApplies and journalSaved have that random ID too.
	journalApplies = "applies"
	journalSaved   = "saved"
	journalClosed  = "closed"
)

// If a line was cut, the next one continues it. These keep both from being taken for something else.
var (
	journalID = regexp.MustCompile(`^[A-Z2-7]{26}$`)
	lockID    = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// Lock is a lock of a unit's state that an apply is known to have held.
type Lock struct {
	Unit string `json:"unit"`
	ID   string `json:"id"`
}

// StartJournal replaces the journal by an empty one for a run. After an error, the run must not start anything that could apply something.
// hidden means that something in it can do that without the journal, so that this never proves anything.
func StartJournal(state, runID string, hidden bool) error {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	name := filepath.Join(state, journalName)
	file, err := os.OpenFile(name+tempSuffix, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(file, journalRun, runID)
	if hidden && err == nil {
		_, err = fmt.Fprintln(file, journalHidden)
	}
	if err = errors.Join(err, file.Sync(), file.Close()); err == nil {
		err = os.Rename(file.Name(), name)
	}
	if err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	return syncDir(state)
}

// Journal is what one apply of a unit writes to the journal. A nil one is for a run without a journal and writes nothing.
type Journal struct {
	state, runID, id string
	// known means that there is a line about it.
	known bool
}

// OpenJournal returns the journal of a run for one more apply.
func OpenJournal(state, runID string) *Journal {
	return &Journal{state: state, runID: runID, id: rand.Text()}
}

// Locked records that this apply holds a lock. Only that makes it certain later whose lock it is.
func (j *Journal) Locked(lock Lock) error {
	if !lockID.MatchString(lock.ID) {
		return errors.New("the lock has no ID that gruntled knows")
	}
	return j.add(journalLocked, " "+strconv.Quote(lock.Unit)+" "+lock.ID)
}

// Applies records that OpenTofu may change something from now on. After an error, it must not.
func (j *Journal) Applies() error { return j.add(journalApplies, "") }

// Saved records that this apply is over, and that the state is known to be saved.
func (j *Journal) Saved() error {
	if j == nil || !j.known {
		return nil
	}
	return j.add(journalSaved, "")
}

func (j *Journal) add(what, more string) error {
	if j == nil {
		return nil
	}
	file, text, err := lockJournal(j.state, j.runID)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if slices.Contains(strings.Split(string(text), "\n"), journalClosed) {
		return errJournalClosed
	}
	err = addLine(file, what+" "+j.id+more)
	j.known = j.known || err == nil
	return err
}

var errJournalClosed = errors.New("the server that started this apply is gone, and another one goes on without it")

func addLine(file *os.File, line string) error {
	_, err := file.WriteString(line + "\n")
	return errors.Join(err, file.Sync())
}

// lockJournal returns the journal of a run and what is in it. Closing the file unlocks it. It never creates one, because a new one
// would lack what the old one had.
func lockJournal(state, runID string) (*os.File, []byte, error) {
	name := filepath.Join(state, journalName)
	file, err := os.OpenFile(name, os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		return nil, nil, err
	}
	// Nobody holds it for longer than it takes to add a line.
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
	var text []byte
	if err == nil {
		text, err = io.ReadAll(file)
	}
	if err == nil && !bytes.HasPrefix(text, []byte(journalRun+" "+runID+"\n")) {
		err = errOtherRun
	}
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	return file, text, nil
}

// errOtherRun means that the journal is about another run. That is so until StartJournal was called, and once the next run did.
var errOtherRun = errors.New("the journal of the apply belongs to another run")

// CloseJournal returns nil as its error only if it is certain that no apply of a run has lost a state, and that none begins any more.
// left are the locks that the run may have left behind.
func CloseJournal(state, runID string) (left []Lock, err error) {
	file, text, err := lockJournal(state, runID)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	found, err := parseJournal(text)
	if err != nil {
		return nil, err
	}
	if !found.closed {
		// Something can have outlived the server.
		if err := addLine(file, journalClosed); err != nil {
			return nil, err
		}
	}
	switch {
	case len(found.unsaved) > 0:
		return nil, errors.New("something was being applied, and nobody knows whether its state was saved")
	case found.hidden:
		return nil, errors.New("hooks or run_cmd can have applied something that the journal lacks")
	}
	for _, id := range slices.Sorted(maps.Keys(found.locks)) {
		left = append(left, found.locks[id])
	}
	return left, nil
}

// Hides reports whether something in a run could apply something without the journal. It counts an error as yes, but not that the run never
// got as far as its journal, because then it can't have applied anything.
func Hides(state, runID string) bool {
	file, text, err := lockJournal(state, runID)
	if err != nil {
		return !errors.Is(err, errOtherRun) && !errors.Is(err, fs.ErrNotExist)
	}
	defer func() { _ = file.Close() }()
	found, err := parseJournal(text)
	return err != nil || found.hidden
}

// Unsaved reports whether something that the journal knows about may not have saved its state. It counts an error as yes.
func Unsaved(state, runID string) bool {
	file, text, err := lockJournal(state, runID)
	if err != nil {
		return true
	}
	defer func() { _ = file.Close() }()
	found, err := parseJournal(text)
	return err != nil || len(found.unsaved) > 0
}

type parsedJournal struct {
	hidden, closed bool
	// unsaved and locks have the IDs of the applies that aren't over.
	unsaved map[string]bool
	locks   map[string]Lock
}

func parseJournal(text []byte) (parsedJournal, error) {
	found := parsedJournal{unsaved: make(map[string]bool), locks: make(map[string]Lock)}
	lines := strings.Split(string(text), "\n")
	last := len(lines) - 1
	if lines[last] != "" {
		return found, errors.New("the last line of the journal is incomplete")
	}
	known := make(map[string]bool)
	for _, line := range lines[1:last] {
		what, about, _ := strings.Cut(line, " ")
		id, more, _ := strings.Cut(about, " ")
		valid := journalID.MatchString(id) && (more == "" || what == journalLocked)
		switch {
		case line == journalHidden:
			found.hidden = true
		case line == journalClosed:
			found.closed = true
		case what == journalLocked && valid:
			quoted, err := strconv.QuotedPrefix(more)
			unit, unquoteErr := strconv.Unquote(quoted)
			lock := strings.TrimPrefix(strings.TrimPrefix(more, quoted), " ")
			if valid = err == nil && unquoteErr == nil && lockID.MatchString(lock); valid {
				found.locks[id], known[id] = Lock{Unit: unit, ID: lock}, true
			}
		case what == journalApplies && valid:
			found.unsaved[id], known[id] = true, true
		case what == journalSaved && known[id] && valid:
			delete(found.unsaved, id)
			delete(found.locks, id)
		default:
			valid = false
		}
		if !valid && line != journalHidden && line != journalClosed {
			return found, fmt.Errorf("the journal has a line that can't be read: %q", line)
		}
	}
	return found, nil
}
