package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// Outcome is what a saved run may be called. The files of a run can be missing, damaged, from another version or still
// being written, so a run is only Planned, Applied, Clean or Drifted when all of them agree on it.
type Outcome string

const (
	IsRunning Outcome = "Running"
	// NotFinished means that the run says it is running, but another one has started since. Only one runs at a time, so it
	// was killed.
	NotFinished    Outcome = "Not finished"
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

// Successful reports whether the run is known to have covered every unit.
func (o Outcome) Successful() bool {
	return slices.Contains([]Outcome{Planned, Applied, Clean, Drifted}, o)
}

// RunBlocked is the status of an apply that didn't start, because an earlier one couldn't save a state.
const RunBlocked Status = "blocked"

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
	// RemovedUnits names the units that the pull request deletes. No plan shows them.
	RemovedUnits []string
	// NotPlanned says why a run that failed planned nothing. It is empty if that isn't known.
	NotPlanned result.NotPlanned
	// LogCut is how many bytes were left out when the log was saved.
	LogCut int64
	// AllApplied is true if an apply failed only after it had applied every unit, for example while it was cleaning up.
	AllApplied bool
	// Problem says why the files can't be relied on. It is empty if they can.
	Problem string

	// undecided is Problem if the run may be fine although it can't be used now, or by this version.
	undecided string
	// unsaved is true if a state may not have been saved, even if there is a Problem with the rest.
	unsaved bool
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

// UnmarshalJSON fails if it isn't known whether the unit is provisional.
func (u *SavedUnit) UnmarshalJSON(data []byte) error {
	type plain SavedUnit
	saved := struct {
		*plain
		Provisional *bool `json:"provisional"`
	}{plain: (*plain)(u)}
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	if saved.Provisional == nil {
		return errors.New("a unit doesn't say whether it is provisional")
	}
	u.Provisional = *saved.Provisional
	return nil
}

// runID is what the name of a run's directory says about it. Start builds these names.
type runID struct {
	name      string
	startedAt time.Time
	kind      result.Kind
	pr        int
}

// runName is stricter than what a file system allows, because IDs also come from URLs.
var runName = regexp.MustCompile(`^(\d{8}T\d{6}Z)-([a-z]+)(?:-pr([1-9]\d{0,8}))?(-[a-z0-9]+)*$`)

func parseID(name string) (id runID, valid bool) {
	parts := runName.FindStringSubmatch(name)
	if parts == nil || len(name) > 100 {
		return id, false
	}
	id = runID{name: name, kind: result.Kind(parts[2])}
	id.startedAt, _ = time.Parse("20060102T150405Z", parts[1])
	id.pr, _ = strconv.Atoi(parts[3])
	return id, true
}

// newerFirst compares two runs. Those of the same second only differ in their suffix, and -10 comes after -9.
func newerFirst(a, b runID) int {
	if order := b.startedAt.Compare(a.startedAt); order != 0 {
		return order
	}
	if len(a.name) != len(b.name) {
		return len(b.name) - len(a.name)
	}
	if a.name > b.name {
		return -1
	}
	return 1
}

// Runs is a results directory at one moment. A run is only read when it is asked for, and then stays as it was. One that
// has been deleted since is left out.
type Runs struct {
	root string
	now  func() time.Time
	// ids has the newest run first.
	ids  []runID
	read map[string]*SavedRun
	// unreadable is the ID of the first run that couldn't be read.
	unreadable string
}

// clockSkew is how much the clocks of the server and the reader may differ, and how far a clock may be set back during a run.
const clockSkew = 5 * time.Minute

// InFuture reports whether something can't have been saved yet, so that nothing that was saved with it can be believed.
func InFuture(t, now time.Time) bool { return t.Sub(now) > clockSkew }

// OpenRuns looks up which runs there are under root. now is only called while runs are read.
func OpenRuns(root string, now func() time.Time) (*Runs, error) {
	runs := &Runs{root: root, now: now, read: make(map[string]*SavedRun)}
	entries, err := os.ReadDir(filepath.Join(root, "runs"))
	if errors.Is(err, fs.ErrNotExist) {
		// Nothing has run yet, unless the results directory itself is missing.
		_, err = os.Stat(root)
		return runs, err
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if id, valid := parseID(entry.Name()); valid && entry.IsDir() {
			runs.ids = append(runs.ids, id)
		}
	}
	slices.SortFunc(runs.ids, newerFirst)
	return runs, nil
}

// Len returns how many runs there are.
func (r *Runs) Len() int { return len(r.ids) }

// Unreadable returns the ID of the first run that couldn't be read at all, or nothing. Deleted runs don't count, and
// neither do files that can't be used, see SavedRun.Problem.
func (r *Runs) Unreadable() string { return r.unreadable }

// Newest returns the newest runs, newest first.
func (r *Runs) Newest(most int) []*SavedRun {
	var newest []*SavedRun
	for run := range r.Of(0) {
		if len(newest) == most {
			break
		}
		newest = append(newest, run)
	}
	return newest
}

// Of goes through the runs of some kinds, or of every kind if there are none, newest first. If pr isn't 0, it only goes
// through the runs of that pull request.
func (r *Runs) Of(pr int, kinds ...result.Kind) iter.Seq[*SavedRun] {
	return func(yield func(*SavedRun) bool) {
		for _, id := range r.ids {
			if pr != 0 && id.pr != pr || len(kinds) > 0 && !slices.Contains(kinds, id.kind) {
				continue
			}
			run, err := r.get(id)
			if err != nil {
				if r.unreadable == "" && !errors.Is(err, fs.ErrNotExist) {
					r.unreadable = id.name
				}
				continue
			}
			if !yield(run) {
				return
			}
		}
	}
}

// Get returns one run. The error is fs.ErrNotExist if there is none with that ID, whatever the ID contains.
func (r *Runs) Get(id string) (*SavedRun, error) {
	parsed, valid := parseID(id)
	if !valid {
		return nil, fs.ErrNotExist
	}
	return r.get(parsed)
}

func (r *Runs) get(id runID) (*SavedRun, error) {
	if run := r.read[id.name]; run != nil {
		return run, nil
	}
	run, err := readRun(r.dir(id), id, r.now)
	if err != nil {
		return nil, err
	}
	if run.outcome == IsRunning && len(r.ids) > 0 && newerFirst(r.ids[0], id) < 0 && r.ids[0].name != id.name {
		run.outcome = NotFinished
	}
	r.read[id.name] = run
	return run, nil
}

func (r *Runs) dir(id runID) string { return filepath.Join(r.root, "runs", id.name) }

func readRun(dir string, id runID, now func() time.Time) (*SavedRun, error) {
	run := &SavedRun{ID: id.name, Kind: id.kind, PR: id.pr, StartedAt: id.startedAt, outcome: Unknown, dir: dir}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fs.ErrNotExist
	}
	// While it is open, no other directory can be taken for it, see below. Without access, reading run.json says what is wrong.
	switch open, err := os.Open(dir); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, err
	case err == nil:
		defer func() { _ = open.Close() }()
	}
	// The record comes first, because it says that the run is over only once everything else has been saved.
	status, err := run.readRecord(now())
	if err == nil && status != Running {
		err = run.readSummary(status == Succeeded)
	}
	if err != nil {
		run.Problem = err.Error()
		if _, maybe := errors.AsType[undecided](err); maybe {
			run.undecided = run.Problem
		}
	}
	// A run can be deleted while it is read, and another one that starts in the same second gets its ID. Together, they would look
	// like one damaged run.
	if now, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) || err == nil && !os.SameFile(info, now) {
		return nil, fs.ErrNotExist
	}
	return run, nil
}

