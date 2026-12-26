// Package store writes run directories, as laid out in sections 4 and 6 of docs/design.md.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Status is the status of a whole run.
type Status string

const (
	Running     Status = "running"
	Succeeded   Status = "succeeded"
	Failed      Status = "failed"
	Interrupted Status = "interrupted"
)

// Run is a run with its own directory.
type Run struct {
	ID string
	// Dir holds private files, so only its owner can read it.
	Dir    string
	record record
}

// record is the content of run.json.
type record struct {
	RunID     string     `json:"run_id"`
	Kind      string     `json:"kind"`
	Commit    string     `json:"commit,omitempty"`
	Attempt   int        `json:"attempt"`
	Status    Status     `json:"status"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
}

// Start creates a run's directory under root and records it as running. commit can be empty.
func Start(root, kind, commit string, now time.Time) (*Run, error) {
	runs := filepath.Join(root, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return nil, err
	}
	now = now.UTC().Truncate(time.Second)
	base := now.Format("20060102T150405Z") + "-" + kind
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
	return run, run.SaveJSON("run.json", run.record)
}

// Finish records how the run ended. Call it after saving everything else.
func (r *Run) Finish(status Status, now time.Time) error {
	now = now.UTC().Truncate(time.Second)
	r.record.Status, r.record.EndedAt = status, &now
	return r.SaveJSON("run.json", r.record)
}

// SaveJSON saves value as a JSON file. See Save.
func (r *Run) SaveJSON(name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return r.Save(name, append(data, '\n'))
}

// Save writes a file in the run's directory. It writes to a temporary name first, so nobody can read half a file. It
// fails if name leads out of the directory.
func (r *Run) Save(name string, data []byte) (err error) {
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
