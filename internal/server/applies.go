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
)

// appliedFile is in the state directory. It says what was applied last and what is left to do.
const appliedFile = run.AppliedFile

// applied is the content of appliedFile. All of its parts can be compared.
type applied struct {
	Schema int `json:"schema"`
	// Commit is what the last successful apply applied, or what the branch had when the server started for the first time. It is
	// empty if the server doesn't know either yet.
	Commit string `json:"commit"`
	// Run is the ID of that apply, or empty if there was none.
	Run string `json:"run,omitempty"`
	// Partial means that an apply has started since and didn't succeed. So Commit no longer says what is there, and the next commit
	// must be applied even if it changes nothing compared to it.
	Partial bool `json:"partial,omitempty"`
	// PartialSince is when the first of those applies started.
	PartialSince time.Time       `json:"partial_since,omitzero"`
	Unchanged    unchangedBranch `json:"unchanged,omitzero"`
	Attempts     applyAttempts   `json:"attempts,omitzero"`
	// Scheduled means that a time of GRUNTLED_APPLY_SCHEDULE has passed since the last attempt began, so the newest commit is applied
	// even if nothing has changed.
	Scheduled bool `json:"scheduled,omitempty"`
	// GaveUp means that some commit was given up since the last successful apply.
	GaveUp bool `json:"apply_gave_up,omitempty"`
	// Drift is the drift check that has to be done, and Checked is what the last one found. An apply that starts forgets that.
	Drift   driftCheck  `json:"drift_check,omitzero"`
	Checked driftResult `json:"last_drift_check,omitzero"`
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
	// Applying means that something may have been applied since the attempt began. gruntled unblock doesn't change it. So if the
	// server is killed, the next one knows that a state may be lost, even if there is no block any more.
	Applying bool `json:"applying,omitempty"`
	// GaveUp means that this commit isn't applied again. Only another one is, unless a schedule may repeat it. Why says for which
	// reason. It is empty if an older version of gruntled gave up.
	GaveUp bool      `json:"gave_up,omitempty"`
	Why    gaveUpFor `json:"gave_up_for,omitempty"`
	// Scheduled means that a schedule asked for this attempt, see applied.Scheduled.
	Scheduled bool `json:"scheduled,omitempty"`
	// Blocked means that a run says that applies are blocked. The commit is applied once they aren't any more.
	Blocked bool `json:"blocked,omitempty"`
	waiting
}

// gaveUpFor is why a commit isn't applied again.
type gaveUpFor string

const (
	// lostState means that a state of the commit may be lost.
	lostState gaveUpFor = "lost_state"
	// tooSlow means that the apply reached the time limit.
	tooSlow gaveUpFor = "time_limit"
	// allAttempts means that the last attempt failed.
	allAttempts gaveUpFor = "attempts"
	// afterwards means that every unit was applied, and something went wrong after that.
	afterwards gaveUpFor = "cleanup"
	// unusableCommit means that it can't be checked out.
	unusableCommit gaveUpFor = "checkout"
)

// stateMayBeLost reports whether a state of this commit may be lost. Nothing else decides that, and then nothing but another commit is
// applied. If nobody knows why it was given up, it may be lost.
func (k applyAttempts) stateMayBeLost() bool {
	return k.GaveUp && (k.Why == lostState || k.Why == "")
}

// repeatable reports whether a schedule may apply the commit, even if it was given up. After the time limit, another attempt would take
// as long, and create again whatever the last one was stopped at.
func (k applyAttempts) repeatable() bool {
	return !k.GaveUp || !k.stateMayBeLost() && k.Why != tooSlow
}

// takeBack makes an attempt that is running one that never was.
func (k *applyAttempts) takeBack(known *applied) {
	if k.Running {
		k.Count, k.Running, k.Applying = k.Count-1, false, false
		k.wantAgain(known)
	}
}

// wantAgain keeps what a schedule asked for if the attempt didn't do it.
func (k *applyAttempts) wantAgain(known *applied) {
	known.Scheduled = known.Scheduled || k.Scheduled
	k.Scheduled = false
}

// driftCheck is one that has to be done: because its time has come, or because the server doesn't know what was applied last.
type driftCheck struct {
	Pending bool `json:"pending"`
	Running bool `json:"running,omitempty"`
	// Scheduled is the time of GRUNTLED_DRIFT_SCHEDULE that it is for. It is zero for the check that a server does instead of its
	// first apply.
	Scheduled time.Time `json:"scheduled,omitzero"`
	// Crashes is how many attempts never ended.
	Crashes int `json:"crashes,omitempty"`
	waiting
}