// Exists reports whether the run hasn't been deleted since it was read. Without this, files that have just been deleted
// would look as if they had never been saved.
func (r *SavedRun) Exists() bool {
	_, err := os.Lstat(r.dir)
	return !errors.Is(err, fs.ErrNotExist)
}

// readRecord reads run.json. The outcome of a run that succeeded stays unknown until readSummary has confirmed it.
func (r *SavedRun) readRecord(now time.Time) (Status, error) {
	var saved record
	if err := readJSON(r.dir, "run.json", &saved); err != nil {
		return "", err
	}
	r.unsaved = saved.StateUnsaved
	if saved.Kind != result.KindPlan && saved.Kind != result.KindDrift && saved.Kind != result.KindApply {
		return "", undecided("run.json has a kind of run that this version of gruntled doesn't know")
	}
	if saved.RunID != r.ID || saved.Kind != r.Kind || saved.PR != r.PR {
		return "", errors.New("run.json belongs to another run")
	}
	r.Title, r.Commit, r.Head, r.Attempt, r.EndedAt = saved.Title, saved.Commit, saved.Head, saved.Attempt, saved.EndedAt
	r.LogCut = max(0, saved.LogCut)
	if r.PR != 0 && (r.Commit == "" || !strings.HasPrefix(r.Head, r.Commit)) {
		// It could be the plan of any commit.
		r.Head, r.Commit = "", ""
		return "", errors.New("run.json doesn't say which commit of the pull request was planned")
	}
	if !saved.StartedAt.Equal(r.StartedAt) || InFuture(r.StartedAt, now) ||
		r.EndedAt != nil && (InFuture(*r.EndedAt, now) || InFuture(r.StartedAt, *r.EndedAt)) {
		r.EndedAt = nil
		return "", errors.New("run.json has times that can't be right")
	}
	switch saved.Status {
	case Running:
		r.outcome = IsRunning
	case Failed:
		r.outcome = DidFail
	case Interrupted:
		r.outcome = WasInterrupted
	case RunBlocked:
		r.outcome = WasBlocked
	case Succeeded:
	default:
		return "", undecided("run.json has a status that this version of gruntled doesn't know")
	}
	if len(saved.RemovedUnits) > 0 && r.Kind != result.KindPlan {
		return "", errors.New("run.json contradicts itself")
	}
	r.RemovedUnits = saved.RemovedUnits
	switch {
	case saved.NotPlanned == "":
	case slices.Contains(result.ApplyEnds, saved.NotPlanned):
		tooLong := saved.Status == Failed && saved.NotPlanned == result.KilledUnsafely
		if saved.Status != Interrupted && !tooLong || r.Kind != result.KindApply {
			return "", errors.New("run.json contradicts itself")
		}
		r.NotPlanned = saved.NotPlanned
	case !slices.Contains([]result.NotPlanned{result.MergeConflict, result.CommittedState, result.UnsavedState, result.GaveUp}, saved.NotPlanned):
		return "", undecided("run.json has a reason for not planning that this version of gruntled doesn't know")
	case saved.Status != Failed || r.Kind != result.KindPlan || r.PR == 0:
		return "", errors.New("run.json contradicts itself")
	default:
		r.NotPlanned = saved.NotPlanned
	}
	return saved.Status, nil
}

