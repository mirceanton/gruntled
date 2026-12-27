// Package block keeps the records that stop applies from starting while a state may not be saved.
//
// A record is written before OpenTofu may change anything, and only deleted once the state is known to be saved. So if
// something kills OpenTofu, gruntled or the whole machine in between, it stays and blocks. Each apply has a record of its own,
// so clearing one never clears another.
package block

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/disk"
)

const (
	// dirName is the directory of the records in a state directory.
	dirName = "blocked"
	// OwnDir is the name of a state directory that is in a repo. git ignores everything in it.
	OwnDir = ".gruntled"

	recordSuffix = ".json"
	stdoutSuffix = ".stdout"
	stderrSuffix = ".stderr"
	tempSuffix   = ".new"
)

// Block says that a state may not have been saved. It is private.
type Block struct {
	Schema int       `json:"schema"`
	Since  time.Time `json:"since"`
	// RunID is the run whose private log says more. It is empty if that isn't known.
	RunID string `json:"run_id"`
	// Unit is the path of the unit in Dir, or empty if nobody knows whose state it is.
	Unit string `json:"unit"`
	// Dir is the absolute path of the working directory that the state belongs to.
	Dir string `json:"dir"`

	// Running is true as long as OpenTofu or the process that watches it is still there, so the state may yet be saved.
	Running bool `json:"-"`
	path    string
}

// File is the record itself.
func (b *Block) File() string { return b.path + recordSuffix }

// Outputs returns the files that hold what OpenTofu printed. They can be missing.
func (b *Block) Outputs() []string { return []string{b.path + stdoutSuffix, b.path + stderrSuffix} }

