package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// Outcome is what a saved run may be called. The files of a run can be missing, damaged, from another version or still
// being written, so a run is only Planned, Applied, Clean or Drifted when all of them agree on it.
type Outcome string

const (
	IsRunning      Outcome = "Running"
	Planned        Outcome = "Planned"
	Applied        Outcome = "Applied"
	Clean          Outcome = "Clean"
	Drifted        Outcome = "Drifted"
	DidFail        Outcome = "Failed"
	WasInterrupted Outcome = "Interrupted"
	WasBlocked     Outcome = "Blocked"
	// Unknown means that the files don't say what happened. SavedRun.Problem says why.
	Unknown Outcome = "Unknown"
)

// What applies save. Nothing in this package creates one.
const (
	kindApply   result.Kind   = "apply"
	unitApplied result.Status = "applied"
	runBlocked  Status        = "blocked"
)

// maxJSON is the largest JSON file that is read. A summary has a few hundred bytes for each unit.
const maxJSON = 16 << 20

// SavedRun is a run as its files describe it. Everything in it except the ID is untrusted text.
type SavedRun struct {
	ID        string
	Kind      result.Kind
	PR        int
	Title     string
	Commit    string
	Head      string
	Attempt   int
	StartedAt time.Time
	// EndedAt is nil if the run hasn't ended, or nobody knows when.
	EndedAt *time.Time
	Tools   terragrunt.Versions
	// Units is empty if the run has no usable summary.
	Units []SavedUnit
	// Problem says why the files can't be relied on. It is empty if they can.
	Problem string

	outcome Outcome
	dir     string
}

// Outcome returns what may be said about the run.
func (r *SavedRun) Outcome() Outcome { return r.outcome }

// SavedUnit is one unit in a run's summary.
type SavedUnit struct {
	Name        string        `json:"name"`
	Status      result.Status `json:"status"`
	Provisional bool          `json:"provisional"`
	// Counts is nil if the unit wasn't planned.
	Counts *result.Counts `json:"counts"`
	// PlannedCounts is what an apply has instead: the counts of the plan before it.
	PlannedCounts *result.Counts `json:"planned_counts"`
}

// runName is stricter than what a file system allows, because IDs also come from URLs.
var runName = regexp.MustCompile(`^(\d{8}T\d{6}Z)-([a-z]+)(-[a-z0-9]+)*$`)

const runTime = "20060102T150405Z"

func validID(id string) bool { return len(id) <= 100 && runName.MatchString(id) }

// ListRuns returns the newest runs under root, newest first, and how many there are in all. A run that is deleted
// meanwhile is left out.
func ListRuns(root string, most int) (runs []*SavedRun, total int, err error) {
	entries, err := os.ReadDir(filepath.Join(root, "runs"))
	if errors.Is(err, fs.ErrNotExist) {
		// Nothing has run yet, unless the results directory itself is missing.
		_, err = os.Stat(root)
		return nil, 0, err
	}
	if err != nil {
		return nil, 0, err
	}
	var ids []string
	for _, entry := range entries {
		if entry.IsDir() && validID(entry.Name()) {
			ids = append(ids, entry.Name())
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		// Runs of the same second only differ in their suffix, and -10 comes after -9.
		if a[:len(runTime)] == b[:len(runTime)] && len(a) != len(b) {
			return len(b) - len(a)
		}
		if a > b {
			return -1
		}
		return 1
	})
	for _, id := range ids[:min(most, len(ids))] {
		run, err := ReadRun(root, id)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		runs = append(runs, run)
	}
	return runs, len(ids), nil
}

// ReadRun returns one run. The error is fs.ErrNotExist if there is none with that ID, whatever the ID contains. Files
// that can't be used aren't an error, see SavedRun.Problem.
func ReadRun(root, id string) (*SavedRun, error) {
	if !validID(id) {
		return nil, fs.ErrNotExist
	}
	run := &SavedRun{ID: id, dir: filepath.Join(root, "runs", id)}
	if info, err := os.Lstat(run.dir); err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, fs.ErrNotExist
	}
	// The record comes first, because it says that the run is over only once everything else has been saved.
	err := run.readRecord()
	if err == nil && run.outcome != IsRunning {
		err = run.readSummary()
	}
	if err != nil {
		run.Problem = err.Error()
	}
	if !run.Exists() {
		return nil, fs.ErrNotExist
	}
	return run, nil
}

// Exists reports whether the run hasn't been deleted since it was read. Without this, files that have just been deleted
// would look as if they had never been saved.
func (r *SavedRun) Exists() bool {
	_, err := os.Stat(r.dir)
	return err == nil
}

func (r *SavedRun) readRecord() error {
	r.outcome = Unknown
	parts := runName.FindStringSubmatch(r.ID)
	r.Kind = result.Kind(parts[2])
	r.StartedAt, _ = time.Parse(runTime, parts[1])

	var saved record
	if err := r.readJSON("run.json", &saved); err != nil {
		return err
	}
	if saved.RunID != r.ID {
		return errors.New("run.json belongs to another run")
	}
	if saved.Kind != result.KindPlan && saved.Kind != result.KindDrift && saved.Kind != kindApply {
		return errors.New("run.json has a kind of run that this version of gruntled doesn't know")
	}
	r.Kind, r.PR, r.Title, r.Commit, r.Head, r.Attempt = saved.Kind, saved.PR, saved.Title, saved.Commit, saved.Head, saved.Attempt
	r.EndedAt = saved.EndedAt
	if !saved.StartedAt.IsZero() {
		r.StartedAt = saved.StartedAt
	}
	switch saved.Status {
	case Running:
		r.outcome = IsRunning
	case Failed:
		r.outcome = DidFail
	case Interrupted:
		r.outcome = WasInterrupted
	case runBlocked:
		r.outcome = WasBlocked
	case Succeeded:
		// readSummary confirms it.
	default:
		return errors.New("run.json has a status that this version of gruntled doesn't know")
	}
	return nil
}

