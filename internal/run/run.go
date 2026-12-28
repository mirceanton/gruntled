// Package run carries out a run from start to finish: it runs Terragrunt, classifies the units and saves the results.
package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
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
	// State is the directory of the blocks that keep applies from starting, see package block. It is absolute.
	State string
	// WorkDir is the directory of a server that has Repo in it, and the states that plans left. It is empty outside the server.
	// The checkouts in it come and go, so blocks are about all of it.
	WorkDir string
	// serverState is another such directory, which only Unblock uses. It is empty if State was chosen by the user.
	serverState string
	// serverWork is the work directory of a server, where only Unblock looks for states that nobody has recorded yet.
	serverWork string
	// commit is what is checked out in Repo, or nil if that isn't known yet.
	commit *string
	// Commit is the full hash of what is checked out in Repo, if the caller knows it. It is for the server's runs that aren't for a
	// pull request.
	Commit string
	// AppliedRun is the ID of the last successful apply. Plans record it, because the next apply makes them outdated.
	AppliedRun string
	// Attempt counts the attempts of an apply. 0 means the first.
	Attempt int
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
	// It isn't asked about an apply that has started or a run that left a state, whose record and downloads must stay whatever is
	// to blame.
	Excuse func(error) error
	// LastAttempt means that a plan isn't tried again, so what Excuse returns doesn't delete it. The run then says that
	// gruntled gave up. It doesn't matter for other kinds of run.
	LastAttempt bool
	// MakeSpace is called before something is saved that must not be lost: when a plan has left an unsaved state, or may have, and
	// at the end of every apply. Terragrunt has ended then, so it can delete files, but not the checkout of an apply. It can be nil.
	MakeSpace func()
	// Unsaved is given an apply of which something couldn't be saved. It has to call SaveRest later, so for the apply this isn't an
	// error. It can be nil.
	Unsaved func(*store.Run)
	// Journal makes an apply keep a journal, see block.StartJournal. The next server needs it if this one is killed.
	Journal bool
	// Runs is called once the journal of an apply has started, before anything can run that may change a state. If it returns an error,
	// nothing does. It can be nil.
	Runs func() error
	// Left holds the locks that earlier applies may have left when they were killed. This one clears them.
	Left []terragrunt.LeftLocks
	// Started is told the ID of the run as soon as it is on disk. It can be nil.
	Started func(id string)
	// Applying is called when the plan is done and an apply is about to start. After an error, nothing is applied. It can be nil.
	Applying func() error
}

// ApplyLog is the log of an apply in its scratch directory, until that is saved with the run.
const ApplyLog = "log.txt"

// AppliedFile is where a server that applies keeps what it has applied, in the state directory.
const AppliedFile = "last-applied.json"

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
	} else if config.Commit != "" {
		commit = config.Commit[:7]
	} else if config.commit != nil {
		commit = *config.commit
	} else {
		// Terragrunt creates files in the repo, so this must come first.
		commit = git.Commit(ctx, config.Repo)
	}
	about := config.PullRequest
	if about == nil && config.Commit != "" {
		about = &store.PullRequest{Head: config.Commit}
	}
	saved, err := store.Start(config.Results, kind, commit, about, time.Now())
	err = unusable(resultsSetting, err)
	if err == nil && config.Started != nil {
		config.Started(saved.ID)
	}
	if err == nil {
		saved.SetRemovedUnits(config.RemovedUnits)
		if config.Commit != "" || config.AppliedRun != "" {
			saved.SetApplied(config.Commit, config.AppliedRun)
		}
		if config.Title != "" {
			saved.SetTitle(config.Title)
		}
	}
	if err == nil && config.Attempt > 1 {
		saved.SetAttempt(config.Attempt)
	}
	return saved, err
}

const (
	resultsSetting = "GRUNTLED_RESULTS_DIR"
	scratchSetting = "GRUNTLED_SCRATCH_DIR"
)

