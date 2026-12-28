package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// appliedFile is in the state directory. It says what was applied last and what is left to do.
const appliedFile = run.AppliedFile

// applied is the content of appliedFile.
type applied struct {
	Schema int `json:"schema"`
	// Commit is what the last successful apply applied, or what the branch had when the server started for the first time. It is
	// empty if the server doesn't know either yet.
	Commit string `json:"commit"`
	// Run is the ID of that apply, or empty if there was none.
	Run string `json:"run,omitempty"`
	// Partial means that an apply has started since and didn't succeed. So Commit no longer says what is there, and the next commit
	// must be applied even if it changes nothing compared to it.
	Partial   bool            `json:"partial,omitempty"`
	Unchanged unchangedBranch `json:"unchanged,omitzero"`
	Attempts  applyAttempts   `json:"attempts,omitzero"`
	// Before holds the attempts for the commit before the one in Attempts, until a fetch has confirmed that this one really is the
	// newest. GitHub can answer with an older commit for a while, and then the server must not forget that it gave one up.
	Before applyAttempts   `json:"attempts_before,omitzero"`
	Drift  firstDriftCheck `json:"first_drift_check,omitzero"`
	// Left holds the locks that applies may have left when they were killed, until an apply succeeds. Nothing changes a slice that is
	// already in here.
	Left []terragrunt.LeftLocks `json:"left_locks,omitempty"`
}

// unchangedBranch says that Head changes no infrastructure files compared to Since. That depends on Settings, see
// config.comparison.
type unchangedBranch struct {
	Head     string `json:"head"`
	Since    string `json:"since"`
	Settings string `json:"settings"`
}

// applyAttempts is about the attempts to apply one commit. It is on disk before an attempt starts.
type applyAttempts struct {
	Head string `json:"head"`
	// Count is how many attempts there were, including one that is running. One that GitHub or the server is to blame for doesn't
	// count, unless it had started to plan.
	Count   int  `json:"count"`
	Running bool `json:"running,omitempty"`
	// Run is the run of this attempt, once it can have changed something: a hook can do that during the plan already. Applying means that
	// the apply itself may have started. gruntled unblock changes neither. So if the server is killed, the next one knows that a state may
	// be lost, even if there is no block any more.
	Applying bool   `json:"applying,omitempty"`
	Run      string `json:"run,omitempty"`
	// GaveUp means that this commit isn't applied again. Only another one is.
	GaveUp bool `json:"gave_up,omitempty"`
	// Blocked means that a run says that applies are blocked. The commit is applied once they aren't any more.
	Blocked bool `json:"blocked,omitempty"`
	waiting
}

// takeBack makes an attempt that is running one that never was.
func (k *applyAttempts) takeBack() {
	if k.Running {
		k.Count, k.Running, k.Applying, k.Run = k.Count-1, false, false, ""
	}
}

// firstDriftCheck is the one that a server does instead of an apply when it doesn't know what was applied last.
type firstDriftCheck struct {
	Pending bool `json:"pending"`
	Running bool `json:"running,omitempty"`
	// Crashes is how many attempts never ended.
	Crashes int `json:"crashes,omitempty"`
	waiting
}

// applies remembers what was applied, even after a restart. It is safe for concurrent use.
type applies struct {
	dir   string
	retry run.Retry
	// shortest is the first wait after a failure that doesn't count.
	shortest time.Duration

	// mu protects everything below.
	mu    sync.Mutex
	saved applied
	// head is the newest commit of the branch at the last poll that could ask for it.
	head string
	// unread is why the file couldn't be read. As long as it is set, nothing may be applied.
	unread error
	// unsaved means that the file lacks something that is in saved.
	unsaved bool
	// unfinished are applies of which something couldn't be saved.
	unfinished []*store.Run
}

func newApplies(stateDir string, retry run.Retry, shortest time.Duration) *applies {
	return &applies{dir: stateDir, retry: retry, shortest: shortest, unread: errors.New("it wasn't read yet")}
}

// errDamaged means that appliedFile couldn't be used. The server goes on as if it had never applied anything.
var errDamaged = errors.New("the file is damaged or from another version of gruntled")

// crash is what an apply left that was running when an earlier server was killed.
type crash struct {
	attempts applyAttempts
	// lost means that a state may be lost, or that nothing proves the opposite.
	lost bool
	// left holds the locks that it may have left. It is nil if there are none, or if a state may be lost.
	left *terragrunt.LeftLocks
}