// Remove deletes a block that is resolved.
func (b *Block) Remove() error {
	for _, file := range append(b.Outputs(), b.File()) {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// save writes the record so that it survives a crash of the machine.
func (b *Block) save() error {
	b.Schema, b.Since = 1, b.Since.UTC().Truncate(time.Second)
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.OpenFile(b.path+tempSuffix, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err == nil {
		err = os.Rename(file.Name(), b.File())
	}
	if err != nil {
		return errors.Join(err, os.Remove(file.Name()))
	}
	return syncDir(filepath.Dir(b.path))
}

func syncDir(dir string) error {
	file, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

// create makes the directory of the records and gives the block a name in it.
func (b *Block) create(state string) error {
	dir := filepath.Join(state, dirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if filepath.Base(state) == OwnDir {
		ignore := filepath.Join(state, ".gitignore")
		if _, err := os.Lstat(ignore); errors.Is(err, fs.ErrNotExist) {
			if err := os.WriteFile(ignore, []byte("*\n"), 0o600); err != nil {
				return err
			}
		}
	}
	// The directories may be new, and without them the record would be lost too.
	if err := errors.Join(syncDir(state), syncDir(filepath.Dir(state))); err != nil {
		return err
	}
	if b.Since.IsZero() {
		b.Since = time.Now()
	}
	b.path = filepath.Join(dir, namePrefix(b.RunID)+strconv.Itoa(os.Getpid())+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	return nil
}

// namePrefix ends in a character that no run ID has, because one run ID can be the start of another.
func namePrefix(runID string) string { return runID + "_" }

// Add blocks applies until someone resolves it.
func Add(state string, b Block) error {
	if err := b.create(state); err != nil {
		return err
	}
	return b.save()
}

// reservedOutput is how many bytes OpenTofu can print to Stderr even if the disk is full by then. A state must fit in it.
const reservedOutput = 8 << 20

// Pending is an apply that is about to start or is running. As long as OpenTofu has Stdout, List says that it is running.
type Pending struct {
	Block
	// Stdout and Stderr are for OpenTofu. If it can't save a state anywhere else, it prints it.
	Stdout, Stderr *os.File
	saved          bool
}

// Prepare creates the files for an apply. They block nothing before Start.
func Prepare(state string, b Block) (*Pending, error) {
	p := &Pending{Block: b}
	if err := p.create(state); err != nil {
		return nil, err
	}
	for _, output := range []struct {
		file     **os.File
		suffix   string
		reserved int64
	}{{&p.Stdout, stdoutSuffix, reservedOutput / 8}, {&p.Stderr, stderrSuffix, reservedOutput}} {
		file, err := os.OpenFile(p.path+output.suffix, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, err
		}
		*output.file = file
		if err := disk.Reserve(file, output.reserved); errors.Is(err, syscall.ENOSPC) {
			return nil, err
		}
		// On other errors, the output only survives as long as there is space.
	}
	return p, syscall.Flock(int(p.Stdout.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// Start blocks applies from now on, whatever happens to this process.
func (p *Pending) Start() error {
	err := p.save()
	p.saved = err == nil
	return err
}

// Started reports whether Start was called and worked.
func (p *Pending) Started() bool { return p.saved }

// Finish says how the apply ended. If its state is saved it blocks nothing any more, otherwise it goes on blocking. The
// outputs only stay if they are needed or keepOutput is true.
func (p *Pending) Finish(stateSaved, keepOutput bool) error {
	var err error
	if stateSaved {
		if p.saved {
			err = os.Remove(p.File())
		}
		if !keepOutput {
			err = errors.Join(err, os.Remove(p.Stdout.Name()), os.Remove(p.Stderr.Name()))
		}
	} else if _, missing := os.Lstat(p.File()); missing != nil {
		// Without a record so far, or if someone has deleted it too early.
		err = p.save()
	}
	// OpenTofu can leave a process behind that shares the lock. This unlocks it for all of them.
	return errors.Join(err, syscall.Flock(int(p.Stdout.Fd()), syscall.LOCK_UN))
}

// List returns every block in a state directory. After an error, nobody knows whether applies are blocked.
func List(state string) ([]Block, error) {
	files, err := os.ReadDir(filepath.Join(state, dirName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var blocks []Block
	for _, file := range files {
		name, isRecord := strings.CutSuffix(file.Name(), recordSuffix)
		if !isRecord {
			continue
		}
		b := Block{path: filepath.Join(state, dirName, name)}
		// This must come first: an apply that has just ended has already deleted its record if it saved the state.
		running, err := locked(b.path + stdoutSuffix)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(b.File())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &b); err != nil || b.Schema != 1 || b.Dir == "" {
			return nil, &DamagedError{File: b.File()}
		}
		b.Running = running
		blocks = append(blocks, b)
	}
	return blocks, nil
}

// DamagedError means that a record can't be understood. It blocks like any other.
type DamagedError struct {
	// File is private.
	File string
}

func (e *DamagedError) Error() string {
	return "the record of a block is damaged or from another version of gruntled"
}

// locked reports whether a process has locked a file. A missing file isn't locked.
func locked(path string) (bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	// Closing the file unlocks it again.
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

// Leftovers returns the outputs of a run's applies that are still there, with or without a record. Only their files are set.
func Leftovers(state, runID string) ([]Block, error) {
	dir := filepath.Join(state, dirName)
	files, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var outputs []Block
	for _, file := range files {
		if name, found := strings.CutSuffix(file.Name(), stdoutSuffix); found && strings.HasPrefix(name, namePrefix(runID)) {
			outputs = append(outputs, Block{path: filepath.Join(dir, name)})
		}
	}
	return outputs, nil
}

// orphanAge is how old an output must be before it counts as left behind. A new one may not be locked yet.
const orphanAge = time.Minute

// Clean deletes outputs that belong to no block and to no process any more, because something killed gruntled before the
// apply had started. They hold a readable plan.
func Clean(state string) error {
	dir := filepath.Join(state, dirName)
	files, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var problems error
	for _, file := range files {
		name := strings.TrimSuffix(strings.TrimSuffix(file.Name(), stdoutSuffix), stderrSuffix)
		if name == file.Name() {
			continue
		}
		info, err := file.Info()
		if err != nil || time.Since(info.ModTime()) < orphanAge {
			continue
		}
		if running, err := locked(filepath.Join(dir, name+stdoutSuffix)); running || err != nil {
			continue
		}
		// This comes after the lock, because the record is written while that is held.
		if _, err := os.Lstat(filepath.Join(dir, name+recordSuffix)); !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, file.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			problems = errors.Join(problems, err)
		}
	}
	return problems
}

// printedState is what OpenTofu says when it can't write an errored.tfstate and prints the state instead.
var printedState = []byte("Failed to create local state file")

// PrintedState returns the outputs of a block that hold a printed state. Nobody but the user can tell whether it was
// recovered, so the files must stay until the user deletes them.
func (b *Block) PrintedState() ([]string, error) {
	var found []string
	for _, file := range b.Outputs() {
		text, err := os.ReadFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return found, fmt.Errorf("can't tell whether OpenTofu printed a state: %w", err)
		}
		if bytes.Contains(text, printedState) {
			found = append(found, file)
		}
	}
	return found, nil
}
