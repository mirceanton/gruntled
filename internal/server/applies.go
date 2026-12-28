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
	"strings"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// appliedFile is in the state directory. It says what was applied last and what is left to do.
const appliedFile = run.AppliedFile

// applied is the content of appliedFile. Compare it with same.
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
	// ApplyDue means that a time of GRUNTLED_APPLY_SCHEDULE has passed since the last attempt began, so the newest commit is applied
	// even if nothing has changed.
	ApplyDue bool `json:"apply_due,omitempty"`
	// GaveUp means that some commit was given up since the last successful apply.
	GaveUp bool `json:"apply_gave_up,omitempty"`
	// Lost has the commits that may have lost a state since the last successful apply, with spaces between them. Attempts is only about
	// the newest commit.
	Lost string `json:"lost_state,omitempty"`
	// Drift is the drift check that has to be done, and Checked is what the last one found. An apply that starts forgets that.
	Drift   driftCheck  `json:"drift_check,omitzero"`
	Checked driftResult `json:"last_drift_check,omitzero"`
	// Left holds the locks that applies may have left when they were killed, until an apply succeeds. Nothing changes a slice that is
	// already in here.
	Left []terragrunt.LeftLocks `json:"left_locks,omitempty"`
}

func (k applied) same(other applied) bool { return reflect.DeepEqual(k, other) }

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
	// Began is when the newest one started.
	Began time.Time `json:"began,omitzero"`
	// Run is the run of this attempt, once it can have changed something: a hook can do that during the plan already. Applying means that
	// the apply itself may have started. gruntled unblock changes neither. So if the server is killed, the next one knows whose journal
	// has to prove that no state is lost, even if there is no block any more.
	Applying bool   `json:"applying,omitempty"`
	Run      string `json:"run,omitempty"`
	// Journaled means that this version of gruntled began the attempt, which sets Run before something can change. An older one didn't, so
	// then Run says nothing.
	Journaled bool `json:"journaled,omitempty"`
	// TooLong means that the attempt that is running has reached the time limit. So it isn't repeated, whatever happens while it ends.
	TooLong bool `json:"too_long,omitempty"`
	// Crashes is how many attempts were taken back because the server was killed and nothing was lost.
	Crashes int `json:"crashes,omitempty"`
	// GaveUp means that this commit isn't applied again. Only another one is, unless a schedule may repeat it. Why says for which
	// reason. It is empty if an older version of gruntled gave up.
	GaveUp bool      `json:"gave_up,omitempty"`
	Why    gaveUpFor `json:"gave_up_for,omitempty"`
	// Scheduled means that a schedule asked for this attempt, see applied.ApplyDue.
	Scheduled bool `json:"scheduled,omitempty"`
	// Blocked means that a run says that applies are blocked. The commit is applied once they aren't any more.
	Blocked bool `json:"blocked,omitempty"`
	// Outdated means that the branch had another commit since an attempt began. So once that has ended, all of this is forgotten.
	Outdated bool `json:"outdated,omitempty"`
	// Postponed means that it only waits because of GitHub or the server.
	Postponed bool `json:"postponed,omitempty"`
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
		k.Count--
		k.over()
		k.wantAgain(known)
	}
}

// over forgets what is only about an attempt that is running.
func (k *applyAttempts) over() {
	k.Running, k.Applying, k.Run, k.Journaled, k.TooLong = false, false, "", false, false
}

// tryNow ends the wait, unless the commit may be the reason for it.
func (k *applyAttempts) tryNow() {
	if k.Postponed {
		k.Postponed, k.waiting = false, waiting{}
	}
}

// wantAgain keeps what a schedule asked for if the attempt didn't do it.
func (k *applyAttempts) wantAgain(known *applied) {
	known.ApplyDue = known.ApplyDue || k.Scheduled
	k.Scheduled = false
}

