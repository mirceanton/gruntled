package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// A plan saves no state, but a hook in it can apply something. If OpenTofu can't save that state, it leaves an errored.tfstate
// somewhere in the checkout. Before the checkout is deleted, the server moves that file to
// <unsavedDir>/<pull request>/<hash>/errored.tfstate, where gruntled unblock finds it by its name. Any such file there blocks
// applies. A commit that contains one is never checked out, so all of them were left by a plan.

// Nobody but the operator deletes what is kept, and a pull request can write files with that name too. So these limit how many
// bytes are kept for one of them, and for all. Even an empty file takes some space, so each counts as leastState at least.
const (
	mostStates     = 64 << 20
	mostStatesOfPR = 16 << 20
	leastState     = 16 << 10
)

const (
	// notKept is the directory of an empty file that stands for all that didn't fit, so that they block applies too.
	notKept = "not-kept"
	// aboutFile says where a state comes from.
	aboutFile = "about.txt"
)

// rememberPlan saves whose commit is checked out next. It is only for readers and the limits, so it may fail, but it must not
// leave the name of another pull request.
func (s *server) rememberPlan(pr store.PullRequest) {
	s.rememberCheckout(strconv.Itoa(pr.Number))
}

// driftOwner is what a drift check has instead of the number of a pull request.
const driftOwner = "drift"

func (s *server) rememberCheckout(owner string) {
	file := filepath.Join(s.config.workDir, planFile)
	_ = os.Remove(file)
	_ = os.WriteFile(file, []byte(owner), 0o600)
}

// lastPlan returns the number of the pull request that the checkout is for, or 0 if it is for none or nobody knows. owner
// is a name for it.
func (s *server) lastPlan() (number int, owner string) {
	text, _ := os.ReadFile(filepath.Join(s.config.workDir, planFile))
	if string(text) == driftOwner {
		return 0, driftOwner
	}
	if number, _ = strconv.Atoi(string(text)); number == 0 {
		return 0, "unknown"
	}
	return number, fmt.Sprintf("pr-%d", number)
}

// freeName returns a path for a checkout that is set aside.
func (s *server) freeName(owner string) string {
	name := filepath.Join(s.config.workDir, asidePrefix+owner)
	for path, n := name, 2; ; path, n = fmt.Sprintf("%s.%d", name, n), n+1 {
		if _, err := os.Lstat(path); err != nil {
			return path
		}
	}
}

// deleteCheckouts deletes the last plan's checkout, after moving every unsaved state in it to unsavedDir. If one can't be moved,
// the whole checkout is set aside instead, so that the next plan can start. Applies are blocked in either case.
func (s *server) deleteCheckouts(ctx context.Context) error {
	entries, err := os.ReadDir(s.config.workDir)
	if err != nil {
		return err
	}
	s.emptyPlaceholders()
	stuck := false
	for _, entry := range entries {
		owner, aside := strings.CutPrefix(entry.Name(), asidePrefix)
		if !aside {
			continue
		}
		// Anything after a dot only makes the name of the checkout unique.
		owner, _, _ = strings.Cut(owner, ".")
		kept := &states{server: s, owner: owner}
		if err := kept.deleteCheckout(ctx, filepath.Join(s.config.workDir, entry.Name())); err != nil && ctx.Err() == nil {
			s.report("a checkout with an unsaved state still can't be deleted", reason.Wrap("GRUNTLED_WORK_DIR can't be used", err))
		}
		stuck = stuck || kept.stuck
	}
	plan := &states{server: s}
	plan.number, plan.owner = s.lastPlan()
	dontRepeat := func() {
		// If the server crashed during that plan, nothing else says that it must not be repeated.
		if pr, crashed := s.answers.crashedCommit(plan.number); crashed {
			s.recordAttempt(pr, s.answers.leaveState(pr))
		}
	}
	plan.found = dontRepeat
	err = plan.deleteCheckout(ctx, s.config.run.Repo)
	if plan.kept > 0 || plan.lost > 0 || plan.stuck {
		// On a full volume, this may only be saved now.
		dontRepeat()
	}
	if plan.stuck {
		stuck = true
		// This needs neither space nor the directory that the file couldn't be moved to.
		if aside := s.freeName(plan.owner); os.Rename(s.config.run.Repo, aside) == nil {
			s.report("a state that OpenTofu couldn't save can't be moved, so its whole checkout is kept",
				reason.Wrap("GRUNTLED_WORK_DIR can't be used", fmt.Errorf("the checkout is now in %s: %w", aside, err)))
			err = nil
		}
	}
	s.blockApplies(stuck)
	return err
}

// emptyPlaceholders does what keep couldn't if something killed the server.
func (s *server) emptyPlaceholders() {
	dir := filepath.Join(s.config.workDir, unsavedDir)
	owners, _ := os.ReadDir(dir)
	for _, owner := range owners {
		file := filepath.Join(dir, owner.Name(), notKept, block.StateFile)
		if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			_ = os.Truncate(file, 0)
		}
	}
}

