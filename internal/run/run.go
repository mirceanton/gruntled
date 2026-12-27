// Package run carries out a run from start to finish: it runs Terragrunt, classifies the units and saves the results.
package run

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	// PullRequest is what the checkout holds, merged into the branch it targets. It is nil outside the server.
	PullRequest *store.PullRequest
	// RemovedUnits names the units that the pull request deletes. They are published.
	RemovedUnits []string
	// Title is that of the pull request. It is only for readers of the run.
	Title string
	// Env is the whole environment of Terragrunt and OpenTofu. If it is nil, they get the one of this process.
	Env []string
	// Excuse is asked about a run that is about to fail, with its error if there is one. If it returns an error, something
	// other than the project is to blame, so the run is deleted and that error is returned. It can be nil.
	// It isn't asked about an apply that has started, whose record and downloads must stay whatever is to blame.
	Excuse func(error) error
	// LastAttempt means that a plan isn't tried again, so what Excuse returns doesn't delete it. The run then says that
	// gruntled gave up. It doesn't matter for other kinds of run.
	LastAttempt bool
	// Started is told the ID of the run as soon as it is on disk. It can be nil.
	Started func(id string)
	// Applying is called when the plan is done and an apply is about to start. It can be nil.
	Applying func()
}

// start records a new run.
func start(ctx context.Context, config *Config, kind result.Kind) (*store.Run, error) {
	if kind != result.KindPlan {
		// Only a plan of a pull request can say these things.
		config.RemovedUnits, config.LastAttempt = nil, false
	}
	commit := ""
	if config.PullRequest != nil {
		// The checkout is a merge that exists nowhere else, so its own commit would mean nothing to anyone.
		commit = config.PullRequest.Head[:7]
	} else {
		// Terragrunt creates files in the repo, so this must come first.
		commit = git.Commit(ctx, config.Repo)
	}
	saved, err := store.Start(config.Results, kind, commit, config.PullRequest, time.Now())
	if err == nil && config.Started != nil {
		config.Started(saved.ID)
	}
	if err == nil {
		saved.SetRemovedUnits(config.RemovedUnits)
		if config.Title != "" {
			saved.SetTitle(config.Title)
		}
	}
	return saved, err
}

// Fail records a run that failed before Terragrunt could start. why is public, and empty unless there is a public reason.
// details are private.
func Fail(ctx context.Context, config Config, kind result.Kind, why result.NotPlanned, details string) error {
	saved, err := start(ctx, &config, kind)
	if err != nil {
		return err
	}
	if kind == result.KindPlan {
		saved.SetNotPlanned(why)
	}
	var log shortLog
	fmt.Fprintln(&log, details)
	return errors.Join(saved.SaveLog(log.text()), saved.Finish(store.Failed, time.Now()))
}