// driftCheck is one that has to be done: because its time has come, or because the server doesn't know what was applied last.
type driftCheck struct {
	Pending bool `json:"pending"`
	Running bool `json:"running,omitempty"`
	// First means that a server does it instead of its first apply.
	First bool `json:"first,omitempty"`
	// DueSince is the time of GRUNTLED_DRIFT_SCHEDULE that it is for, if there is one.
	DueSince time.Time `json:"due_since,omitzero"`
	// AgainSince is the first time that has passed since the check that is running began.
	AgainSince time.Time `json:"again_since,omitzero"`
	// Commit is what the last attempt was about.
	Commit string `json:"commit,omitempty"`
	// Crashes is how many attempts never ended.
	Crashes int `json:"crashes,omitempty"`
	waiting
}

// afterApply returns what is left to check once an apply has started. The check instead of a first apply has no use any more.
func (d driftCheck) afterApply() driftCheck {
	return scheduledCheck(d.DueSince)
}

// scheduledCheck returns the check for a time of the schedule, or none if that is zero.
func scheduledCheck(at time.Time) driftCheck { return driftCheck{Pending: !at.IsZero(), DueSince: at} }

// stopped returns what is left to do after an attempt that found nothing out. At most one check waits, so what came due meanwhile
// is done with it.
func (d driftCheck) stopped() driftCheck {
	d.Running = false
	if d.DueSince.IsZero() {
		d.DueSince = d.AgainSince
	}
	d.AgainSince = time.Time{}
	return d
}

// unscheduled forgets what a schedule has asked for if it is turned off now.
func (k *applied) unscheduled(applies, checks bool) {
	if !applies {
		k.ApplyDue, k.Attempts.Scheduled = false, false
	}
	if !checks && k.Drift != (driftCheck{}) {
		k.Drift.Pending = k.Drift.First
		k.Drift.DueSince, k.Drift.AgainSince = time.Time{}, time.Time{}
		if !k.Drift.Pending {
			k.Drift = driftCheck{}
		}
	}
}

