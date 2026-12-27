package server

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// Files and directories in the work directory. All of them can be deleted at any time.
const (
	// claimFile says that the others were created by gruntled.
	claimFile = ".gruntled"
	cloneDir  = "repo.git"
	planDir   = "plan"
	// problemFile holds the details of the last problem, which are private.
	problemFile = "last-problem.txt"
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