func (r *SavedRun) readSummary() error {
	var saved struct {
		Schema int                 `json:"schema"`
		RunID  string              `json:"run_id"`
		Kind   result.Kind         `json:"kind"`
		Result result.Completion   `json:"result"`
		Tools  terragrunt.Versions `json:"tools"`
		Units  []SavedUnit         `json:"units"`
	}
	succeeded := r.outcome == Unknown
	switch err := r.readJSON("summary.json", &saved); {
	case errors.Is(err, fs.ErrNotExist) && !succeeded:
		// It failed before its units were known.
		return nil
	case err != nil:
		return err
	case saved.Schema != 1:
		return errors.New("summary.json was written by another version of gruntled")
	case saved.RunID != r.ID || saved.Kind != r.Kind:
		return errors.New("summary.json belongs to another run")
	}
	complete, changed := len(saved.Units) > 0, false
	for _, unit := range saved.Units {
		if err := unit.check(r.Kind); err != nil {
			return err
		}
		complete = complete && (unit.Status.Planned() || unit.Status == unitApplied)
		changed = changed || unit.Status == result.Changes
	}
	r.Tools, r.Units = saved.Tools, saved.Units
	if r.outcome == WasInterrupted && r.Kind != kindApply {
		// Only an apply can have done something before it was interrupted, see section 6 of docs/design.md.
		r.Units = nil
	}
	if !succeeded {
		return nil
	}

	want, outcome := result.Complete, Planned
	switch {
	case !complete:
		want = result.Incomplete
	case r.Kind == kindApply:
		outcome = Applied
	case r.Kind == result.KindDrift && changed:
		want, outcome = result.Drifted, Drifted
	case r.Kind == result.KindDrift:
		want, outcome = result.Clean, Clean
	}
	if !complete || saved.Result != want || r.EndedAt == nil {
		return errors.New("run.json says that the run succeeded, but summary.json doesn't agree or the run has no end")
	}
	r.outcome = outcome
	return nil
}

// check returns an error if the unit contradicts itself or has a status that isn't known.
func (u SavedUnit) check(kind result.Kind) error {
	counts := u.Counts
	if kind == kindApply {
		counts = u.PlannedCounts
	}
	valid := u.Name != ""
	switch u.Status {
	case result.NoChanges:
		valid = valid && kind != kindApply && counts != nil && *counts == (result.Counts{})
	case result.Changes:
		valid = valid && kind != kindApply && counts != nil && *counts != (result.Counts{})
	case unitApplied:
		valid = valid && kind == kindApply
	case result.Failed, result.Blocked, result.Unknown:
	default:
		return errors.New("summary.json has a unit status that this version of gruntled doesn't know")
	}
	if c := counts; c != nil && min(c.Create, c.Update, c.Replace, c.Destroy, c.Import, c.Forget, c.Move, c.Output) < 0 {
		valid = false
	}
	if !valid {
		return errors.New("summary.json contradicts itself")
	}
	return nil
}

// PlanText returns the readable plan of a unit, up to most bytes, and whether that cut it off.
func (r *SavedRun) PlanText(unit string, most int) (text string, cut bool, err error) {
	return r.unitText("private/plans", unit, most)
}

// ErrorText returns why a unit didn't succeed, up to most bytes, and whether that cut it off.
func (r *SavedRun) ErrorText(unit string, most int) (text string, cut bool, err error) {
	return r.unitText("private/errors", unit, most)
}

func (r *SavedRun) unitText(dir, unit string, most int) (string, bool, error) {
	// Leaving the run's directory is impossible anyway, but this also keeps a unit from showing another one's files.
	if !filepath.IsLocal(unit) || unit != filepath.Clean(unit) {
		return "", false, fs.ErrNotExist
	}
	data, size, err := r.read(dir+"/"+unit+".txt", 0, most)
	return string(data), size > int64(len(data)), err
}

// LogEnd returns the last bytes of the run's log, up to most, and whether that left something out.
func (r *SavedRun) LogEnd(most int) (text string, cut bool, err error) {
	data, size, err := r.read(logName, int64(most), most)
	return string(data), size > int64(len(data)), err
}

func (r *SavedRun) readJSON(name string, value any) error {
	data, size, err := r.read(name, 0, maxJSON)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return missing(name)
	case err != nil:
		return fmt.Errorf("%s can't be read", name)
	case size > int64(len(data)), json.Unmarshal(data, value) != nil:
		return fmt.Errorf("%s is damaged", name)
	}
	return nil
}

// missing is the error for a file that isn't there. Its text is shown to readers.
type missing string

func (m missing) Error() string { return string(m) + " is missing" }

func (m missing) Is(target error) bool { return target == fs.ErrNotExist }

// read returns up to most bytes of one of the run's files, and the size of the file. With fromEnd, it starts that many
// bytes before the end. It never follows a link out of the run's directory, and never waits for a pipe.
func (r *SavedRun) read(name string, fromEnd int64, most int) (data []byte, size int64, err error) {
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(name)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s isn't a file", name)
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = file.Close() }()
	// The file may have been replaced since, so its size must come from the one that is open.
	if info, err = file.Stat(); err != nil {
		return nil, 0, err
	}
	if fromEnd > 0 && info.Size() > fromEnd {
		if _, err := file.Seek(-fromEnd, io.SeekEnd); err != nil {
			return nil, 0, err
		}
	}
	data, err = io.ReadAll(io.LimitReader(file, int64(most)))
	return data, info.Size(), err
}
