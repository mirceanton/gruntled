// Package run carries out a run from start to finish: it runs Terragrunt, classifies the units and saves the results.
package run

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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

// Locked reports whether a unit wasn't applied because someone else holds the lock of its state. Its ErrorText says who.
func (o *Outcome) Locked() bool {
	return slices.ContainsFunc(o.Units, terragrunt.Unit.Locked)
}

// Execute plans every unit, applies them all if kind is an apply, and saves the run. A unit that isn't planned or applied
// makes the run's status failed, but isn't an error, and neither is drift. If ctx is cancelled, Execute stops Terragrunt,
// deletes the scratch files and records the run as interrupted.
//
// Once an apply has started, Execute always returns what is known about the units, even along with an error.
func Execute(ctx context.Context, config Config, kind result.Kind) (*Outcome, error) {
	// Terragrunt creates files in the repo, so this must come first.
	commit := git.Commit(ctx, config.Repo)
	saved, err := store.Start(config.Results, kind, commit, time.Now())
	if err != nil {
		return nil, err
	}

	units, tools, err := runUnits(ctx, config, kind, saved)
	classify := result.Classify
	if kind == result.KindApply {
		classify = result.ClassifyApply
	}
	outcome := &Outcome{
		Status:  store.Failed,
		Summary: result.Summarise(saved.ID, kind, commit, tools, classify(units)),
		Units:   units,
		Dir:     saved.Dir,
		LogFile: saved.LogFile(),
	}
	applied := kind == result.KindApply && len(units) > 0
	switch {
	case applied:
		// Something may have changed, so what is known must be saved whatever else happened.
		if err != nil {
			outcome.Summary.Result = result.Incomplete
		}
		if errors.Is(err, context.Canceled) {
			outcome.Status, err = store.Interrupted, errors.New("interrupted")
		}
		err = errors.Join(err, saved.SaveResults(units, outcome.Summary))
		if err == nil && outcome.Summary.Result == result.Complete {
			outcome.Status = store.Succeeded
		}
	case ctx.Err() != nil:
		outcome.Status, err = store.Interrupted, errors.New("interrupted")
	case err == nil:
		err = saved.SaveResults(units, outcome.Summary)
		if err == nil && outcome.Summary.Result != result.Incomplete {
			outcome.Status = store.Succeeded
		}
	}
	if err := errors.Join(err, saved.Finish(outcome.Status, time.Now())); err != nil {
		if applied {
			return outcome, err
		}
		return nil, err
	}
	return outcome, nil
}

// runUnits plans every unit, applies them all if kind is an apply, and saves the log. It deletes everything else Terragrunt
// wrote for the run, except the downloads of an apply that didn't fully succeed.
func runUnits(ctx context.Context, config Config, kind result.Kind, saved *store.Run) (units []terragrunt.Unit, tools terragrunt.Versions, err error) {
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
	missing, inside, err := git.MissingSubmodules(ctx, dir)
	if err != nil {
		return nil, tools, err
	}
	if inside {
		return nil, tools, fmt.Errorf("%s is in a submodule that isn't checked out: %s", config.WorkingDir, terragrunt.CheckOutSubmodules)
	}
	if tools, err = terragrunt.ToolVersions(ctx, dir, log); err != nil {
		return nil, tools, err
	}
	units, err = terragrunt.PlanAll(ctx, dir, scratch, missing, log)
	if kind != result.KindApply {
		return units, tools, err
	}
	if err != nil {
		return nil, tools, err
	}
	units, err = terragrunt.ApplyAll(ctx, dir, scratch, missing, units, log)
	return units, tools, err
}