// Outcome is what came out of a run that could classify its units.
type Outcome struct {
	Status store.Status
	// Summary is safe to publish.
	Summary result.PublicSummary
	// Units holds the readable plans and errors. It is private.
	Units []terragrunt.Unit
	// Unsaved holds the files with state that an apply couldn't save, see terragrunt.Applied. It is private.
	Unsaved []string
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

// Locked reports whether a unit wasn't applied because someone else holds the lock of its state. Its Lock says who.
func (o *Outcome) Locked() bool {
	return slices.ContainsFunc(o.Units, func(u terragrunt.Unit) bool { return u.Lock != nil })
}

// ErrTimeLimit means that a run was stopped because the deadline of its context had passed.
var ErrTimeLimit = errors.New("the run was stopped at its time limit")

// Execute plans every unit, applies them all if kind is an apply, and saves the run. A unit that isn't planned or applied
// makes the run's status failed, but isn't an error, and neither is drift. If ctx is cancelled, Execute stops Terragrunt,
// deletes the scratch files and records the run as interrupted. If the deadline of ctx passes, it does the same but records
// the run as failed, because an interrupted run is worth repeating and this one would only take as long again. Excuse isn't
// asked about it.
//
// Once an apply has started, Execute always returns what is known about the units, even along with an error.
func Execute(ctx context.Context, config Config, kind result.Kind) (*Outcome, error) {
	saved, err := start(ctx, &config, kind)
	if err != nil {
		return nil, err
	}

	done, tools, err := runUnits(ctx, config, kind, saved)
	units, applied := done.Units, done.Started
	classify := result.Classify
	if kind == result.KindApply {
		classify = result.ClassifyApply
	}
	outcome := &Outcome{
		Status:  store.Failed,
		Summary: result.Summarise(saved.ID, kind, saved.PR(), saved.Commit(), tools, classify(units)),
		Units:   units,
		Unsaved: done.Unsaved,
		Dir:     saved.Dir,
		LogFile: saved.LogFile(),
	}
	outcome.Summary.RemovedUnits = config.RemovedUnits
	tooLong := errors.Is(err, ErrTimeLimit)
	switch {
	case applied:
		// Something may have changed, so what is known must be saved whatever else happened.
		if !done.Complete {
			outcome.Summary.Result = result.Incomplete
		}
		if errors.Is(err, context.Canceled) {
			outcome.Status, err = store.Interrupted, errors.New("interrupted")
		}
		err = errors.Join(err, saved.SaveResults(units, outcome.Summary))
		if err == nil && outcome.Summary.Result == result.Complete {
			outcome.Status = store.Succeeded
		}
	case tooLong:
	case errors.Is(ctx.Err(), context.Canceled):
		outcome.Status, err = store.Interrupted, errors.New("interrupted")
	case err == nil:
		err = saved.SaveResults(units, outcome.Summary)
		if err == nil && outcome.Summary.Result != result.Incomplete {
			outcome.Status = store.Succeeded
		}
	}
	if outcome.Status == store.Failed && config.Excuse != nil && !applied && !tooLong {
		if problem := config.Excuse(err); problem != nil {
			// A plan that was cancelled doesn't count as an attempt.
			if !config.LastAttempt || errors.Is(problem, context.Canceled) {
				return nil, errors.Join(problem, err, saved.Discard())
			}
			// Its private files stay, but what is known about the units isn't their fault.
			outcome.Summary = result.Summarise(saved.ID, kind, saved.PR(), saved.Commit(), tools, nil)
			outcome.Summary.NotPlanned = result.GaveUp
			saved.SetNotPlanned(result.GaveUp)
			saved.SetRemovedUnits(nil)
			err = errors.Join(problem, err, saved.SaveResults(units, outcome.Summary))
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

// runUnits plans every unit, applies them all if kind is an apply, and saves the log. After a plan it only sets the units.
// It deletes everything else Terragrunt wrote for the run, except the downloads of an apply that didn't fully succeed.
func runUnits(ctx context.Context, config Config, kind result.Kind, saved *store.Run) (done terragrunt.Applied, tools terragrunt.Versions, err error) {
	if err := os.MkdirAll(config.Scratch, 0o700); err != nil {
		return done, tools, err
	}
	// Plan JSON holds sensitive values in plain text, so it must not outlive this function.
	scratch := filepath.Join(config.Scratch, saved.ID)
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return done, tools, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()

	// An apply can print a state that isn't saved anywhere else, so its log is never cut.
	var log io.Writer
	var short shortLog
	var file *os.File
	if log = &short; kind == result.KindApply {
		if file, err = os.Create(filepath.Join(scratch, "log.txt")); err != nil {
			return done, tools, err
		}
		defer func() { err = errors.Join(err, file.Close()) }()
		log = file
	}
	defer func() {
		if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w: %w", ErrTimeLimit, err)
		}
		if err != nil {
			fmt.Fprintln(log, err)
		}
		text, cut := short.text()
		var readErr error
		if file != nil {
			// Not by its name, because what ran could have put something else there.
			if _, readErr = file.Seek(0, io.SeekStart); readErr == nil {
				text, readErr = io.ReadAll(file)
			}
		}
		if readErr == nil {
			readErr = saved.SaveLog(text, cut)
		}
		if err != nil && readErr == nil {
			err = fmt.Errorf("%w (details are in the private log of run %s)", err, saved.ID)
		}
		err = errors.Join(err, readErr)
	}()
	dir := filepath.Join(config.Repo, config.WorkingDir)
	missing, inside, err := git.MissingSubmodules(ctx, dir, log)
	if err != nil {
		return done, tools, err
	}
	if inside {
		return done, tools, fmt.Errorf("%s is in a submodule that isn't checked out: %s", config.WorkingDir, terragrunt.CheckOutSubmodules)
	}
	if tools, err = terragrunt.ToolVersions(ctx, dir, config.Env, log); err != nil {
		return done, tools, err
	}
	units, err := terragrunt.PlanAll(ctx, dir, config.Env, scratch, missing, kind != result.KindApply, log)
	if kind != result.KindApply {
		return terragrunt.Applied{Units: units}, tools, err
	}
	if err != nil {
		return done, tools, err
	}
	if err := saved.SetLockIdentity(terragrunt.LockIdentity(config.Env)); err != nil {
		return done, tools, err
	}
	if config.Applying != nil {
		config.Applying()
	}
	done, err = terragrunt.ApplyAll(ctx, dir, config.Env, scratch, missing, units, file)
	return done, tools, err
}
