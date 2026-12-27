// Package store writes and reads the results directory: the runs, and what the server saves for the private UI. It owns
// their layout, which is in sections 4 and 6 of docs/design.md, and decides whether a saved run can be believed.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
// is nil unless the run is for a pull request.
func Start(root string, kind result.Kind, commit string, pr *PullRequest, now time.Time) (*Run, error) {
	runs := filepath.Join(root, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return nil, err
	}
	now = now.UTC().Truncate(time.Second)
	base := now.Format("20060102T150405Z") + "-" + string(kind)
	if pr == nil {
		pr = &PullRequest{}
	} else {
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
		return summary, nil
	}
	if err != nil {
		return result.PublicSummary{}, err
	}
	var summary result.PublicSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		return summary, fmt.Errorf("summary.json of %s: %w", r.ID, err)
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
	for _, unit := range units {
		if unit.PlanText != "" {
			if err := r.save("private/plans/"+unit.Name+".txt", []byte(unit.PlanText)); err != nil {
				return err
			}
		}
		if unit.ErrorText != "" {
			if err := r.save("private/errors/"+unit.Name+".txt", []byte(unit.ErrorText)); err != nil {
				return err
			}
		}
	}
	return r.saveJSON("summary.json", summary)
}

func (r *Run) saveJSON(name string, value any) error { return saveJSON(r.Dir, name, value) }

func (r *Run) save(name string, data []byte) error { return save(r.Dir, name, data) }