// readSummary reads summary.json, and confirms that the run succeeded if run.json says so.
func (r *SavedRun) readSummary(succeeded bool) error {
	var saved struct {
		Schema int                 `json:"schema"`
		RunID  string              `json:"run_id"`
		Kind   result.Kind         `json:"kind"`
		PR     int                 `json:"pr"`
		Commit string              `json:"commit"`
		Result result.Completion   `json:"result"`
		Risk   result.Risk         `json:"risk"`
		Tools  terragrunt.Versions `json:"tools"`
		Units  []SavedUnit         `json:"units"`
		// These are in run.json too.
		RemovedUnits []string          `json:"removed_units"`
		NotPlanned   result.NotPlanned `json:"not_planned"`
	}
	switch err := readJSON(r.dir, "summary.json", &saved); {
	case errors.Is(err, fs.ErrNotExist) && !succeeded:
		// It failed before its units were known.
		return nil
	case err != nil:
		return err
	case saved.Schema != 1:
		return undecided("summary.json was written by another version of gruntled")
	case saved.RunID != r.ID || saved.Kind != r.Kind || saved.PR != r.PR || saved.Commit != r.Commit:
		return errors.New("summary.json belongs to another run")
	case !slices.Equal(saved.RemovedUnits, r.RemovedUnits) || saved.NotPlanned != r.NotPlanned && r.NotPlanned != result.KilledUnsafely:
		return errors.New("summary.json and run.json don't agree")
	}
	var units []result.Unit
	names := make(map[string]bool)
	for _, unit := range saved.Units {
		if err := unit.check(r.Kind); err != nil {
			return err
		}
		if names[unit.Name] {
			return errContradiction
		}
		names[unit.Name] = true
		units = append(units, unit.result())
	}
	r.Tools, r.Units = saved.Tools, saved.Units
	if r.outcome == WasInterrupted && r.Kind != result.KindApply {
		// Only an apply can have done something before it was interrupted, see section 6 of docs/design.md.
		r.Units = nil
	}
	want := result.Summarise(r.ID, r.Kind, r.PR, r.Commit, r.Tools, units)
	if !succeeded {
		// Even if every unit that is listed was applied, there may be others that the apply couldn't list. Then it isn't complete.
		r.AllApplied = r.outcome == DidFail && r.Kind == result.KindApply && saved.Result == result.Complete && want.Result == result.Complete
		return nil
	}

	outcome := map[result.Completion]Outcome{result.Complete: Planned, result.Clean: Clean, result.Drifted: Drifted}[want.Result]
	risk := saved.Risk == want.Risk
	if r.Kind == result.KindApply {
		outcome = Applied
		// It also depends on what the plan before the apply said, which isn't saved.
		risk = slices.Contains([]result.Risk{result.None, result.Low, result.Medium, result.High}, saved.Risk)
	}
	if want.Result == result.Incomplete || saved.Result != want.Result || !risk || r.EndedAt == nil {
		return errors.New("run.json says that the run succeeded, but summary.json doesn't agree or the run has no end")
	}
	r.outcome = outcome
	return nil
}

