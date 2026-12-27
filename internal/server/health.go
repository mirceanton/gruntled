package server

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// Files and directories in the work directory. They can be deleted at any time while no server runs.
const (
	// claimFile says that the others were created by gruntled.
	claimFile = ".gruntled"
	cloneDir  = "repo.git"
	planDir   = "plan"
	applyDir  = "apply"
	// problemFile holds the details of the last problem, which are private.
	problemFile = "last-problem.txt"
	// planFile says which pull request the plan directory is for, or driftOwner.
	planFile = ".gruntled-plan"
	// unsavedDir holds states that plans left behind, and asidePrefix starts the name of a checkout with a state that couldn't be
	// moved there. They are the only ones that must not be deleted.
	unsavedDir  = "unsaved-state"
	asidePrefix = ".gruntled-unsaved-"
)

// errForeign means that the work directory holds something of someone else's that gruntled would delete.
var errForeign = errors.New("GRUNTLED_WORK_DIR already has a repo.git, plan, apply or last-problem.txt that gruntled didn't create. " +
	"Use an empty directory, because gruntled deletes these")

// claiming keeps a claim from taking the files of another one, which goes on at the same time, for someone else's.
// Nothing else is locked while it is held. server.report claims while it holds server.reporting, never the other way round.
var claiming sync.Mutex