// afterApply returns what is left to check once an apply has started. The check instead of a first apply has no use any more.
func (d driftCheck) afterApply() driftCheck {
	return driftCheck{Pending: d.Pending && !d.Scheduled.IsZero(), Scheduled: d.Scheduled}
}

// driftResult is what a drift check found.
type driftResult struct {
	// Result is empty if nothing was checked since the last apply. notConverged is the only one without a run.
	Result result.Completion `json:"result"`
	Commit string            `json:"commit"`
	Run    string            `json:"run,omitempty"`
	At     time.Time         `json:"at"`
	// Posted means that the issue on GitHub shows it.
	Posted bool `json:"posted,omitempty"`
}

// notConverged is the result if the last apply didn't succeed, because drift would be mixed up with what is missing of that apply.
const notConverged result.Completion = "not_converged"

// applies remembers what was applied, even after a restart. It is safe for concurrent use.
type applies struct {
	dir   string
	retry run.Retry
	// onPush means that new commits are applied, and onSchedule that a schedule can ask for an apply. If both are false, this only
	// remembers drift checks.
	onPush, onSchedule bool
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
	// runs are applies of which something couldn't be saved.
	runs []*store.Run
}

func newApplies(config config) *applies {
	return &applies{dir: config.stateDir, retry: config.retry, shortest: config.pollInterval,
		onPush: config.applyOnPush, onSchedule: config.applySchedule != nil, unread: errors.New("it wasn't read yet")}
}

// errDamaged means that appliedFile couldn't be used. The server goes on as if it had never applied anything.
var errDamaged = errors.New("the file is damaged or from another version of gruntled")

// load reads what an earlier server saved, unless that was done before. If the file is damaged, it is renamed and forgotten,
// and the error is errDamaged. After any other error, nothing is known and the next call tries again, unless there is a crashed
// commit. That is the one that an earlier server was applying when it stopped, and then the error only says that this couldn't be
// saved. mayBeLost reports whether anything says now that a state may be lost.
func (a *applies) load(mayBeLost func() bool) (crashed string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unread == nil {
		return "", nil
	}
	file := filepath.Join(a.dir, appliedFile)
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		a.unread = nil
		return "", nil
	}
	if err != nil {
		a.unread = err
		return "", err
	}
	var saved applied
	if err = json.Unmarshal(data, &saved); err == nil && (saved.Schema != 1 || !saved.valid()) {
		err = fmt.Errorf("it has schema %d and commit %q", saved.Schema, saved.Commit)
	}
	if err != nil {
		if renameErr := os.Rename(file, file+damagedSuffix); renameErr != nil {
			a.unread = errors.Join(err, renameErr)
			return "", a.unread
		}
		a.unread = nil
		return "", fmt.Errorf("%w: %w", errDamaged, err)
	}
	a.saved, a.unread = saved, nil
	if !saved.Attempts.Running && !saved.Drift.Running {
		return "", nil
	}
	if attempts := &a.saved.Attempts; attempts.Running {
		crashed = attempts.Head
		// Nobody knows how far it came.
		a.saved.partial()
		// If a state may be lost, this commit must not be applied again, not even after gruntled unblock. The operator can have
		// run that before this server started, so a missing block proves nothing.
		why := gaveUpFor("")
		if attempts.Applying || mayBeLost() {
			why = lostState
		}
		a.end(&a.saved, attempts, why)
	}
	if drift := &a.saved.Drift; drift.Running {
		drift.Running, drift.Crashes = false, drift.Crashes+1
		drift.Pending = drift.Crashes < result.MaxAttempts
		drift.postpone(a.shortest)
		if !drift.Pending {
			a.saved.Checked = driftResult{Result: result.Incomplete, Commit: a.saved.Commit, At: now()}
		}
	}
	return crashed, a.save()
}

// loaded reports whether load has worked, so that anything can be applied.
func (a *applies) loaded() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.unread == nil
}

// valid reports whether the parts fit together. A server that has only checked for drift knows no commit.
func (k *applied) valid() bool {
	return fullHash.MatchString(k.Commit) || k.Commit == "" && k.Run == "" && !k.Partial && k.Attempts == applyAttempts{}
}