var errContradiction = errors.New("summary.json contradicts itself")

// check returns an error if the unit contradicts itself or has a status that isn't known.
func (u SavedUnit) check(kind result.Kind) error {
	apply := kind == result.KindApply
	valid := u.Name != ""
	switch u.Status {
	case result.NoChanges, result.Changes:
		valid = valid && !apply && u.Counts != nil && (*u.Counts == (result.Counts{})) == (u.Status == result.NoChanges)
	case result.Applied:
		valid = valid && apply
	case result.Failed, result.Blocked, result.Unknown:
		valid = valid && u.Counts == nil
	default:
		return undecided("summary.json has a unit status that this version of gruntled doesn't know")
	}
	// An apply only knows what was planned, and nothing else saves that.
	if !valid || apply && u.Counts != nil || !apply && u.PlannedCounts != nil {
		return errContradiction
	}
	return nil
}

func (u SavedUnit) result() result.Unit {
	unit := result.Unit{Name: u.Name, Status: u.Status, Provisional: u.Provisional}
	if u.Counts != nil {
		unit.Counts = *u.Counts
	}
	return unit
}

// Risk works out the risk level of a plan or drift check again, so that it can't disagree with the units.
func (r *SavedRun) Risk() result.Risk {
	var units []result.Unit
	for _, unit := range r.Units {
		units = append(units, unit.result())
	}
	return result.RunRisk(units)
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
	data, size, err := read(r.dir, dir+"/"+unit+".txt", 0, most)
	return string(data), size > int64(len(data)), err
}

// LogEnd returns the last bytes of the run's log, up to most, and whether that left something out.
func (r *SavedRun) LogEnd(most int) (text string, cut bool, err error) {
	data, size, err := read(r.dir, logName, int64(most), most)
	return string(data), size > int64(len(data)), err
}
