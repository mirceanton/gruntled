package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// While a state isn't saved, another apply could create its resources a second time. So applies are blocked until someone has
// recovered it. Two things block: a record in the state directory, see package block, and any errored.tfstate in the working
// directory, or anywhere in the work directory of a server.

// ErrBlocked means that an apply didn't start, because an earlier one couldn't save a state or may not have saved it.
var ErrBlocked = errors.New("applies are blocked, because an earlier one may not have saved a state. Recover it, then run gruntled unblock")

// errFoundUnsaved means that this run was the first to notice an unsaved state, so its log says where that is.
var errFoundUnsaved = errors.New("there is an errored.tfstate in the working directory")

// searchToUnblock is how Unblock searches a directory. Tests replace it.
var searchToUnblock = terragrunt.UnsavedState

// ErrNotBlocked means that there is nothing to unblock.
var ErrNotBlocked = errors.New("applies aren't blocked")

// StillUnsavedError means that applies stay blocked, because there are still states that nobody has recovered.
type StillUnsavedError struct {
	// Files is private. Each is an errored.tfstate, or output of OpenTofu with a printed state.
	Files []string
}

func (e *StillUnsavedError) Error() string {
	return "applies stay blocked, because there is still a file with an unsaved state, or a part of one"
}

// UnresolvableError means that applies stay blocked, and that only deleting a file by hand can change that.
type UnresolvableError struct {
	// File is private.
	File   string
	reason string
}

func (e *UnresolvableError) Error() string { return "applies stay blocked, because " + e.reason }

// checkBlock returns ErrBlocked unless an apply may start. dir is where Terragrunt runs. log is private.
func checkBlock(config Config, dir, runID string, log io.Writer) error {
	blocks, err := block.List(config.State)
	if err != nil {
		fmt.Fprintf(log, "Nobody knows whether applies are blocked, because of the state directory %s\n", config.State)
		fmt.Fprintln(log, err)
		if damaged := new(block.DamagedError); errors.As(err, &damaged) {
			fmt.Fprintf(log, "The damaged file is %s\n", damaged.File)
			return fmt.Errorf("%w: %w", ErrBlocked, err)
		}
		// Any other error can name files.
		return fmt.Errorf("%w: the state directory can't be read", ErrBlocked)
	}
	// Another apply that is still running can yet save its state.
	blocks = slices.DeleteFunc(blocks, func(b block.Block) bool { return b.Running })
	if len(blocks) > 0 {
		for _, b := range blocks {
			fmt.Fprintf(log, "Applies are blocked since run %s. Recover the state and run gruntled unblock.\n"+
				"Unit: %q\nWorking directory: %s\nWhat OpenTofu printed, if the files exist: %q\nRecord: %s\n", b.RunID, b.Unit, b.Dir, b.Outputs(), b.File())
			// It is blocked in any case, so this is only for the reader.
			if files, _ := terragrunt.UnsavedState(b.Dir); len(files) > 0 {
				fmt.Fprintf(log, "Files with a state: %q\n", files)
			}
		}
		return ErrBlocked
	}
	where := dir
	if config.WorkDir != "" {
		// A server can have been killed before it could record what a plan left.
		where = config.WorkDir
	}
	files, err := terragrunt.UnsavedState(where)
	if len(files) > 0 {
		fmt.Fprintf(log, "An earlier apply couldn't save a state. Recover these files and run gruntled unblock.\nFiles: %q\n", files)
		// The file alone blocks too, but it could be deleted before anyone has looked at it.
		return errors.Join(ErrBlocked, errFoundUnsaved, addBlock(config, dir, runID, log))
	}
	if err != nil {
		fmt.Fprintln(log, err)
		return errors.New("can't tell whether an earlier apply saved every state")
	}
	if err := block.Clean(config.State); err != nil {
		fmt.Fprintln(log, err)
		return errors.New("can't delete what an apply that was killed left in the state directory")
	}
	return nil
}

// Blocked records a run with the status blocked if an apply can't start, and reports whether it did. It neither plans nor applies
// anything, and doesn't need Repo. After an error, nobody knows whether an apply may start.
func Blocked(ctx context.Context, config Config) (blocked bool, err error) {
	if free, err := mayStart(config); free || err != nil {
		return false, err
	}
	saved, err := start(ctx, &config, result.KindApply)
	if err != nil {
		return false, err
	}
	var log shortLog
	switch err := checkBlock(config, filepath.Join(config.Repo, config.WorkingDir), saved.ID, &log); {
	case err == nil:
		// Someone has just run gruntled unblock.
		return false, unusable(resultsSetting, saved.Discard())
	case !errors.Is(err, ErrBlocked):
		return false, errors.Join(err, unusable(resultsSetting, saved.Discard()))
	case errors.Is(err, errFoundUnsaved):
		saved.MarkUnsaved()
	}
	fmt.Fprintln(&log, ErrBlocked)
	return true, unusable(resultsSetting, errors.Join(saved.SaveLog(log.text()), saved.Finish(store.RunBlocked, time.Now())))
}