// unusable returns an error that says which setting is to blame for err, and why. It leaves out the path, because the error can
// be printed in public.
func unusable(setting string, err error) error {
	if err == nil {
		return nil
	}
	if why := syscall.Errno(0); errors.As(err, &why) {
		return fmt.Errorf("%s can't be used: %w", setting, why)
	}
	return fmt.Errorf("%s can't be used", setting)
}

// startJournal starts the journal of an apply, before anything can run that may change a state.
func startJournal(config Config, id string, log io.Writer) error {
	hidden, err := terragrunt.HidesChanges(config.Repo)
	if hidden {
		fmt.Fprintln(log, "There are hooks or run_cmd in the repo, stacks that Terragrunt downloads, or files that can't be searched for them. gruntled can't "+
			"see everything that those change. So if it is killed during this run, it doesn't apply this commit again.", err)
	}
	if err := block.StartJournal(config.State, id, hidden); err != nil {
		fmt.Fprintln(log, err)
		return errors.New("can't record what is applied, so nothing was")
	}
	if config.Runs != nil {
		return config.Runs()
	}
	return nil
}

// notSaved returns an error about saving something of an apply that has started, unless it will be saved later.
func (c *Config) notSaved(err error) error {
	if c.Unsaved != nil {
		return nil
	}
	return unusable(resultsSetting, err)
}

// inLog says that the run's log has the details of an error.
func inLog(err error, run *store.Run) error {
	return fmt.Errorf("%w (details are in the private log of run %s)", err, run.ID)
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
	return unusable(resultsSetting, errors.Join(saved.SaveLog(log.text()), saved.Finish(store.Failed, time.Now())))
}