// partial records that something may have been applied. What a drift check has found or would find now says nothing any more.
func (k *applied) partial() {
	if !k.Partial {
		k.Partial, k.PartialSince = true, now()
	}
	k.Drift, k.Checked = k.Drift.afterApply(), driftResult{}
}

// now returns a time that is the same after it was saved and read.
func now() time.Time { return time.Now().UTC().Round(0) }

// end ends an attempt that counts. why is empty if another one is worth it.
func (a *applies) end(known *applied, attempts *applyAttempts, why gaveUpFor) {
	attempts.Running, attempts.Applying = false, false
	if why == "" && attempts.Count >= a.retry.Attempts {
		why = allAttempts
	}
	attempts.GaveUp, attempts.Why, attempts.waiting = why != "", why, waiting{}
	if attempts.GaveUp {
		// The next time of the schedule is soon enough.
		known.GaveUp, known.Scheduled, attempts.Scheduled = true, false, false
		return
	}
	attempts.wantAgain(known)
	wait := a.retry.Wait(attempts.Count)
	attempts.waiting = waiting{Wait: wait, After: now().Add(wait)}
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
	if a.saved.Commit != "" || !a.applying() {
		return false, nil
	}
	before := a.saved
	a.saved = applied{Commit: head, Drift: driftCheck{Pending: true, Scheduled: before.Drift.Scheduled}}
	if err := a.save(); err != nil {
		// Without the file, the next server would start at a newer commit and never apply what is in between.
		a.saved = before
		return false, err
	}
	return true, nil
}

// applying reports whether this server applies anything.
func (a *applies) applying() bool { return a != nil && (a.onPush || a.onSchedule) }

// schedule asks for an apply of the newest commit, even if it is the one that was applied last. asked is false if nothing but
// another commit may be applied.
func (a *applies) schedule() (asked bool, err error) {
	err = a.update(func(known *applied) {
		asked = known.of(a.head).repeatable()
		known.Scheduled = known.Scheduled || asked
	})
	return asked, err
}

// scheduleDrift asks for a drift check, unless one is waiting already.
func (a *applies) scheduleDrift(at time.Time) error {
	return a.update(func(known *applied) {
		if !known.Drift.Pending {
			known.Drift = driftCheck{Pending: true}
		}
		if known.Drift.Scheduled.IsZero() {
			known.Drift.Scheduled = at.UTC()
		}
	})
}

// toCheck returns the commit that a drift check is about. If this server applies nothing, it can't know what somebody else has
// applied, so it takes the newest commit. converged is false if the last apply didn't succeed.
func (a *applies) toCheck() (commit string, converged bool) {
	known, head := a.about()
	if a.applying() {
		return known.Commit, !known.Partial
	}
	return head, !known.Partial
}

// gaveUp reports whether a commit was given up since the last successful apply, or if nobody knows.
func (a *applies) gaveUp() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.unread != nil || a.saved.GaveUp || a.saved.Attempts.GaveUp
}

// driftState returns one of driftStates.
func (a *applies) driftState() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.unread != nil || a.saved.Attempts.Applying:
		return driftUnknown
	case a.saved.Partial:
		// Whatever a check found was before that apply.
		return string(notConverged)
	case a.saved.Checked.Result == "":
		return driftUnknown
	}
	return string(a.saved.Checked.Result)
}

// notConverged returns when the first apply started that didn't succeed since the last one that did. It returns nil if there was none,
// or if one is running.
func (a *applies) notConverged() *time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	// An older version of gruntled didn't save the time. Then the runs have to say it.
	if !a.saved.Partial || a.saved.Attempts.Applying || a.saved.PartialSince.IsZero() {
		return nil
	}
	since := a.saved.PartialSince
	return &since
}