// mayStart is checkBlock for a server, without anything that needs a run.
func mayStart(config Config) (bool, error) {
	risk, err := FindRisk(config.State, config.WorkDir)
	if err != nil && !risk.File {
		return false, fmt.Errorf("GRUNTLED_WORK_DIR can't be searched for unsaved states: %w", err)
	}
	return !risk.Blocked && !risk.File, nil
}

// Risk is what says that a state may not be saved.
type Risk struct {
	// Blocked means that there is a block, or that nobody knows.
	Blocked bool
	// Running means that something is still being applied, which can yet save its state.
	Running bool
	// File means that there is an errored.tfstate.
	File bool
}

// Any reports whether there is any reason to leave everything as it is.
func (r Risk) Any() bool { return r.Blocked || r.Running || r.File }

// FindRisk looks for blocks in a state directory and for unsaved states in dir, which can take long. After an error, there may be more of
// those.
func FindRisk(state, dir string) (Risk, error) {
	var risk Risk
	blocks, err := block.List(state)
	risk.Blocked = err != nil
	for _, b := range blocks {
		risk.Running = risk.Running || b.Running
		risk.Blocked = risk.Blocked || !b.Running
	}
	files, err := terragrunt.UnsavedState(dir)
	risk.File = len(files) > 0
	return risk, err
}

// addBlock keeps applies from starting until Unblock is called. dir is where Terragrunt ran. log is private.
func addBlock(config Config, dir, runID string, log io.Writer) error {
	b := block.Block{RunID: runID, Dir: config.WorkDir, Checkout: block.AnyCheckout}
	var err error
	if config.WorkDir == "" {
		b.Checkout = ""
		b.Dir, err = filepath.Abs(dir)
	}
	if err == nil {
		err = block.Add(config.State, b)
	}
	if err != nil {
		fmt.Fprintln(log, err)
		return errors.New("can't record that applies are blocked, so don't apply again before every state is recovered")
	}
	return nil
}

// Unblock lets applies start again, and returns the directories where it looked for blocks. It refuses with
// StillUnsavedError as long as any state is left, and with another error if it can't tell. It only clears the blocks that it
// has checked, not one that was added in the meantime.
func Unblock(config Config) (looked []string, err error) {
	dir, err := filepath.Abs(filepath.Join(config.Repo, config.WorkingDir))
	if err != nil {
		return nil, err
	}
	looked = []string{config.State}
	if config.serverState != "" {
		// In the server's container, its blocks are the ones that matter.
		if _, err := os.Stat(config.serverState); err == nil {
			looked = append(looked, config.serverState)
		}
	}
	var blocks []block.Block
	for _, state := range looked {
		found, err := block.List(state)
		if damaged := new(block.DamagedError); errors.As(err, &damaged) {
			return looked, &UnresolvableError{damaged.File, err.Error()}
		}
		if err != nil {
			return looked, errors.New("applies stay blocked, because the state directory can't be read")
		}
		blocks = append(blocks, found...)
	}
	if slices.ContainsFunc(blocks, func(b block.Block) bool { return b.Running }) {
		return looked, errors.New("an apply is still running, so nobody knows whether it can save its state. Try again when it has ended")
	}

	dirs := []string{dir}
	if config.serverWork != "" {
		// A server that was killed may not have recorded yet what a plan left there.
		dirs = append(dirs, config.serverWork)
	}
	for _, b := range blocks {
		dirs = append(dirs, b.Dir)
	}
	slices.Sort(dirs)
	var files []string
	searched := make(map[string]bool)
	for _, dir := range slices.Compact(dirs) {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		found, err := searchToUnblock(dir)
		if errors.Is(err, terragrunt.ErrNoDirectory) && len(found) == 0 {
			// The server has just deleted this checkout. It keeps the unsaved states of one in its work directory.
			continue
		}
		if err != nil && len(found) == 0 {
			return looked, errors.New("applies stay blocked, because not every directory can be searched for an errored.tfstate")
		}
		files = append(files, found...)
		searched[dir] = true
	}
	for _, b := range blocks {
		printed, err := b.PrintedState()
		if err != nil {
			return looked, errors.New("applies stay blocked, because it can't be read what OpenTofu printed")
		}
		files = append(files, printed...)
	}
	if len(files) > 0 {
		slices.Sort(files)
		return looked, &StillUnsavedError{slices.Compact(files)}
	}
	if len(blocks) == 0 {
		if !searched[dir] && len(looked) == 1 {
			return looked, fmt.Errorf("there is no directory %s here, so nobody knows whether applies are blocked", config.WorkingDir)
		}
		return looked, ErrNotBlocked
	}
	for _, b := range blocks {
		// A container can see the same checkout under another path.
		if !slices.ContainsFunc([]string{b.Dir, dir}, func(dir string) bool { return searched[dir] && b.IsHere(dir) }) {
			return looked, &UnresolvableError{b.File(), "the checkout with the unsaved state isn't here, or is a new one. Run this where the apply ran"}
		}
	}
	for _, b := range blocks {
		if b.Remove() != nil {
			return looked, errors.New("applies stay blocked, because a record in the state directory can't be deleted")
		}
	}
	return looked, nil
}