// claim makes the work directory gruntled's own, unless what is in it belongs to someone else.
func (c config) claim() error {
	claiming.Lock()
	defer claiming.Unlock()
	if err := os.MkdirAll(c.workDir, 0o700); err != nil {
		return err
	}
	claimed := filepath.Join(c.workDir, claimFile)
	if info, err := os.Lstat(claimed); err == nil && info.IsDir() {
		// The CLI keeps its blocks in a directory of this name, so this is a project.
		return errForeign
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, name := range []string{cloneDir, planDir, applyDir, problemFile} {
		if _, err := os.Lstat(filepath.Join(c.workDir, name)); err == nil {
			return errForeign
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return os.WriteFile(claimed, []byte("gruntled created this directory's files and deletes them when it needs to.\n"), 0o600)
}

// cleanUp deletes what earlier runs left behind, so that no pull request can use up the space of the others. Only the worker
// may call it, while nothing is planned. If it takes too long, the next call goes on where it stopped.
//
// What it doesn't delete is in section 5 of docs/design.md: the cache, saved runs, blocks and unsaved states.
func (s *server) cleanUp(ctx context.Context) error {
	if s.config.claim() != nil {
		// The server's check of itself says why. Nothing here may be deleted.
		return nil
	}
	limited, stop := context.WithTimeout(ctx, s.config.runTimeout)
	defer stop()
	err := s.deletePlans(limited)
	switch applyErr := s.deleteApply(limited); {
	case errors.Is(applyErr, errUnsavedApply):
		// Something killed the server before it could record this.
		s.blockApplies(true)
	case !errors.Is(applyErr, errApplyNeeded):
		err = errors.Join(err, applyErr)
	}
	switch {
	case err == nil:
		s.ranOut = false
		return nil
	case ctx.Err() == nil && limited.Err() != nil:
		return reason.Wrap("deleting what earlier plans left takes longer than GRUNTLED_RUN_TIMEOUT, and goes on later", err)
	}
	return reason.Wrap("what earlier plans left can't be deleted", err)
}

// deletePlans is the part of cleanUp that touches no checkout of an apply, so an apply can call it before it has saved its end.
func (s *server) deletePlans(ctx context.Context) error {
	if s.config.claim() != nil {
		return nil
	}
	// This comes first, because moving a state can need a little space.
	var err error
	if free, freeErr := disk.Free(s.config.workDir); s.ranOut || freeErr == nil && free < disk.Low {
		// It holds the commits of every pull request that was fetched, and only the branch has to be fetched again.
		err = disk.RemoveAll(ctx, s.clone(), nil)
	}
	return errors.Join(err, s.cleanScratch(ctx), s.deleteCheckouts(ctx))
}

// freeSpace cleans up at the end of an attempt if a volume ran out of space during it. Until then, not even the end of the
// attempt can be saved.
func (s *server) freeSpace(ctx context.Context, space *spaceWatch) {
	space.stop()
	if space.problem() == nil {
		return
	}
	s.ranOut = true
	if err := s.cleanUp(ctx); err != nil && ctx.Err() == nil {
		s.report("a volume ran out of space and stays full for now", err)
	}
}

// cleanScratch deletes what a killed server left in scratch, unless that is in memory. Others can use the same directory, so
// it deletes only what belongs to one of this server's runs. The log of an apply stays, because it can have the only copy of a
// state. The rest of it goes: plan JSON has secrets in plain text.
func (s *server) cleanScratch(ctx context.Context) error {
	left, err := filepath.Glob(filepath.Join(s.config.run.Scratch, "*-plan-pr*"))
	checks, _ := filepath.Glob(filepath.Join(s.config.run.Scratch, "*-drift*"))
	left = append(left, checks...)
	for _, dir := range left {
		if _, statErr := os.Lstat(filepath.Join(s.config.run.Results, "runs", filepath.Base(dir), "run.json")); statErr == nil {
			err = errors.Join(err, disk.RemoveAll(ctx, dir, nil))
		}
	}
	applies, _ := filepath.Glob(filepath.Join(s.config.run.Scratch, "*-apply*"))
	if len(applies) == 0 {
		return err
	}
	if blocks, listErr := block.List(s.config.stateDir); listErr != nil || slices.ContainsFunc(blocks, func(b block.Block) bool { return b.Running }) {
		// Something that outlived the server may still need them.
		return err
	}
	runs, openErr := store.OpenRuns(s.config.run.Results, time.Now)
	if openErr != nil {
		return err
	}
	for _, dir := range applies {
		// gruntled apply records no head, and can be running.
		if saved, getErr := runs.Get(filepath.Base(dir)); getErr != nil || saved.Head == "" {
			continue
		}
		entries, readErr := os.ReadDir(dir)
		err = errors.Join(err, readErr)
		for _, entry := range entries {
			if entry.Name() != run.ApplyLog {
				err = errors.Join(err, disk.RemoveAll(ctx, filepath.Join(dir, entry.Name()), nil))
			}
		}
	}
	return err
}

// volume is a directory that a plan writes to.
type volume struct{ setting, dir string }

func (c config) volumes() []volume {
	return []volume{
		{"GRUNTLED_WORK_DIR", c.workDir},
		{"GRUNTLED_CACHE_DIR", c.cacheDir},
		{"GRUNTLED_SCRATCH_DIR", c.run.Scratch},
		{"GRUNTLED_RESULTS_DIR", filepath.Join(c.run.Results, "runs")},
	}
}

// check returns an error if this server can't plan anything at the moment. It uses nothing from a pull request, so none
// can be to blame.
func (c config) check(ctx context.Context, env []string) error {
	if err := c.claim(); err != nil {
		if errors.Is(err, errForeign) {
			return reason.Wrap(errForeign.Error(), err)
		}
		return reason.Wrap("GRUNTLED_WORK_DIR can't be used", err)
	}
	for _, volume := range c.volumes() {
		if err := tryWriting(volume.dir); err != nil {
			return reason.Wrap(volume.setting+" can't be written to", err)
		}
		if free, err := disk.Free(volume.dir); err == nil && free < disk.Low {
			return reason.New(volume.setting + " is full")
		}
	}
	if err := terragrunt.CheckSettings(env); err != nil {
		return reason.Wrap("a Terragrunt secret keeps units from being planned in full", err)
	}
	if _, err := terragrunt.ToolVersions(ctx, c.run.Scratch, env, io.Discard); err != nil {
		return reason.Wrap("Terragrunt or OpenTofu can't be run", err)
	}
	return nil
}

func tryWriting(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".gruntled-check-")
	if err != nil {
		return err
	}
	_, err = file.Write(make([]byte, 4096))
	if err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close(), os.Remove(file.Name()))
}

// spaceWatch notices when a volume fills up, even if whatever filled it is deleted again right away.
type spaceWatch struct {
	volumes []volume
	stop    func()

	mu   sync.Mutex
	full string
}

func (c config) watchSpace() *spaceWatch {
	w := &spaceWatch{volumes: c.volumes()}
	done := make(chan struct{})
	w.stop = sync.OnceFunc(func() { close(done) })
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				w.look()
			}
		}
	}()
	return w
}

func (w *spaceWatch) look() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, volume := range w.volumes {
		if free, err := disk.Free(volume.dir); err == nil && free < disk.Low {
			w.full = volume.setting
		}
	}
}

// problem returns an error if a volume has been full since the watch began.
func (w *spaceWatch) problem() error {
	w.look()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.full == "" {
		return nil
	}
	return reason.New(w.full + " ran out of space")
}
