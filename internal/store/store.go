// Package store writes and reads the results directory: the runs, and what the server saves for the private UI. It owns
// their layout, which is in sections 4 and 6 of docs/design.md, and decides whether a saved run can be believed.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// Status is the status of a whole run.
type Status string

const (
	Running     Status = "running"
	Succeeded   Status = "succeeded"
	Failed      Status = "failed"
	Interrupted Status = "interrupted"
)

const logName = "private/log.txt"

// Run is a run with its own directory.
type Run struct {
	ID string
	// Dir holds private files, so only its owner can read it.
	Dir    string
	record record
	// unsaved holds the files that couldn't be written, see SaveRest.
	unsaved map[string][]byte
}

// record is the content of run.json.
type record struct {
	RunID     string      `json:"run_id"`
	Kind      result.Kind `json:"kind"`
	Commit    string      `json:"commit,omitempty"`
	PR        int         `json:"pr,omitempty"`
	Title     string      `json:"title,omitempty"`
	Head      string      `json:"head,omitempty"`
	Attempt   int         `json:"attempt"`
	Status    Status      `json:"status"`
	StartedAt time.Time   `json:"started_at"`
	EndedAt   *time.Time  `json:"ended_at,omitempty"`
	// LockIdentity is the name in the locks that an apply takes. Other runs take none.
	LockIdentity string     `json:"lock_identity,omitempty"`
	PostedAt     *time.Time `json:"posted_at,omitempty"`
	// AppliedRun is the last successful apply before a plan, see SetApplied.
	AppliedRun string `json:"applied_run,omitempty"`
	// StateUnsaved is true if a state may not have been saved, see MarkUnsaved.
	StateUnsaved bool `json:"state_unsaved,omitempty"`
	// These are in summary.json too, but a run that fails early has none.
	RemovedUnits []string          `json:"removed_units,omitempty"`
	NotPlanned   result.NotPlanned `json:"not_planned,omitempty"`
	// LogCut is how many bytes the saved log lacks.
	LogCut int64 `json:"log_cut,omitempty"`
}

// PullRequest is one commit of a pull request.
type PullRequest struct {
	Number int
	// Head is the full hash of the commit.
	Head string
}

// Start creates a run's directory under root and records it as running. commit can be empty, and pr
// is nil unless the run belongs to a server. Its number is 0 if it isn't for a pull request.
func Start(root string, kind result.Kind, commit string, pr *PullRequest, now time.Time) (*Run, error) {
	runs := filepath.Join(root, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return nil, err
	}
	now = now.UTC().Truncate(time.Second)
	base := now.Format("20060102T150405Z") + "-" + string(kind)
	if pr == nil {
		pr = &PullRequest{}
	} else if pr.Number > 0 {
		base += fmt.Sprintf("-pr%d", pr.Number)
	}
	if dir, err := os.OpenRoot(root); err == nil {
		// They are no reason not to start. Prune says when they can't be deleted.
		_ = deleteLeftovers(dir)
		_ = dir.Close()
	}
	temporary, err := os.MkdirTemp(runs, temporaryPrefix)
	if err != nil {
		return nil, err
	}
	run := &Run{record: record{
		Kind: kind, Commit: commit, PR: pr.Number, Head: pr.Head, Attempt: 1, Status: Running, StartedAt: now,
	}}
	id := base
	for n := 2; ; n++ {
		run.ID, run.Dir, run.record.RunID = id, filepath.Join(runs, id), id
		if err = saveJSON(temporary, "run.json", run.record); err == nil {
			// It fails if the ID is taken, because no run's directory is empty.
			err = os.Rename(temporary, run.Dir)
		}
		if err == nil {
			return run, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, errors.Join(err, os.RemoveAll(temporary))
		}
		id = fmt.Sprintf("%s-%d", base, n)
	}
}

// temporaryPrefix starts the names of runs that are being created or deleted. No reader takes them for a run, so a run
// appears with its record and disappears as a whole, even if gruntled is killed in between.
const temporaryPrefix = ".tmp-"