// load reads what an earlier server saved, unless that was done before. If the file is damaged, it is renamed and forgotten,
// and the error is errDamaged. After any other error, nothing is known and the next call tries again, unless there is a crash. That is
// about the apply that was running when an earlier server stopped, and then the error only says that this couldn't be saved. examine
// finds out what such an apply left.
func (a *applies) load(examine func(applyAttempts) crash) (crashed *crash, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unread == nil {
		return nil, nil
	}
	file := filepath.Join(a.dir, appliedFile)
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		a.unread = nil
		return nil, nil
	}
	if err != nil {
		a.unread = err
		return nil, err
	}
	var saved applied
	if err = json.Unmarshal(data, &saved); err == nil && (saved.Schema != 1 || !fullHash.MatchString(saved.Commit)) {
		err = fmt.Errorf("it has schema %d and commit %q", saved.Schema, saved.Commit)
	}
	if err != nil {
		if renameErr := os.Rename(file, file+damagedSuffix); renameErr != nil {
			a.unread = errors.Join(err, renameErr)
			return nil, a.unread
		}
		a.unread = nil
		return nil, fmt.Errorf("%w: %w", errDamaged, err)
	}
	a.saved, a.unread = saved, nil
	if !saved.Attempts.Running && !saved.Drift.Running {
		return nil, nil
	}
	if attempts := &a.saved.Attempts; attempts.Running {
		found := examine(*attempts)
		crashed = &found
		// Nobody knows how far it came.
		a.saved.Partial, a.saved.Drift = true, firstDriftCheck{}
		if found.left != nil {
			a.saved.Left = append(slices.Clone(a.saved.Left), *found.left)
		}
		// If a state may be lost, this commit must not be applied again, not even after gruntled unblock.
		a.end(attempts, found.lost)
	}
	if drift := &a.saved.Drift; drift.Running {
		drift.Running, drift.Crashes = false, drift.Crashes+1
		drift.Pending = drift.Crashes < result.MaxAttempts
		drift.postpone(a.shortest)
	}
	return crashed, a.save()
}

// loaded reports whether load has worked, so that anything can be applied.
func (a *applies) loaded() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.unread == nil
}

// end ends an attempt that counts.
func (a *applies) end(attempts *applyAttempts, final bool) {
	attempts.Running, attempts.Applying, attempts.Run = false, false, ""
	attempts.GaveUp = final || attempts.Count >= a.retry.Attempts
	attempts.waiting = waiting{}
	if !attempts.GaveUp {
		wait := a.retry.Wait(attempts.Count)
		attempts.waiting = waiting{Wait: wait, After: time.Now().Add(wait).UTC().Round(0)}
	}
}

// about returns what is known now, and the newest commit of the branch.
func (a *applies) about() (known applied, head string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saved, a.head
}

// lastRun returns the ID of the last successful apply, or nothing if there was none.
func (a *applies) lastRun() string {
	if a == nil {
		return ""
	}
	known, _ := a.about()
	return known.Run
}

// outdates reports whether something that was found out after an apply has to be found out again, because there was another one
// since. A nil a is for a server that doesn't apply.
func (a *applies) outdates(lastRun string) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.unread == nil && a.saved.Run != lastRun
}

// see remembers the newest commit of the branch. If the server has never applied anything, that is where it starts: it takes
// the commit for applied, and checks for drift instead. first says so. After an error, it has to be called again.
func (a *applies) see(head string) (first bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.head = head
	if a.saved.Commit != "" {
		return false, nil
	}
	before := a.saved
	a.saved = applied{Commit: head, Drift: firstDriftCheck{Pending: true}}
	if err := a.save(); err != nil {
		// Without the file, the next server would start at a newer commit and never apply what is in between.
		a.saved = before
		return false, err
	}
	return true, nil
}

// of returns the attempts to apply a commit. Those of another commit don't matter, so a newer one never waits for them.
func (k applied) of(head string) applyAttempts {
	switch head {
	case k.Attempts.Head:
		return k.Attempts
	case k.Before.Head:
		return k.Before
	}
	return applyAttempts{Head: head}
}

// next says what to do about the newest commit of the branch. wanted means that it still has to be applied, and due that this
// can start now.
func (a *applies) next(settings string, blocked bool) (head string, wanted, due bool) {
	known, head := a.about()
	if head == "" || known.Commit == "" {
		return head, false, false
	}
	if !known.Partial && (head == known.Commit || known.Unchanged == unchangedBranch{head, known.Commit, settings}) {
		return head, false, false
	}
	attempts := known.of(head)
	if attempts.GaveUp {
		return head, false, false
	}
	return head, true, attempts.due() && (!attempts.Blocked || !blocked)
}

