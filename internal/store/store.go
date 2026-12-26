// Package store writes run directories. It owns their layout, which is in sections 4 and 6 of docs/design.md.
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
	Attempt   int         `json:"attempt"`
	Status    Status      `json:"status"`
	StartedAt time.Time   `json:"started_at"`
	EndedAt   *time.Time  `json:"ended_at,omitempty"`
	// LockIdentity is the name in the locks that an apply takes. Other runs take none.
	LockIdentity string `json:"lock_identity,omitempty"`
}

// Start creates a run's directory under root and records it as running. commit can be empty.
func Start(root string, kind result.Kind, commit string, now time.Time) (*Run, error) {
	runs := filepath.Join(root, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return nil, err
	}
	now = now.UTC().Truncate(time.Second)
	base := now.Format("20060102T150405Z") + "-" + string(kind)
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
		ID:     id,
		Dir:    filepath.Join(runs, id),
		record: record{RunID: id, Kind: kind, Commit: commit, Attempt: 1, Status: Running, StartedAt: now},
	}
	if kind == result.KindApply {
		run.record.LockIdentity = terragrunt.LockIdentity()
	}
	return run, run.saveJSON("run.json", run.record)
}

// Finish records how the run ended. Call it after saving everything else.
func (r *Run) Finish(status Status, now time.Time) error {
	now = now.UTC().Truncate(time.Second)
	r.record.Status, r.record.EndedAt = status, &now
	return r.saveJSON("run.json", r.record)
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
