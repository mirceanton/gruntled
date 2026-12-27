package block

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	// journalOpened has the quoted name of a unit whose state may be locked from now on.
	journalOpened = "opened"
	// journalApplies and journalSaved have a random ID that they share.
	journalApplies = "applies"
	journalSaved   = "saved"
	journalClosed  = "closed"
)

// StartJournal replaces the journal by an empty one for a run. After an error, the run must not apply anything.
func StartJournal(state, runID string) error {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	name := filepath.Join(state, journalName)
	file, err := os.OpenFile(name+tempSuffix, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(file, journalRun, runID)
	if err = errors.Join(err, file.Sync(), file.Close()); err == nil {
		err = os.Rename(file.Name(), name)
	}
	if err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	return syncDir(state)
}

// Journal is what one apply of a unit writes to the journal. A nil one is for a run without a journal and writes nothing.
type Journal struct{ state, runID, id string }

// OpenJournal returns the journal of a run for one more apply.
func OpenJournal(state, runID string) *Journal { return &Journal{state, runID, rand.Text()} }

// Opened records that OpenTofu may lock the state of a unit from now on. After an error, it must not start.
func (j *Journal) Opened(unit string) error { return j.add(journalOpened, strconv.Quote(unit)) }

// Applies records that OpenTofu may change something from now on. After an error, it must not.
func (j *Journal) Applies() error {
	if j == nil {
		return nil
	}
	return j.add(journalApplies, j.id)
}

// Saved records that what followed Applies is over and that the state is known to be saved.
func (j *Journal) Saved() error {
	if j == nil {
		return nil
	}
	return j.add(journalSaved, j.id)
}

func (j *Journal) add(what, about string) error {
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
	return addLine(file, what+" "+about)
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
		err = errors.New("the journal of the apply belongs to another run")
	}
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	return file, text, nil
}

// CloseJournal returns nil as its error only if it is certain that no apply of a run has lost a state, and that none begins any more.
// units are those whose state the run may have left locked.
func CloseJournal(state, runID string) (units []string, err error) {
	file, text, err := lockJournal(state, runID)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	lines := strings.Split(string(text), "\n")
	last := len(lines) - 1
	if lines[last] != "" {
		return nil, errors.New("the last line of the journal is incomplete")
	}
	unsaved, closed := make(map[string]bool), false
	for _, line := range lines[1:last] {
		what, about, _ := strings.Cut(line, " ")
		switch what {
		case journalOpened:
			unit, err := strconv.Unquote(about)
			if err != nil {
				return nil, fmt.Errorf("the journal has a line that can't be read: %q", line)
			}
			units = append(units, unit)
		case journalApplies:
			unsaved[about] = true
		case journalSaved:
			delete(unsaved, about)
		case journalClosed:
			closed = true
		default:
			return nil, fmt.Errorf("the journal has a line that can't be read: %q", line)
		}
	}
	if !closed {
		// Something can have outlived the server.
		if err := addLine(file, journalClosed); err != nil {
			return nil, err
		}
	}
	if len(unsaved) > 0 {
		return nil, errors.New("something was being applied, and nobody knows whether its state was saved")
	}
	return units, nil
}
