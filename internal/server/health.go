package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// Files and directories in the work directory. They can be deleted at any time while no server runs.
const (
	// claimFile says that the others were created by gruntled.
	claimFile = ".gruntled"
	cloneDir  = "repo.git"
	planDir   = "plan"
	// problemFile holds the details of the last problem, which are private.
	problemFile = "last-problem.txt"
	// unsavedDir holds state that a plan left behind. It is the only one that must not be deleted.
	unsavedDir = "unsaved-state"
)

// errForeign means that the work directory holds something of someone else's that gruntled would delete.
var errForeign = errors.New("GRUNTLED_WORK_DIR already has a repo.git, plan or last-problem.txt that gruntled didn't create. " +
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
	for _, name := range []string{cloneDir, planDir, problemFile} {
		if _, err := os.Lstat(filepath.Join(c.workDir, name)); err == nil {
			return errForeign
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return os.WriteFile(claimed, []byte("gruntled created this directory's files and deletes them when it needs to.\n"), 0o600)
}

// unsavedState is the file that OpenTofu writes if it can't save a state. A plan saves none, but a hook can apply something.
const unsavedState = "errored.tfstate"

// maxUnsaved is how many bytes of unsaved state are kept. A pull request can write files with that name too, and nobody but
// the operator deletes them.
const maxUnsaved = 64 << 20

// cleanUp deletes what earlier plans left behind, so that no pull request can use up the space of the others. Only the worker
// may call it, while nothing is planned. If it takes too long, the next call goes on where it stopped.
//
// What it doesn't delete is in section 5 of docs/design.md: the cache, saved runs and unsaved state.
func (s *server) cleanUp(ctx context.Context) error {
	if s.config.claim() != nil {
		// The server's check of itself says why. Nothing here may be deleted.
		return nil
	}
	limited, stop := context.WithTimeout(ctx, s.config.runTimeout)
	defer stop()
	// On a full volume, it couldn't be created when it is needed. If this fails, keepState reports it.
	_ = os.MkdirAll(filepath.Join(s.config.workDir, unsavedDir), 0o700)
	// The clone goes last, because keepState needs it.
	err := errors.Join(
		disk.RemoveAll(limited, filepath.Join(s.config.workDir, planDir), func(file string) error { return s.keepState(limited, file) }),
		s.cleanScratch(limited))
	if err == nil {
		// It holds the commits of every pull request that was fetched, and only the branch has to be fetched again.
		if free, freeErr := disk.Free(s.config.workDir); s.ranOut || freeErr == nil && free < disk.Low {
			err = disk.RemoveAll(limited, s.clone(), nil)
		}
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

// keepState moves a file out of the last plan's checkout if it holds a state that isn't saved anywhere else.
func (s *server) keepState(ctx context.Context, file string) error {
	if filepath.Base(file) != unsavedState {
		return nil
	}
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return err
	}
	dir := filepath.Join(s.config.workDir, unsavedDir)
	const lost = "a state that OpenTofu couldn't save was deleted"
	if info.Size() > maxUnsaved {
		s.report(lost, reason.Wrap("it is too large to keep", errors.New(file)))
		return nil
	}
	hash, committed, err := git.Content(ctx, s.clone(), file)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if committed {
		// It came with the pull request.
		return nil
	}
	if err != nil {
		// Without a clone, nobody can tell.
		hash = time.Now().UTC().Format("20060102T150405.000000000Z")
	}
	others, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	size := info.Size()
	for _, other := range others {
		if info, err := other.Info(); err == nil {
			// Even an empty file takes space.
			size += max(info.Size(), 4096)
		}
	}
	if size > maxUnsaved {
		s.report(lost, reason.Wrap(unsavedDir+" in GRUNTLED_WORK_DIR is full. Save what is in there and delete it", errors.New(file)))
		return nil
	}
	kept := filepath.Join(dir, hash+".tfstate")
	if err := errors.Join(os.MkdirAll(dir, 0o700), os.Rename(file, kept)); err != nil {
		return err
	}
	s.report("a plan left a state that OpenTofu couldn't save", reason.Wrap("a hook must have applied something. The state is in "+
		unsavedDir+" in GRUNTLED_WORK_DIR", fmt.Errorf("%s was moved to %s", file, kept)))
	return nil
}

// cleanScratch deletes what a killed server left in scratch, unless that is in memory. Others can use the same directory, so
// it deletes only what belongs to one of this server's plans.
func (s *server) cleanScratch(ctx context.Context) error {
	left, err := filepath.Glob(filepath.Join(s.config.run.Scratch, "*-plan-pr*"))
	for _, dir := range left {
		if _, statErr := os.Lstat(filepath.Join(s.config.run.Results, "runs", filepath.Base(dir), "run.json")); statErr == nil {
			err = errors.Join(err, disk.RemoveAll(ctx, dir, nil))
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