// driftResult is what a drift check found.
type driftResult struct {
	// Result is empty if nothing was checked since the last apply. notConverged has no run, and neither has a check during which the
	// server crashed too often.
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
	// checksDrift means that there is a schedule for drift checks.
	checksDrift bool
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

func newApplies(config config) *applies {
	return &applies{dir: config.stateDir, retry: config.retry, shortest: config.pollInterval,
		onPush: config.applyOnPush, onSchedule: config.applySchedule != nil, checksDrift: config.driftSchedule != nil, unread: errors.New("it wasn't read yet")}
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
	if err = json.Unmarshal(data, &saved); err == nil && (saved.Schema != 1 || !saved.valid()) {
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
	before := saved
	saved.unscheduled(a.onSchedule, a.checksDrift)
	// An older version of gruntled only said these about the attempts.
	saved.GaveUp = saved.GaveUp || saved.Attempts.GaveUp
	if saved.Attempts.stateMayBeLost() {
		saved.lose(saved.Attempts.Head)
	}
	// The reason may be gone by now.
	saved.Attempts.tryNow()
	a.saved, a.unread = saved, nil
	if !saved.Attempts.Running && !saved.Drift.Running {
		if !saved.same(before) {
			// If this fails, saveRest reports it and tries again.
			_ = a.save()
		}
		return nil, nil
	}
	if attempts := &a.saved.Attempts; attempts.Running {
		found := examine(*attempts)
		crashed = &found
		// Nobody knows how far it came.
		a.saved.partial(attempts.Began)
		if found.left != nil {
			a.saved.Left = append(slices.Clone(a.saved.Left), *found.left)
		}
		if attempts.Crashes++; found.lost {
			// This commit must not be applied again, not even after gruntled unblock.
			a.end(&a.saved, attempts, lostState)
		} else if attempts.TooLong {
			a.end(&a.saved, attempts, tooSlow)
		} else if attempts.Crashes < result.MaxAttempts {
			a.wait(&a.saved, attempts)
		} else {
			// The apply itself may be what kills the server.
			a.end(&a.saved, attempts, allAttempts)
		}
	}
	if drift := &a.saved.Drift; drift.Running {
		if drift.Crashes++; drift.Crashes < result.MaxAttempts {
			*drift = drift.stopped()
			drift.postpone(a.shortest)
		} else {
			a.saved.Checked = driftResult{Result: result.Incomplete, Commit: drift.Commit, At: now()}
			*drift = scheduledCheck(drift.AgainSince)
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

// partial records that something may have been applied by an attempt that began at some time. What a drift check has found or would
// find now says nothing any more.
func (k *applied) partial(began time.Time) {
	if !k.Partial {
		k.Partial, k.PartialSince = true, began
	}
	k.Drift, k.Checked = k.Drift.afterApply(), driftResult{}
}

// lose records that a commit may have lost a state.
func (k *applied) lose(head string) {
	if !slices.Contains(strings.Fields(k.Lost), head) {
		k.Lost = strings.TrimSpace(k.Lost + " " + head)
	}
}

// now returns a time that is the same after it was saved and read.
func now() time.Time { return time.Now().UTC().Round(0) }

// end ends an attempt that counts. why is empty if another one is worth it.
func (a *applies) end(known *applied, attempts *applyAttempts, why gaveUpFor) {
	attempts.over()
	attempts.Postponed = false
	if why == "" && attempts.Count >= a.retry.Attempts {
		why = allAttempts
	}
	attempts.GaveUp, attempts.Why, attempts.waiting = why != "", why, waiting{}
	if attempts.stateMayBeLost() {
		known.lose(attempts.Head)
		// Whatever has changed something may have done that before the apply itself began, such as a hook of the plan.
		known.partial(attempts.Began)
	}
	if attempts.GaveUp {
		// The next time of the schedule is soon enough. One that has passed since the attempt began still counts.
		known.GaveUp, attempts.Scheduled = true, false
		return
	}
	attempts.wantAgain(known)
	wait := a.retry.Wait(attempts.Count)
	attempts.waiting = waiting{Wait: wait, After: now().Add(wait)}
}

// wait makes an attempt that is running one that never was. The next one has to wait, but the commit isn't to blame.
func (a *applies) wait(known *applied, attempts *applyAttempts) {
	attempts.takeBack(known)
	attempts.Postponed = true
	attempts.postpone(a.shortest)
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

// confirms reports whether head has to be confirmed before see is called with it. GitHub can answer with an older commit for a while, and
// a single answer like that must not make the server forget anything.
func (a *applies) confirms(head, settings string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.forgets(head, settings)
}

// forgets is confirms for a caller that holds a.mu. The first commit counts too, because nothing before it is ever applied.
func (a *applies) forgets(head, settings string) bool {
	return a.applying() && a.saved.Commit == "" || !a.saved.at(head, settings).same(a.saved)
}

// at returns what is known once the branch is at head. If another commit comes again after that, it is a new push.
func (k applied) at(head, settings string) applied {
	switch other := k.Attempts.Head != head; {
	case k.Attempts.Running:
		k.Attempts.Outdated = k.Attempts.Outdated || other
	case other || k.Attempts.Outdated:
		// Lost keeps those that may have lost a state.
		k.Attempts = applyAttempts{}
		if k.unchanged(head, settings) && !k.Partial && k.Lost == "" {
			k.GaveUp = false
		}
	}
	if !k.of(head).repeatable() {
		k.ApplyDue = false
	}
	return k
}

// unchanged reports whether head is known to change no infrastructure files compared to the last successful apply.
func (k applied) unchanged(head, settings string) bool {
	return head == k.Commit || k.Unchanged == unchangedBranch{head, k.Commit, settings}
}

// see remembers the newest commit of the branch. If the server has never applied anything, that is where it starts: it takes
// the commit for applied, and checks for drift instead. first says so. After an error, it has to be called again. skipped means that a
// scheduled apply was due, but may not apply this commit.
func (a *applies) see(head, settings string, confirmed bool) (first, skipped bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !confirmed && a.forgets(head, settings) {
		// An attempt has started or ended since the caller asked. The next poll confirms it.
		return false, false, nil
	}
	a.head = head
	before := a.saved
	if before.Commit != "" || !a.applying() {
		if a.saved = before.at(head, settings); !a.saved.same(before) {
			// If this fails, saveRest reports it and tries again.
			_ = a.save()
		}
		return false, before.ApplyDue && !a.saved.ApplyDue, nil
	}
	a.saved = applied{Commit: head, ApplyDue: before.ApplyDue, Drift: driftCheck{Pending: true, First: true, DueSince: before.Drift.DueSince}, Left: before.Left}
	if err := a.save(); err != nil {
		// Without the file, the next server would start at a newer commit and never apply what is in between.
		a.saved = before
		return false, false, err
	}
	return true, false, nil
}

// applying reports whether this server applies anything.
func (a *applies) applying() bool { return a != nil && (a.onPush || a.onSchedule) }

// scheduleApply asks for an apply of the newest commit, even if it is the one that was applied last.
func (a *applies) scheduleApply() error {
	return a.update(func(known *applied) {
		known.ApplyDue = true
		known.Attempts.tryNow()
	})
}

// scheduleDrift asks for a drift check, unless one is waiting already. One that is running has begun before this time, so there has to be
// another.
func (a *applies) scheduleDrift(at time.Time) error {
	return a.update(func(known *applied) {
		since := &known.Drift.DueSince
		if known.Drift.Running {
			since = &known.Drift.AgainSince
		}
		known.Drift.Pending = true
		if since.IsZero() {
			*since = at.UTC()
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
	// Without a commit to start from, nothing is applied until that can be saved.
	return a.unread != nil || a.saved.GaveUp || a.saved.Commit == "" && a.unsaved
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

// checkCrashed returns when the last drift check was given up because the server crashed during each attempt, or nil if it wasn't. No run
// says so.
func (a *applies) checkCrashed() *time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	if found := a.saved.Checked; found.Result == result.Incomplete && found.Run == "" {
		return &found.At
	}
	return nil
}

// of returns the attempts to apply a commit. Those of another commit don't matter, so a newer one never waits for them.
func (k applied) of(head string) applyAttempts {
	if k.Attempts.Head == head {
		return k.Attempts
	}
	if slices.Contains(strings.Fields(k.Lost), head) {
		return applyAttempts{Head: head, GaveUp: true, Why: lostState}
	}
	return applyAttempts{Head: head}
}

// next says what to do about the newest commit of the branch. wanted means that it still has to be applied, and due that this
// can start now.
func (a *applies) next(settings string, blocked bool) (head string, wanted, due bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	known, head := a.saved, a.head
	if head == "" || known.Commit == "" {
		return head, false, false
	}
	attempts := known.of(head)
	// An attempt that can't be saved must not start. Each poll tries to save what is missing, and the first one that can goes on.
	due = attempts.due() && !a.unsaved
	scheduled := attempts.repeatable() && (known.ApplyDue || attempts.Running && attempts.Scheduled)
	changed := known.Partial || known.Lost != "" || !known.unchanged(head, settings)
	switch {
	case a.onPush && changed && !attempts.GaveUp:
		return head, true, due && (!attempts.Blocked || !blocked)
	case a.applying() && scheduled:
		// Nothing says on the commit that this one waits for the end of a block, because it may be applied already.
		return head, true, due && !blocked
	}
	return head, false, false
}

// update changes what is known. If it can't be saved, this server remembers it all the same.
func (a *applies) update(change func(*applied)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	before := a.saved
	change(&a.saved)
	if a.saved.same(before) && !a.unsaved {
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

// begin records that an attempt starts, and returns its number. After an error it must not start. That is also so if the branch has
// another commit by now, because the attempts for this one would replace what is known about that.
func (a *applies) begin(head string) (number int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if head != a.head {
		return 0, errOutdated
	}
	before := a.saved
	attempts := before.of(head)
	if attempts.GaveUp {
		attempts = applyAttempts{Head: head}
	}
	attempts.Began = now()
	attempts.over()
	attempts.Count, attempts.Running, attempts.Journaled, attempts.Blocked, attempts.Postponed = attempts.Count+1, true, true, false, false
	// Another time that passes from now on asks for another apply.
	attempts.Scheduled, a.saved.ApplyDue = before.ApplyDue, false
	a.saved.Attempts = attempts
	if err := a.save(); err != nil {
		a.saved = before
		return 0, reason.Wrap("GRUNTLED_STATE_DIR can't be written to, so no apply can start", err)
	}
	return attempts.Count, nil
}

var errOutdated = reason.New("there is a newer commit already")

// runs records that a run may change something from now on. After an error, it must not.
func (a *applies) runs(head, id string) error {
	return a.updateAttempts(head, func(_ *applied, attempts *applyAttempts) { attempts.Run = id })
}

// started records that something may be applied from now on. After an error, nothing may be.
func (a *applies) started(head string) error {
	return a.updateAttempts(head, func(known *applied, attempts *applyAttempts) {
		attempts.Applying = true
		known.partial(attempts.Began)
	})
}

// tooLong records that the attempt that is running has reached the time limit.
func (a *applies) tooLong(head string) error {
	return a.update(func(known *applied) {
		if attempts := &known.Attempts; attempts.Head == head && attempts.Running {
			attempts.TooLong = true
		}
	})
}

// cancel forgets the attempt that is running, for example because the server stops.
func (a *applies) cancel(head string) error {
	return a.updateAttempts(head, func(known *applied, attempts *applyAttempts) { attempts.takeBack(known) })
}

// postpone is cancel for an attempt that has to wait before it is repeated.
func (a *applies) postpone(head string) error {
	return a.updateAttempts(head, func(known *applied, attempts *applyAttempts) {
		a.wait(known, attempts)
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
		*known = applied{Commit: head, Run: id, ApplyDue: known.ApplyDue, Drift: known.Drift.afterApply()}
	})
}

// driftDue reports whether a drift check can start now.
func (a *applies) driftDue() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	// As for an apply, nothing starts that can't be saved.
	return a.saved.Drift.Pending && a.saved.Drift.due() && !a.unsaved
}

// beginDrift records that a drift check starts. After an error it must not.
func (a *applies) beginDrift(commit string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	before := a.saved
	a.saved.Drift.Running, a.saved.Drift.Commit = true, commit
	if err := a.save(); err != nil {
		a.saved = before
		return reason.Wrap(stateProblem, err)
	}
	return nil
}

// endDrift records what a drift check has found.
func (a *applies) endDrift(found driftResult) error {
	return a.update(func(known *applied) { known.Drift, known.Checked = scheduledCheck(known.Drift.AgainSince), found })
}

// repeatDrift records that a drift check found nothing out. If it was cancelled, it doesn't have to wait.
func (a *applies) repeatDrift(cancelled bool) error {
	return a.update(func(known *applied) {
		known.Drift = known.Drift.stopped()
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

// forgetSchedules is for a server that neither applies nor checks for drift. What was due would be done much later otherwise, once
// a schedule is set again. It changes nothing else, and says nothing about a file that it can't read.
func forgetSchedules(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, appliedFile))
	var known applied
	if err != nil || json.Unmarshal(data, &known) != nil || known.Schema != 1 || !known.valid() {
		return nil
	}
	before := known
	if known.unscheduled(false, false); known.same(before) {
		return nil
	}
	return store.SaveJSON(dir, appliedFile, known)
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
