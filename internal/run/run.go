// Package run carries out a run from start to finish: it runs Terragrunt, classifies the units and saves the results.
package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// Config says where a run reads and writes.
type Config struct {
	// Repo is the checkout to run in, and WorkingDir is where Terragrunt runs, relative to Repo.
	Repo, WorkingDir string
	// Results keeps every run, and Scratch holds files that are deleted when the run ends. Both are absolute.
	Results, Scratch string
}

// Outcome is what came out of a run that could classify its units.
type Outcome struct {
	Status store.Status
	// Summary is safe to publish.
	Summary result.PublicSummary
	// Units holds the readable plans and errors. It is private.
	Units []terragrunt.Unit
	// Dir is where the run was saved, and LogFile is its private log.
	Dir, LogFile string
}

// Unexplained reports whether a unit is unknown without an error text of its own. That happens when Terragrunt couldn't
// read the units' configuration, and then only the log says why.
func (o *Outcome) Unexplained() bool {
	for i, unit := range o.Summary.Units {
		if unit.Status == result.Unknown && o.Units[i].ErrorText == "" {
			return true
		}
	}
	return false
}

// Plan plans every unit and saves the run. A unit that isn't planned makes the run's status failed, but isn't an error.
// If ctx is cancelled, Plan stops Terragrunt, deletes the scratch files and records the run as interrupted.
func Plan(ctx context.Context, config Config) (*Outcome, error) {
	return plan(ctx, config, result.KindPlan)
}

// Drift is like Plan, but its summary says whether the infrastructure still matches the code. Finding drift doesn't make
// the run's status failed.
func Drift(ctx context.Context, config Config) (*Outcome, error) {
	return plan(ctx, config, result.KindDrift)
}

func plan(ctx context.Context, config Config, kind result.Kind) (*Outcome, error) {
	// Terragrunt creates files in the repo, so this must come first.
	commit := git.Commit(ctx, config.Repo)
	saved, err := store.Start(config.Results, kind, commit, time.Now())
	if err != nil {
		return nil, err
	}

	units, tools, err := planAll(ctx, config, saved)
	outcome := &Outcome{
		Status:  store.Failed,
		Summary: result.Summarise(saved.ID, kind, commit, tools, result.Classify(units)),
		Units:   units,
		Dir:     saved.Dir,
		LogFile: saved.LogFile(),
	}
	switch {
	case ctx.Err() != nil:
		outcome.Status, err = store.Interrupted, errors.New("interrupted")
	case err == nil:
		err = saved.SaveResults(units, outcome.Summary)
		if err == nil && outcome.Summary.Result != result.Incomplete {
			outcome.Status = store.Succeeded
		}
	}
	if err := errors.Join(err, saved.Finish(outcome.Status, time.Now())); err != nil {
		return nil, err
	}
	return outcome, nil
}

// planAll plans every unit and saves the log. It deletes everything else Terragrunt wrote for the run.
func planAll(ctx context.Context, config Config, saved *store.Run) (units []terragrunt.Unit, tools terragrunt.Versions, err error) {
	if err := os.MkdirAll(config.Scratch, 0o700); err != nil {
		return nil, tools, err
	}
	// Plan JSON holds sensitive values in plain text, so it must not outlive this function.
	scratch := filepath.Join(config.Scratch, saved.ID)
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return nil, tools, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()

	log, err := os.Create(filepath.Join(scratch, "log.txt"))
	if err != nil {
		return nil, tools, err
	}
	defer func() {
		text, readErr := os.ReadFile(log.Name())
		if readErr == nil {
			readErr = saved.SaveLog(text)
		}
		if err != nil && readErr == nil {
			err = fmt.Errorf("%w (details are in the private log of run %s)", err, saved.ID)
		}
		err = errors.Join(err, readErr, log.Close())
	}()
	dir := filepath.Join(config.Repo, config.WorkingDir)
	if tools, err = terragrunt.ToolVersions(ctx, dir, log); err != nil {
		return nil, tools, err
	}
	units, err = terragrunt.PlanAll(ctx, dir, scratch, log)
	return units, tools, err
}