// of returns the attempts to apply a commit. Those of another commit don't matter, so a newer one never waits for them.
func (k applied) of(head string) applyAttempts {
	if k.Attempts.Head == head {
		return k.Attempts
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
	attempts := known.of(head)
	scheduled := attempts.repeatable() && (known.Scheduled || attempts.Running && attempts.Scheduled)
	changed := known.Partial || head != known.Commit && known.Unchanged != unchangedBranch{head, known.Commit, settings}
	switch {
	case a.onPush && changed && !attempts.GaveUp:
		return head, true, attempts.due() && (!attempts.Blocked || !blocked)
	case a.applying() && scheduled:
		// Nothing says on the commit that this one waits for the end of a block, because it may be applied already.
		return head, true, attempts.due() && !blocked
	}
	return head, false, false
}

// update changes what is known. If it can't be saved, this server remembers it all the same.
func (a *applies) update(change func(*applied)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	before := a.saved
	change(&a.saved)
	if a.saved == before && !a.unsaved {
		return nil
	}
	return a.save()
}

// updateAttempts is update for the attempts to apply a commit.
func (a *applies) updateAttempts(head string, change func(*applied, *applyAttempts)) error {
	return a.update(func(known *applied) {
		attempts := known.of(head)
		change(known, &attempts)
		known.Attempts = attempts
	})
}

// begin records that an attempt starts, and returns its number. After an error it must not start.
func (a *applies) begin(head string) (number int, err error) {
	err = a.updateAttempts(head, func(known *applied, attempts *applyAttempts) {
		if attempts.GaveUp {
			*attempts = applyAttempts{Head: head}
		}
		// Another time that passes from now on asks for another apply.
		attempts.Scheduled, known.Scheduled = known.Scheduled, false
		attempts.Count, attempts.Running, attempts.Applying, attempts.Blocked = attempts.Count+1, true, false, false
		number = attempts.Count
	})
	if err != nil {
		_ = a.cancel(head)
	}
	return number, err
}

// started records that something may be applied from now on. After an error, nothing may be.
func (a *applies) started(head string) error {
	return a.updateAttempts(head, func(known *applied, attempts *applyAttempts) {
		attempts.Applying = true
		known.partial()
	})
}

// cancel forgets the attempt that is running, for example because the server stops.
func (a *applies) cancel(head string) error {
	return a.updateAttempts(head, func(known *applied, attempts *applyAttempts) { attempts.takeBack(known) })
}

// postpone is cancel for an attempt that has to wait before it is repeated.
func (a *applies) postpone(head string) error {
	return a.updateAttempts(head, func(known *applied, attempts *applyAttempts) {
		attempts.takeBack(known)
		attempts.postpone(a.shortest)
	})
}

// fail records that an attempt failed. why says why the commit must not be tried again, or is empty if it can be.
func (a *applies) fail(head string, why gaveUpFor) error {
	return a.updateAttempts(head, func(known *applied, attempts *applyAttempts) { a.end(known, attempts, why) })
}

// block records that a run says that applies are blocked. That isn't an attempt.
func (a *applies) block(head string) error {
	return a.updateAttempts(head, func(known *applied, attempts *applyAttempts) {
		attempts.takeBack(known)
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
		// The branch is what was applied last again, and nothing is missing.
		known.GaveUp = false
	})
}

// succeed records what was applied. What a schedule has asked for since the attempt began is still to be done.
func (a *applies) succeed(head, id string) error {
	return a.update(func(known *applied) {
		*known = applied{Commit: head, Run: id, Scheduled: known.Scheduled, Drift: known.Drift.afterApply()}
	})
}

// beginDrift records that a drift check starts.
func (a *applies) beginDrift() error {
	return a.update(func(known *applied) { known.Drift.Running = true })
}

// endDrift records what a drift check has found.
func (a *applies) endDrift(found driftResult) error {
	return a.update(func(known *applied) { known.Drift, known.Checked = driftCheck{}, found })
}

// repeatDrift records that a drift check found nothing out. If it was cancelled, it doesn't have to wait.
func (a *applies) repeatDrift(cancelled bool) error {
	return a.update(func(known *applied) {
		known.Drift.Running = false
		if !cancelled {
			known.Drift.postpone(a.shortest)
		}
	})
}

// driftPosted records that the issue on GitHub shows a result, unless there is another one by now.
func (a *applies) driftPosted(shown driftResult) error {
	return a.update(func(known *applied) {
		if known.Checked == shown {
			known.Checked.Posted = true
		}
	})
}

// keep remembers an apply of which something couldn't be saved.
func (a *applies) keep(run *store.Run) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runs = append(a.runs, run)
}

// saveRest tries again to save whatever couldn't be saved. stateErr is about what a restart would forget, and runErr about the
// results of applies.
func (a *applies) saveRest() (stateErr, runErr error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unsaved {
		stateErr = a.save()
	}
	a.runs = slices.DeleteFunc(a.runs, func(run *store.Run) bool {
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