// Outcome is what came out of a run that could classify its units.
type Outcome struct {
	Status store.Status
	// Summary is safe to publish.
	Summary result.PublicSummary
	// Units holds the readable plans and errors. It is private.
	Units []terragrunt.Unit
	// Unsaved is about the states that an apply may not have saved. Applies are blocked if there are any.
	Unsaved terragrunt.Unsaved
	// NoSpace means that units failed, but only because there was too little space to start them.
	NoSpace bool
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

// ErrInterrupted means that a run was stopped because its context was cancelled. A run that had reached its time limit before that has
// ErrTimeLimit instead.
var ErrInterrupted = errors.New("interrupted")

// ErrHidden means that a run was interrupted or stopped at its time limit, and that something in it, such as a hook, may have lost a state
// then without gruntled noticing. So the same commit must not be applied again.
var ErrHidden = errors.New("a hook may have been stopped before it could save a state")

// ErrTimeLimit means that a run was stopped because the deadline of its context had passed.
var ErrTimeLimit = errors.New("the run was stopped at its time limit")

// Execute plans every unit, applies them all if kind is an apply, and saves the run. A unit that isn't planned or applied
// makes the run's status failed, but isn't an error, and neither is drift. If ctx is cancelled, Execute stops Terragrunt,
// deletes the scratch files and records the run as interrupted. If the deadline of ctx passes, it does the same but records
// the run as failed, because an interrupted run is worth repeating and this one would only take as long again. Excuse isn't
// asked about it.
//
// An apply doesn't start if applies are blocked. The run's status then says so, and the error is ErrBlocked. An apply that
// may leave a state unsaved blocks later ones.
//
// Once an apply has started, Execute always returns what is known about the units, even along with an error.
func Execute(ctx context.Context, config Config, kind result.Kind) (*Outcome, error) {
	saved, err := start(ctx, &config, kind)
	if err != nil {
		return nil, err
	}
	if kind == result.KindApply && config.Unsaved != nil {
		defer func() {
			if saved.Unsaved() {
				config.Unsaved(saved)
			}
		}()
	}

	done, tools, err := runUnits(ctx, config, kind, saved)
	units, applied := done.Units, done.Started
	tooLong := errors.Is(err, ErrTimeLimit)
	// A hook can have been stopped before it could save a state, without a trace.
	hidden := kind == result.KindApply && config.Journal && (tooLong || errors.Is(ctx.Err(), context.Canceled)) && block.Hides(config.State, saved.ID)
	unsaved := done.Unsaved.Possible || errors.Is(err, terragrunt.ErrUnsavedByHook) || errors.Is(err, errFoundUnsaved)
	if unsaved {
		saved.MarkUnsaved()
	}
	classify := result.Classify
	if kind == result.KindApply {
		classify = result.ClassifyApply
	}
	outcome := &Outcome{
		Status:  store.Failed,
		Summary: result.Summarise(saved.ID, kind, saved.PR(), saved.Commit(), tools, classify(units)),
		Units:   units,
		Unsaved: done.Unsaved,
		NoSpace: done.NoSpace,
		Dir:     saved.Dir,
		LogFile: saved.LogFile(),
	}
	outcome.Summary.RemovedUnits = config.RemovedUnits
	mayHaveLost := func() {
		if hidden {
			err = errors.Join(err, ErrHidden)
			saved.MarkUnsaved()
			saved.SetNotPlanned(result.KilledUnsafely)
			outcome.Summary.NotPlanned = result.KilledUnsafely
		}
	}
	switch {
	case applied:
		// Something may have changed, so what is known must be saved whatever else happened.
		if !done.Complete {
			outcome.Summary.Result = result.Incomplete
		}
		switch {
		case tooLong:
			mayHaveLost()
		case errors.Is(err, context.Canceled):
			outcome.Status, err = store.Interrupted, ErrInterrupted
			mayHaveLost()
		}
		err = errors.Join(err, config.notSaved(saved.SaveResults(units, outcome.Summary)))
		if err == nil && outcome.Summary.Result == result.Complete {
			outcome.Status = store.Succeeded
		}
	case errors.Is(err, ErrBlocked):
		outcome.Status = store.RunBlocked
	case tooLong:
		if unsaved && kind == result.KindApply {
			saved.SetNotPlanned(result.KilledUnsafely)
		} else {
			mayHaveLost()
		}
	case errors.Is(ctx.Err(), context.Canceled):
		outcome.Status = store.Interrupted
		if unsaved && kind == result.KindApply {
			// It isn't over with the interrupt.
			err = errors.Join(ErrInterrupted, terragrunt.ErrUnsavedByHook)
			saved.SetNotPlanned(result.KilledUnsafely)
			break
		}
		err = ErrInterrupted
		if mayHaveLost(); !hidden && kind == result.KindApply {
			saved.SetNotPlanned(result.KilledEarly)
		}
	case err == nil:
		err = unusable(resultsSetting, saved.SaveResults(units, outcome.Summary))
		if err == nil && outcome.Summary.Result != result.Incomplete {
			outcome.Status = store.Succeeded
		}
	}
	if outcome.Status == store.Failed && config.Excuse != nil && !applied && !tooLong && !unsaved {
		if problem := config.Excuse(err); problem != nil {
			// A plan that was cancelled doesn't count as an attempt.
			if !config.LastAttempt || errors.Is(problem, context.Canceled) {
				return nil, errors.Join(problem, err, unusable(resultsSetting, saved.Discard()))
			}
			// Its private files stay, but what is known about the units isn't their fault.
			outcome.Summary = result.Summarise(saved.ID, kind, saved.PR(), saved.Commit(), tools, nil)
			outcome.Summary.NotPlanned = result.GaveUp
			saved.SetNotPlanned(result.GaveUp)
			saved.SetRemovedUnits(nil)
			err = errors.Join(problem, err, unusable(resultsSetting, saved.SaveResults(units, outcome.Summary)))
		}
	}
	if unsaved && outcome.Status == store.Failed && kind == result.KindPlan && saved.PR() != 0 {
		saved.SetNotPlanned(result.UnsavedState)
	}
	finishErr := saved.Finish(outcome.Status, time.Now())
	if applied {
		finishErr = config.notSaved(finishErr)
	}
	if err := errors.Join(err, unusable(resultsSetting, finishErr)); err != nil {
		if applied {
			return outcome, err
		}
		return nil, err
	}
	return outcome, nil
}

// leftState reports whether a plan left an unsaved state outside of its downloads, or may have. file is the log of an apply, or
// nil, and then short is the log. log is either.
func leftState(config Config, dir string, file *os.File, short *shortLog, log io.Writer) bool {
	lost := &short.lost
	where := config.Repo
	switch {
	case file != nil:
		// What Terragrunt starts writes to the file itself.
		var err error
		if lost, err = findLost(file); err != nil {
			fmt.Fprintln(log, "What the plan printed can't be searched for a state:", err)
			return true
		}
		where = dir
	case config.WorkDir == "":
		// The files can be from before. The next apply finds them.
		where = ""
	}
	if lost.Found {
		fmt.Fprintln(log, "OpenTofu said that it couldn't save a state. It may have printed the state, so look for it in this log.")
		return true
	}
	if where == "" {
		return false
	}
	files, err := terragrunt.UnsavedState(where)
	if len(files) == 0 && err == nil {
		return false
	}
	fmt.Fprintln(log, "A state couldn't be saved, or the search for it failed:", files, err)
	return true
}

// findLost searches a whole log for what OpenTofu says about a lost state.
func findLost(file *os.File) (*block.LostFinder, error) {
	lost := &block.LostFinder{}
	_, err := io.Copy(lost, io.NewSectionReader(file, 0, math.MaxInt64))
	return lost, err
}

// runUnits plans every unit, applies them all if kind is an apply, and saves the log. After a plan it only sets the units.
// It deletes everything else Terragrunt wrote for the run, except the downloads of an apply that didn't fully succeed.
func runUnits(ctx context.Context, config Config, kind result.Kind, saved *store.Run) (done terragrunt.Applied, tools terragrunt.Versions, err error) {
	// Without scratch there is no log yet, so this says more in the run's own.
	noScratch := func(err error) error {
		public := unusable(scratchSetting, err)
		if err := saved.SaveLog([]byte(err.Error()+"\n"), 0); err != nil {
			return errors.Join(public, unusable(resultsSetting, err))
		}
		return inLog(public, saved)
	}
	if err := os.MkdirAll(config.Scratch, 0o700); err != nil {
		return done, tools, noScratch(err)
	}
	// Plan JSON holds sensitive values in plain text, so it must not outlive this function.
	scratch := filepath.Join(config.Scratch, saved.ID)
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return done, tools, noScratch(err)
	}
	defer func() { err = errors.Join(err, unusable(scratchSetting, os.RemoveAll(scratch))) }()

	makeSpace := func() {
		if config.MakeSpace != nil {
			config.MakeSpace()
		}
	}
	// An apply can print a state that isn't saved anywhere else, so its log is never cut.
	var log io.Writer
	var short shortLog
	var file *os.File
	if log = &short; kind == result.KindApply {
		if file, err = os.Create(filepath.Join(scratch, ApplyLog)); err != nil {
			return done, tools, noScratch(err)
		}
		defer func() { err = errors.Join(err, unusable(scratchSetting, file.Close())) }()
		log = file
	}
	defer func() {
		if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w: %w", ErrTimeLimit, err)
		}
		if err != nil {
			fmt.Fprintln(log, err)
		}
		if kind == result.KindApply {
			// Whatever it was that filled the volume, the end of an apply must be saved.
			makeSpace()
		}
		text, cut := short.text()
		var readErr error
		if file != nil {
			// Not by its name, because what ran could have put something else there.
			if _, readErr = file.Seek(0, io.SeekStart); readErr == nil {
				text, readErr = io.ReadAll(file)
			}
			readErr = unusable(scratchSetting, readErr)
		}
		if readErr == nil {
			readErr = unusable(resultsSetting, saved.SaveLog(text, cut))
			if done.Started {
				readErr = config.notSaved(readErr)
			}
		}
		if err != nil && readErr == nil {
			err = inLog(err, saved)
		}
		err = errors.Join(err, readErr)
	}()
	dir := filepath.Join(config.Repo, config.WorkingDir)
	if kind == result.KindApply {
		if err := checkBlock(config, dir, saved.ID, log); err != nil {
			return done, tools, err
		}
	}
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
	blocks := terragrunt.Blocks{State: config.State, RunID: saved.ID, Journal: config.Journal && kind == result.KindApply, Left: config.Left}
	if blocks.Journal {
		if err := startJournal(config, saved.ID, log); err != nil {
			return done, tools, err
		}
	}
	if kind == result.KindApply {
		// From now on, something may run. A run that was killed before that has no lock identity.
		blocks.Identity = terragrunt.LockIdentity(config.Env)
		if err := saved.SetLockIdentity(blocks.Identity); err != nil {
			return done, tools, unusable(resultsSetting, err)
		}
	}
	// unsaved reports whether something that the run has started may have changed a state without saving it. OpenTofu itself may have had
	// no chance to say so. By now, nothing of the run is running any more.
	unsaved := func() bool {
		if !blocks.Journal || !block.Unsaved(config.State, saved.ID) {
			return false
		}
		fmt.Fprintln(log, "This run has started something that can change a state, such as a tofu command in a hook, and nothing says that the state is saved.")
		return true
	}
	units, err := terragrunt.PlanAll(ctx, dir, config.Env, scratch, blocks, missing, kind != result.KindApply, log)
	if !errors.Is(err, terragrunt.ErrUnsavedByHook) && (leftState(config, dir, file, &short, log) || unsaved()) {
		err = errors.Join(err, terragrunt.ErrUnsavedByHook)
	}
	if errors.Is(err, terragrunt.ErrUnsavedByHook) {
		makeSpace()
		// The next apply mustn't rely on finding a file, or on being able to search for it.
		problem := addBlock(config, dir, saved.ID, log)
		if problem == nil {
			problem = errors.New("nothing can be applied until you recover it and run gruntled unblock")
		}
		return done, tools, errors.Join(err, problem)
	}
	if kind != result.KindApply {
		return terragrunt.Applied{Units: units}, tools, err
	}
	if err != nil {
		return done, tools, err
	}
	if config.Applying != nil {
		if err := config.Applying(); err != nil {
			return done, tools, err
		}
	}
	done, err = terragrunt.ApplyAll(ctx, dir, config.Env, scratch, blocks, missing, units, file)
	if done.Started {
		makeSpace()
	}
	if lost, lostErr := findLost(file); done.Started && !done.Unsaved.Possible && (lost.Found || lostErr != nil) {
		// A hook of the apply said this, and there is no file.
		fmt.Fprintln(log, "Something said that it couldn't save a state, or this log can't be searched for that. Look for the state in here.")
		done.Unsaved.Possible, done.Complete = true, false
		err = errors.Join(err, errors.New("a state couldn't be saved, or may not have been"), unusable(scratchSetting, lostErr))
	}
	if done.Started && !done.Unsaved.Possible && unsaved() {
		done.Unsaved.Possible, done.Complete = true, false
		err = errors.Join(err, errors.New("a state couldn't be saved, or may not have been"))
	}
	if done.Unsaved.Possible && !done.Unsaved.Recorded {
		// The stand-in records what it applies, but a hook of the plan or something else can have left a state too.
		problem := addBlock(config, dir, saved.ID, log)
		done.Unsaved.Recorded = problem == nil
		err = errors.Join(err, problem)
	}
	return done, tools, err
}