// SetLockIdentity records the name in the locks that the run is about to take.
func (r *Run) SetLockIdentity(name string) error {
	r.record.LockIdentity = name
	return r.saveJSON("run.json", r.record)
}

// Finish records how the run ended. Call it after saving everything else.
func (r *Run) Finish(status Status, now time.Time) error {
	now = now.UTC().Truncate(time.Second)
	r.record.Status, r.record.EndedAt = status, &now
	return r.saveJSON("run.json", r.record)
}

// Unended returns the runs of servers that never recorded an end, newest first. Before a server starts any itself, these are the ones of
// a server that is gone. It leaves out those of the CLI, which may still be running. After an error, the others are still returned.
func Unended(root string) ([]*Run, error) {
	runs, err := OpenRuns(root, time.Now)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var unended []*Run
	var problems error
	for _, id := range runs.ids {
		run := &Run{ID: id.name, Dir: runs.dir(id)}
		switch err := readJSON(run.Dir, "run.json", &run.record); {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			problems = errors.Join(problems, fmt.Errorf("run.json of %s: %w", run.ID, err))
		case run.record.Status == Running && run.record.Head != "":
			unended = append(unended, run)
		}
	}
	return unended, problems
}

// End records what is known about a run that never recorded an end itself. why is only for an apply. It doesn't matter if the units
// were saved, because they say more, except that a state may be lost. Nobody knows when the run ended, unless it is known to have applied everything.
func (r *Run) End(why result.NotPlanned) error {
	r.record.Status = Interrupted
	if r.record.Kind == result.KindApply {
		summary, err := os.Stat(filepath.Join(r.Dir, "summary.json"))
		switch {
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return err
		case err != nil:
			r.record.NotPlanned = why
		case why == result.KilledLate:
			// That was the last thing before the end.
			return r.Finish(Succeeded, summary.ModTime())
		}
		if why == result.KilledUnsafely {
			// The units can all look fine, for example if the run was killed after its end but before the server knew.
			r.record.NotPlanned = why
			r.MarkUnsaved()
		}
	}
	return r.saveJSON("run.json", r.record)
}

// Kind returns the kind of the run.
func (r *Run) Kind() result.Kind { return r.record.Kind }

// StartedAt returns when the run started.
func (r *Run) StartedAt() time.Time { return r.record.StartedAt }

// EndedAt returns when the run ended, or started if nobody knows when it ended.
func (r *Run) EndedAt() time.Time {
	if r.record.EndedAt != nil {
		return *r.record.EndedAt
	}
	return r.record.StartedAt
}

// LockIdentity returns the name in the locks that the run took, or nothing if it didn't get to that. It is private.
func (r *Run) LockIdentity() string { return r.record.LockIdentity }

// FindPlan returns the newest finished plan of a pull request's commit, or nil if there is none. A plan that was
// interrupted didn't finish.
func FindPlan(root string, pr PullRequest) (*Run, error) {
	runs, err := OpenRuns(root, time.Now)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return runs.findPlan(pr)
}

