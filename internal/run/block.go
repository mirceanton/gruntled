package run

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// While a state isn't saved, another apply could create its resources a second time. So applies are blocked until someone has
// recovered it. Two things block: the file blocked.json, and any errored.tfstate in the working directory. The second one also
// works if gruntled was killed before it could save the first.

// ErrBlocked means that an apply didn't start, because an earlier one couldn't save a state or may not have saved it.
var ErrBlocked = errors.New("applies are blocked, because an earlier one may not have saved a state. Recover it, then run gruntled unblock")

// ErrNotBlocked means that there is nothing to unblock.
var ErrNotBlocked = errors.New("applies aren't blocked")

// StillUnsavedError means that applies stay blocked, because there are still states that nobody has recovered.
type StillUnsavedError struct {
	// Files is private.
	Files []string
}

func (e *StillUnsavedError) Error() string {
	return "applies stay blocked, because an errored.tfstate still exists"
}

// checkBlock returns ErrBlocked unless an apply may start. dir is where Terragrunt runs. log is private.
func checkBlock(config Config, dir, runID string, log io.Writer) error {
	switch block, err := store.ReadBlock(config.State); {
	case err != nil:
		fmt.Fprintf(log, "Nobody knows whether applies are blocked, because of the file blocked.json in %s\n", config.State)
		return fmt.Errorf("%w: %w", ErrBlocked, err)
	case block != nil:
		fmt.Fprintf(log, "Applies are blocked since run %s. Recover these states and run gruntled unblock.\nUnits: %q\nFiles: %q\n",
			block.RunID, block.Units, block.Files)
		return ErrBlocked
	}
	files, err := terragrunt.UnsavedState(dir)
	if len(files) > 0 {
		fmt.Fprintf(log, "An earlier apply couldn't save a state. Recover these files and run gruntled unblock.\nFiles: %q\n", files)
		// The file alone blocks too, but it could be deleted before anyone has looked at it.
		return errors.Join(ErrBlocked, block(config, dir, runID, terragrunt.Applied{Unsaved: files}, log))
	}
	if err != nil {
		fmt.Fprintln(log, err)
		return errors.New("can't tell whether an earlier apply saved every state")
	}
	return nil
}

// block keeps applies from starting until Unblock is called. dir is where Terragrunt ran. log is private.
func block(config Config, dir, runID string, applied terragrunt.Applied, log io.Writer) error {
	dir, err := filepath.Abs(dir)
	if err == nil {
		var units []string
		for _, unit := range applied.Units {
			if unit.Unsaved {
				units = append(units, unit.Name)
			}
		}
		err = store.SaveBlock(config.State, store.Block{Since: time.Now(), RunID: runID, Units: units, Dir: dir, Files: applied.Unsaved})
	}
	if err != nil {
		fmt.Fprintln(log, err)
		return errors.New("can't record that applies are blocked, so don't apply again before every state is recovered")
	}
	return nil
}

// Unblock lets applies start again. It refuses with StillUnsavedError as long as any errored.tfstate is left, and with
// another error if it can't tell.
func Unblock(config Config) error {
	saved, err := store.ReadBlock(config.State)
	if err != nil {
		return fmt.Errorf("applies stay blocked: %w", err)
	}
	dir, err := filepath.Abs(filepath.Join(config.Repo, config.WorkingDir))
	if err != nil {
		return err
	}
	dirs := []string{dir}
	if saved != nil && saved.Dir != dir {
		dirs = append(dirs, saved.Dir)
	}
	var files []string
	searched := make(map[string]bool)
	for _, dir := range dirs {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		found, err := terragrunt.UnsavedState(dir)
		if err != nil && len(found) == 0 {
			return errors.New("applies stay blocked, because not every directory can be searched for an errored.tfstate")
		}
		files = append(files, found...)
		searched[dir] = true
	}
	if saved != nil {
		for _, file := range saved.Files {
			// If it can't tell, the file counts as there.
			if _, err := os.Lstat(file); !errors.Is(err, fs.ErrNotExist) && !slices.Contains(files, file) {
				files = append(files, file)
			}
		}
	}
	// A container can see the same checkout under another path. Then the block is in it, unless it is kept elsewhere.
	inside := searched[dir] && config.State == terragrunt.CacheDir(dir)
	switch {
	case len(files) > 0:
		return &StillUnsavedError{files}
	case saved == nil && !searched[dir]:
		return fmt.Errorf("there is no directory %s here, so nobody knows whether applies are blocked", config.WorkingDir)
	case saved == nil:
		return ErrNotBlocked
	case !searched[saved.Dir] && !inside:
		return errors.New("applies stay blocked, because the checkout with the unsaved state isn't here. Run this where the apply ran")
	}
	if store.ClearBlock(config.State) != nil {
		return errors.New("applies stay blocked, because blocked.json can't be deleted")
	}
	return nil
}