// update changes what is known. If it can't be saved, this server remembers it all the same.
func (a *applies) update(change func(*applied)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	before := a.saved
	change(&a.saved)
	if reflect.DeepEqual(a.saved, before) && !a.unsaved {
		return nil
	}
	return a.save()
}

// updateAttempts is update for the attempts to apply a commit.
func (a *applies) updateAttempts(head string, change func(*applied, *applyAttempts)) error {
	return a.update(func(known *applied) {
		attempts := known.of(head)
		switch {
		case head == known.Before.Head:
			known.Before = applyAttempts{}
		case head != known.Attempts.Head && known.Before.Head == "":
			known.Before = known.Attempts
		}
		change(known, &attempts)
		known.Attempts = attempts
	})
}

// confirm records that a commit really is the newest one of the branch. So going back to the one before it counts as a new push.
func (a *applies) confirm(head string) error {
	return a.updateAttempts(head, func(known *applied, _ *applyAttempts) { known.Before = applyAttempts{} })
}

// begin records that an attempt starts, and returns its number. After an error it must not start.
func (a *applies) begin(head string) (number int, err error) {
	err = a.updateAttempts(head, func(_ *applied, attempts *applyAttempts) {
		attempts.Count, attempts.Running, attempts.Applying, attempts.Run, attempts.Blocked = attempts.Count+1, true, false, "", false
		number = attempts.Count
	})
	if err != nil {
		_ = a.cancel(head)
	}
	return number, err
}

// runs records that a run may change something from now on. After an error, it must not.
func (a *applies) runs(head, id string) error {
	return a.updateAttempts(head, func(_ *applied, attempts *applyAttempts) { attempts.Run = id })
}

// started records that something may be applied from now on. After an error, nothing may be.
func (a *applies) started(head string) error {
	return a.updateAttempts(head, func(known *applied, attempts *applyAttempts) {
		attempts.Applying = true
		// What a drift check would find now says nothing about the commit that was applied last.
		known.Partial, known.Drift = true, firstDriftCheck{}
	})
}

// cancel forgets the attempt that is running, for example because the server stops.
func (a *applies) cancel(head string) error {
	return a.updateAttempts(head, func(_ *applied, attempts *applyAttempts) { attempts.takeBack() })
}

// postpone is cancel for an attempt that has to wait before it is repeated.
func (a *applies) postpone(head string) error {
	return a.updateAttempts(head, func(_ *applied, attempts *applyAttempts) {
		attempts.takeBack()
		attempts.postpone(a.shortest)
	})
}

// fail records that an attempt failed. final means that the commit must not be applied again.
func (a *applies) fail(head string, final bool) error {
	return a.updateAttempts(head, func(_ *applied, attempts *applyAttempts) { a.end(attempts, final) })
}

// block records that a run says that applies are blocked. That isn't an attempt.
func (a *applies) block(head string) error {
	return a.updateAttempts(head, func(_ *applied, attempts *applyAttempts) {
		attempts.takeBack()
		attempts.Blocked = true
		// This only matters if nothing but an apply can see that applies are blocked.
		attempts.postpone(a.shortest)
	})
}

// skip records that a commit changes no infrastructure files.
func (a *applies) skip(head, settings string) error {
	return a.update(func(known *applied) {
		known.Unchanged = unchangedBranch{head, known.Commit, settings}
		known.Attempts = applyAttempts{}
	})
}

// succeed records what was applied.
func (a *applies) succeed(head, id string) error {
	return a.update(func(known *applied) { *known = applied{Commit: head, Run: id} })
}

// keep remembers an apply of which something couldn't be saved.
func (a *applies) keep(run *store.Run) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unfinished = append(a.unfinished, run)
}

// saveRest tries again to save whatever couldn't be saved. stateErr is about what a restart would forget, and runErr about the
// results of applies.
func (a *applies) saveRest() (stateErr, runErr error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unsaved {
		stateErr = a.save()
	}
	a.unfinished = slices.DeleteFunc(a.unfinished, func(run *store.Run) bool {
		err := run.SaveRest()
		runErr = errors.Join(runErr, err)
		return err == nil
	})
	return stateErr, runErr
}

// markPosted marks a run as posted, unless what was posted is outdated because more of the run could be saved meanwhile.
func (a *applies) markPosted(run *store.Run, posted result.PublicSummary) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if now, err := run.Summary(); err != nil || !reflect.DeepEqual(now, posted) {
		return err
	}
	return run.MarkPosted(time.Now())
}

// save replaces the file. It needs a.mu to be held.
func (a *applies) save() error {
	a.saved.Schema = 1
	err := store.SaveJSON(a.dir, appliedFile, a.saved)
	a.unsaved = err != nil
	return err
}