// findPlan is FindPlan for runs that are already listed.
func (r *Runs) findPlan(pr PullRequest) (*Run, error) {
	for _, id := range r.ids {
		if id.pr != pr.Number || id.kind != result.KindPlan {
			continue
		}
		dir := r.dir(id)
		data, err := os.ReadFile(filepath.Join(dir, "run.json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		run := &Run{ID: filepath.Base(dir), Dir: dir}
		if err := json.Unmarshal(data, &run.record); err != nil {
			return nil, fmt.Errorf("run.json of %s: %w", run.ID, err)
		}
		finished := run.record.Status == Succeeded || run.record.Status == Failed
		if finished && run.record.PR == pr.Number && run.record.Head == pr.Head {
			return run, nil
		}
	}
	return nil, nil
}

// recentApplies is how many of the newest applies LastApplies looks at. All of them together would take long to read.
const recentApplies = 20

// LastApplies returns the newest finished apply of each commit, newest first. It leaves out those that the CLI made, because they
// belong to no check. It also leaves out those that aren't among the newest applies, so after a very long outage a check can be
// missing. After an error, the others are still returned.
func LastApplies(root string) ([]*Run, error) {
	runs, err := OpenRuns(root, time.Now)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var applies []*Run
	var problems error
	seen, known := 0, make(map[string]bool)
	for _, id := range runs.ids {
		if id.kind != result.KindApply {
			continue
		}
		if seen++; seen > recentApplies {
			break
		}
		run := &Run{ID: id.name, Dir: runs.dir(id)}
		switch err := readJSON(run.Dir, "run.json", &run.record); {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			problems = errors.Join(problems, fmt.Errorf("run.json of %s: %w", run.ID, err))
			continue
		}
		if run.record.Status != Running && run.record.Head != "" && !known[run.record.Head] {
			known[run.record.Head] = true
			applies = append(applies, run)
		}
	}
	return applies, problems
}

// DriftSummary returns the public result of a drift check that is over.
func DriftSummary(root, id string) (result.PublicSummary, error) {
	runs, err := OpenRuns(root, time.Now)
	if err != nil {
		return result.PublicSummary{}, err
	}
	for _, known := range runs.ids {
		if known.name != id || known.kind != result.KindDrift {
			continue
		}
		run := &Run{ID: id, Dir: runs.dir(known)}
		if err := run.Refresh(); err != nil {
			return result.PublicSummary{}, err
		}
		return run.Summary()
	}
	return result.PublicSummary{}, fs.ErrNotExist
}

// Discard deletes a run that hasn't finished, as if it had never started.
func (r *Run) Discard() error {
	temporary, err := os.MkdirTemp(filepath.Dir(r.Dir), temporaryPrefix)
	if err != nil {
		return err
	}
	return errors.Join(os.Rename(r.Dir, filepath.Join(temporary, r.ID)), os.RemoveAll(temporary))
}

// SetTitle records the title of the run's pull request, for readers of the run. If it can't be saved now, Finish tries
// again, because a missing title is no reason to give up a run.
func (r *Run) SetTitle(title string) {
	r.record.Title = title
	_ = r.saveJSON("run.json", r.record)
}

// SetApplied records the full hash of a commit that isn't a pull request's, and the ID of the last successful apply. Both can be
// empty. Like for a title, Finish tries again.
func (r *Run) SetApplied(commit, lastApply string) {
	if r.record.PR == 0 {
		r.record.Head = commit
	}
	r.record.AppliedRun = lastApply
	_ = r.saveJSON("run.json", r.record)
}

// AppliedRun returns the ID of the last successful apply when the run started, or nothing if there was none.
func (r *Run) AppliedRun() string { return r.record.AppliedRun }

// Head returns the full hash of the run's commit, or nothing if that wasn't recorded.
func (r *Run) Head() string { return r.record.Head }

// NotPlanned says why nothing was planned, if that is known.
func (r *Run) NotPlanned() result.NotPlanned { return r.record.NotPlanned }

// SetAttempt records that the run is a later attempt of an apply. Like for a title, Finish tries again.
func (r *Run) SetAttempt(n int) {
	r.record.Attempt = n
	_ = r.saveJSON("run.json", r.record)
}

// MarkUnsaved records that the run's files may be needed to recover a state, so Prune never deletes the run. Call it before
// Finish, which saves it.
func (r *Run) MarkUnsaved() { r.record.StateUnsaved = true }

// Commit returns the short hash of the run's commit, or nothing if no commit matches.
func (r *Run) Commit() string { return r.record.Commit }

// PR returns the number of the run's pull request, or 0.
func (r *Run) PR() int { return r.record.PR }

// SetRemovedUnits says which units the pull request deletes. Finish saves it.
func (r *Run) SetRemovedUnits(names []string) { r.record.RemovedUnits = names }

// SetNotPlanned says why nothing was planned. Finish saves it.
func (r *Run) SetNotPlanned(why result.NotPlanned) { r.record.NotPlanned = why }

// Refresh reads the record of a finished run again. The error is fs.ErrNotExist if the run was deleted.
func (r *Run) Refresh() error { return readJSON(r.Dir, "run.json", &r.record) }

// Posted reports whether the run's check is on GitHub.
func (r *Run) Posted() bool { return r.record.PostedAt != nil }

// MarkPosted records that the run's check is on GitHub.
func (r *Run) MarkPosted(now time.Time) error {
	now = now.UTC().Truncate(time.Second)
	r.record.PostedAt = &now
	return r.saveJSON("run.json", r.record)
}

// Summary returns the public summary of a finished run. A run that failed before its units were known has saved
// none, so its summary has no units.
func (r *Run) Summary() (result.PublicSummary, error) {
	data, err := os.ReadFile(filepath.Join(r.Dir, "summary.json"))
	if errors.Is(err, fs.ErrNotExist) {
		summary := result.Summarise(r.ID, r.record.Kind, r.record.PR, r.record.Commit, terragrunt.Versions{}, nil)
		summary.RemovedUnits, summary.NotPlanned = r.record.RemovedUnits, r.record.NotPlanned
		if r.record.Status == RunBlocked {
			summary.NotPlanned = result.AppliesBlocked
		}
		return summary, nil
	}
	if err != nil {
		return result.PublicSummary{}, err
	}
	var summary result.PublicSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		return summary, fmt.Errorf("summary.json of %s: %w", r.ID, err)
	}
	if r.record.NotPlanned == result.KilledUnsafely {
		// The server only found this out after a crash.
		summary.NotPlanned = result.KilledUnsafely
	}
	return summary, nil
}

// SaveLog saves what the tools printed in the private bundle. cut is how many bytes were left out of it, and Finish saves that.
func (r *Run) SaveLog(text []byte, cut int64) error {
	r.record.LogCut = cut
	return r.save(logName, text)
}

// LogFile returns the path of the log that SaveLog saves.
func (r *Run) LogFile() string {
	return filepath.Join(r.Dir, logName)
}

// SaveResults saves the units' plans and errors in the private bundle, then the public summary.
func (r *Run) SaveResults(units []terragrunt.Unit, summary result.PublicSummary) error {
	var err error
	for _, unit := range units {
		if unit.PlanText != "" {
			err = errors.Join(err, r.save("private/plans/"+unit.Name+".txt", []byte(unit.PlanText)))
		}
		if unit.ErrorText != "" {
			err = errors.Join(err, r.save("private/errors/"+unit.Name+".txt", []byte(unit.ErrorText)))
		}
	}
	return errors.Join(err, r.saveJSON("summary.json", summary))
}

// Unsaved reports whether anything of the run couldn't be saved.
func (r *Run) Unsaved() bool { return len(r.unsaved) > 0 }

// SaveRest tries again to save what couldn't be saved. The record comes last, and as if the run had never been posted, because
// what was posted may lack something. A run that was deleted meanwhile is no error.
func (r *Run) SaveRest() error {
	if _, err := os.Lstat(r.Dir); errors.Is(err, fs.ErrNotExist) {
		r.unsaved = nil
	}
	if !r.Unsaved() {
		return nil
	}
	for name, data := range maps.Clone(r.unsaved) {
		if name != "run.json" {
			if err := r.save(name, data); err != nil {
				return err
			}
		}
	}
	return r.saveJSON("run.json", r.record)
}

func (r *Run) saveJSON(name string, value any) error {
	data, err := encode(value)
	if err != nil {
		return err
	}
	return r.save(name, data)
}

func (r *Run) save(name string, data []byte) error {
	err := save(r.Dir, name, data)
	if err == nil {
		delete(r.unsaved, name)
		return nil
	}
	if r.unsaved == nil {
		r.unsaved = make(map[string][]byte)
	}
	r.unsaved[name] = data
	return err
}
