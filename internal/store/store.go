// Package store writes run directories. It owns their layout, which is in sections 4 and 6 of docs/design.md.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
	Head      string      `json:"head,omitempty"`
	Attempt   int         `json:"attempt"`
	Status    Status      `json:"status"`
	StartedAt time.Time   `json:"started_at"`
	EndedAt   *time.Time  `json:"ended_at,omitempty"`
	PostedAt  *time.Time  `json:"posted_at,omitempty"`
	// These are in summary.json too, but a run that fails early has none.
	RemovedUnits []string          `json:"removed_units,omitempty"`
	NotPlanned   result.NotPlanned `json:"not_planned,omitempty"`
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
	id := base
	for n := 2; ; n++ {
		err := os.Mkdir(filepath.Join(runs, id), 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		id = fmt.Sprintf("%s-%d", base, n)
	}
	run := &Run{
		ID:  id,
		Dir: filepath.Join(runs, id),
		record: record{
			RunID: id, Kind: kind, Commit: commit, PR: pr.Number, Head: pr.Head, Attempt: 1, Status: Running, StartedAt: now,
		},
	}
	return run, run.saveJSON("run.json", run.record)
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
	// The names start with the time, so the last match is the newest.
	dirs, err := filepath.Glob(filepath.Join(root, "runs", fmt.Sprintf("*-plan-pr%d*", pr.Number)))
	if err != nil {
		return nil, err
	}
	for _, dir := range slices.Backward(dirs) {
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
func (r *Run) Discard() error { return os.RemoveAll(r.Dir) }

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

// SaveLog saves what the tools printed in the private bundle.
func (r *Run) SaveLog(text []byte) error {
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

// saveJSON saves value as a JSON file. See save.
func (r *Run) saveJSON(name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return r.save(name, append(data, '\n'))
}

// save writes a file in the run's directory. It writes to a temporary name first, so nobody can read half a file. It
// fails if name leads out of the directory.
func (r *Run) save(name string, data []byte) (err error) {
	root, err := os.OpenRoot(r.Dir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if err := root.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		return err
	}
	temporary := name + ".tmp"
	file, err := root.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err == nil {
		err = root.Rename(temporary, name)
	}
	if err != nil {
		return errors.Join(err, root.Remove(temporary))
	}
	return nil
}