// blockApplies makes sure that there is a block about the work directory if a plan has left a state. One is enough for all.
func (s *server) blockApplies(stuck bool) {
	dir := filepath.Join(s.config.workDir, unsavedDir)
	if _, err := os.Lstat(dir); !stuck && errors.Is(err, fs.ErrNotExist) {
		return
	}
	if files, err := terragrunt.UnsavedState(dir); !stuck && err == nil && len(files) == 0 {
		return
	}
	blocks, err := block.List(s.config.stateDir)
	// If they can't be read, applies are blocked anyway.
	if err != nil || slices.ContainsFunc(blocks, func(b block.Block) bool { return b.Dir == s.config.workDir }) {
		return
	}
	if err := block.Add(s.config.stateDir, block.Block{Dir: s.config.workDir, Checkout: block.AnyCheckout}); err != nil {
		// The files block applies too, as long as they are there.
		s.report("the block about an unsaved state can't be recorded", reason.Wrap(stateProblem, err))
	}
}

// states moves the unsaved states of one checkout.
type states struct {
	server *server
	owner  string
	// number is that of the pull request, if the checkout is the last plan's.
	number int
	// found is called before the first state is moved, so that a crash after that can't hide it. It can be nil.
	found func()
	// total is what unsavedDir holds, and own the owner's part of it. They are known once counted is true.
	counted    bool
	total, own int64
	kept, lost int
	first      string
	// stuck means that a state couldn't be moved, so it is still in the checkout.
	stuck bool
}

func (s *states) deleteCheckout(ctx context.Context, checkout string) error {
	err := disk.RemoveAll(ctx, checkout, func(file string) error {
		if filepath.Base(file) != block.StateFile {
			return nil
		}
		if s.found != nil {
			s.found()
			s.found = nil
		}
		err := s.keep(file)
		s.stuck = err != nil
		return err
	})
	const where = unsavedDir + " in GRUNTLED_WORK_DIR"
	if s.kept > 0 {
		s.server.report("a plan left a state that OpenTofu couldn't save, so applies are blocked",
			reason.Wrap("a hook must have applied something. The state is in "+where, fmt.Errorf("%d files, one was %s", s.kept, s.first)))
	}
	if s.lost > 0 {
		s.server.report("a state that OpenTofu couldn't save was deleted, so applies are blocked",
			reason.Wrap("it isn't a file, or doesn't fit next to what is in "+where, fmt.Errorf("%d files, one was %s", s.lost, s.first)))
		s.about(notKept, fmt.Sprintf("%d files with this name weren't kept. One was %s\n", s.lost, s.first))
	}
	return err
}

// keep moves a file to unsavedDir. If it doesn't fit there, only an empty file is left of it.
func (s *states) keep(file string) error {
	info, err := os.Lstat(file)
	if err != nil {
		return err
	}
	if err := s.count(); err != nil {
		return err
	}
	name, size := notKept, max(info.Size(), leastState)
	if info.Mode().IsRegular() {
		// Its owner may have been unable to read it.
		if err := os.Chmod(file, 0o600); err != nil {
			return err
		}
		if size <= mostStatesOfPR {
			hash, err := hashOf(file)
			if err != nil {
				return err
			}
			if _, err := os.Lstat(filepath.Join(s.dir(hash), block.StateFile)); err == nil {
				// It replaces a file with the same content.
				size = 0
			}
			if s.own+size <= mostStatesOfPR && s.total+size <= mostStates {
				name = hash
			}
		}
	}
	to := filepath.Join(s.dir(name), block.StateFile)
	if err := errors.Join(os.MkdirAll(s.dir(name), 0o700), os.Rename(file, to)); err != nil {
		return err
	}
	if s.first == "" {
		s.first = fmt.Sprintf("%s (%d bytes)", file, info.Size())
	}
	if name != notKept {
		s.own, s.total = s.own+size, s.total+size
		s.kept++
		s.about(name, "This was "+file+"\n")
		return nil
	}
	s.lost++
	if info.Mode().IsRegular() {
		return os.Truncate(to, 0)
	}
	return nil
}

func (s *states) dir(name string) string {
	return filepath.Join(s.server.config.workDir, unsavedDir, s.owner, name)
}

// about adds a line to what is known about a state. It can fail, because the state matters more.
func (s *states) about(name, text string) {
	file, err := os.OpenFile(filepath.Join(s.dir(name), aboutFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(file, "%s, plan of %s: %s", time.Now().UTC().Format(time.RFC3339), s.owner, text)
	_ = file.Close()
}

// count finds out how much is kept already.
func (s *states) count() error {
	if s.counted {
		return nil
	}
	s.own, s.total = 0, 0
	root := filepath.Dir(s.dir(""))
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.Name() != block.StateFile {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		size := max(info.Size(), leastState)
		s.total += size
		if strings.HasPrefix(path, s.dir("")+string(filepath.Separator)) {
			s.own += size
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	s.counted = err == nil
	return err
}

func hashOf(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	// OpenTofu doesn't do this. If it fails, the state is no worse off than before.
	_ = file.Sync()
	return hex.EncodeToString(hash.Sum(nil)), nil
}
