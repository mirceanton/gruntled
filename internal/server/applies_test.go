package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/cron"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// tries says why commits were given up, how often they failed since, and which of them have to wait before they are tried again.
type tries struct {
	gaveUp   map[string]gaveUpFor
	failures map[string]int
	waits    map[string]wait
}

// wait is why a commit has to wait. A restart and a scheduled time end the wait for the server, because the reason can be gone.
type wait string

const (
	forCommit wait = "commit"
	forServer wait = "server"
)

func noTries() tries { return tries{map[string]gaveUpFor{}, map[string]int{}, map[string]wait{}} }

// only forgets every commit but one. If main has that one, any other that comes again is a new push.
func (k tries) only(head string) {
	maps.DeleteFunc(k.gaveUp, func(commit string, _ gaveUpFor) bool { return commit != head })
	maps.DeleteFunc(k.failures, func(commit string, _ int) bool { return commit != head })
	maps.DeleteFunc(k.waits, func(commit string, _ wait) bool { return commit != head })
}

func (k tries) forget(commit string) {
	delete(k.gaveUp, commit)
	delete(k.failures, commit)
	delete(k.waits, commit)
}

func (k tries) serverIsBack() {
	maps.DeleteFunc(k.waits, func(_ string, why wait) bool { return why == forServer })
}

// world is what really happened to main and to the infrastructure. The rules are about this, not about what the server remembers.
type world struct {
	onPush, onSchedule bool
	// begun means that the server has a commit to start from. head is the newest commit of main, and done what the last successful apply
	// applied.
	begun      bool
	head, done string
	// touched means that something may have been applied since then, and lost has the commits that may have lost a state since.
	touched bool
	lost    []string
	// locks has the runs since then that left a lock when they were killed.
	locks []string
	// due means that a scheduled time has passed, and that nothing was applied or given up for it yet.
	due, blocked bool
	// alarm means that a commit was given up, and that something has been missing ever since.
	alarm bool
	// running is the commit that is being applied. left means that main had another one meanwhile, and toldLeft that the server knows.
	running        string
	left, toldLeft bool
	// pushed forgets a commit once main has another one, and told only once GitHub has told the server about that. If the server doesn't
	// find out about a push, it may treat the commit either way.
	pushed, told tries
	// journal is what the last apply has left, whoever asks.
	journal crash
	// full means that nothing can be saved. forgot means that a server ended meanwhile, so the next one knows less.
	full, forgot bool
}

// The first and the last have the same infrastructure files.
var (
	worldCommits = []string{strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)}
	worldFiles   = map[string]int{worldCommits[0]: 0, worldCommits[1]: 1, worldCommits[2]: 2, worldCommits[3]: 0}
)

// missing reports whether the infrastructure isn't what main says, or whether nobody knows.
func (w *world) missing() bool {
	return w.touched || len(w.lost) > 0 || worldFiles[w.head] != worldFiles[w.done]
}

// mayRepeat reports whether a schedule may apply a commit that was given up.
func mayRepeat(why gaveUpFor) bool { return why != tooSlow && why != lostState }

// said is what the server says right after a poll. wanted means that it is going to apply the newest commit, due that this can start now,
// and alarm that the metric says that a commit was given up.
type said struct {
	wanted, due, alarm bool
	drift              string
	locks              []string
}

// broken returns a rule that the server breaks right after a poll that found the newest commit.
func (w *world) broken(says said) string {
	for _, id := range w.locks {
		if !slices.Contains(says.locks, id) {
			return "a lock that a killed apply left is forgotten"
		}
	}
	if says.drift == string(result.Clean) && (w.touched || len(w.lost) > 0) {
		return "drift is clean, although units may not be applied"
	}
	if w.running != "" {
		// What comes next depends on how the attempt ends.
		return ""
	}
	wanted, alarm := says.wanted, says.alarm
	lost := slices.Contains(w.lost, w.head)
	known, wasGivenUp := w.told.gaveUp[w.head]
	refused, isGivenUp := w.pushed.gaveUp[w.head]
	switch {
	case wanted && lost:
		return "a commit that may have lost a state is applied again"
	case !alarm && len(w.lost) > 0:
		return "nothing says that a state may be lost"
	case w.forgot && !wanted && !alarm && w.missing() && (w.onPush || w.due):
		return "a commit isn't applied after something was forgotten, and nothing says so"
	case w.forgot:
		// It may do more than necessary.
		return ""
	case says.due && w.told.waits[w.head] != "":
		return "a commit doesn't wait"
	case wanted && !says.due && w.told.waits[w.head] == "" && !w.blocked && !w.full:
		return "a commit waits for nothing"
	case wanted && isGivenUp && (!w.due || !mayRepeat(refused)):
		return "a commit that was given up is applied again, although nobody asked for that"
	case wanted && !w.due && (!w.onPush || !w.missing() && w.head == w.done):
		return "a commit is applied, although nobody asked for that"
	case !wanted && w.due && !lost && (!wasGivenUp || mayRepeat(known)):
		return "a scheduled time doesn't apply what is allowed"
	case !wanted && w.onPush && w.missing() && !lost && !wasGivenUp:
		return "a commit that was pushed isn't applied"
	case !alarm && w.alarm:
		return "nothing says that the commit was given up"
	case alarm && !w.missing() && !wasGivenUp && !wanted && (w.onPush || w.head == w.done):
		return "the metric says that something is missing, although nothing is"
	}
	return ""
}

// Whatever happens, main is applied, or a metric says that something is wrong. This goes through many sequences of pushes, scheduled times,
// results, stops, crashes, outdated answers from GitHub, and times at which git can't fetch or nothing can be saved.
func TestEveryCommitIsAppliedOrReported(t *testing.T) {
	daily, err := cron.Parse("0 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]config{
		"push":              {applyOnPush: true},
		"schedule":          {applySchedule: daily},
		"push and schedule": {applyOnPush: true, applySchedule: daily},
	} {
		c.pollInterval, c.retry = time.Minute, run.Retry{Attempts: 2, First: time.Minute, Longest: time.Minute}
		t.Run(name, func(t *testing.T) {
			// Each step is saved, so more would take minutes.
			for part := range uint64(4) {
				t.Run(fmt.Sprint(part), func(t *testing.T) {
					t.Parallel()
					for seed := range uint64(80) {
						c := c
						c.stateDir = t.TempDir()
						if steps, broken := goThrough(t, c, rand.New(rand.NewPCG(part, seed))); broken != "" {
							t.Errorf("seed %d: %s after %s", seed, broken, strings.Join(steps, ", "))
						}
					}
				})
			}
		})
	}
}

func goThrough(t *testing.T, c config, random *rand.Rand) (steps []string, broken string) {
	t.Helper()
	w := world{onPush: c.applyOnPush, onSchedule: c.applySchedule != nil, head: worldCommits[0], done: worldCommits[0], pushed: noTries(), told: noTries()}
	step := func(format string, args ...any) { steps = append(steps, fmt.Sprintf(format, args...)) }
	// save is for everything that is saved if possible, and mustSave for what nothing may start without. They return whether that worked.
	save := func(err error) bool {
		t.Helper()
		if err != nil && !w.full {
			t.Fatal(err)
		}
		return err == nil
	}
	mustSave := func(err error) bool {
		t.Helper()
		if err == nil && w.full {
			broken = "something starts that isn't saved"
		}
		return save(err)
	}
	var a *applies
	// No file system has such a directory.
	full := func(is bool) {
		if w.full = is; is {
			a.dir = c.stateDir + "/missing\x00"
		} else {
			a.dir = c.stateDir
		}
	}
	restart := func() (crashed bool) {
		t.Helper()
		forgets := a != nil && a.unsaved
		a = newApplies(c)
		found, err := a.load(func(attempts applyAttempts) crash {
			left := w.journal
			left.attempts = attempts
			return left
		})
		if err != nil {
			t.Fatal(err)
		}
		full(w.full)
		w.told.serverIsBack()
		if forgets {
			w.forgot, w.due = true, a.saved.ApplyDue
		}
		return found != nil
	}
	push := func() {
		if next := worldCommits[random.IntN(len(worldCommits))]; next != w.head {
			w.head = next
			w.pushed.only(next)
			w.left = w.left || next != w.running
			step("push %.1s", next)
		}
	}
	schedule := func(when string) {
		if w.onSchedule {
			save(a.scheduleApply())
			w.due = true
			w.told.serverIsBack()
			step("%s", when)
		}
	}
	// poll does what the server does.
	poll := func() {
		stateErr, _ := a.saveRest()
		save(stateErr)
		answer := w.head
		if len(steps) > 0 && random.IntN(6) == 0 {
			answer = worldCommits[random.IntN(len(worldCommits))]
			step("answer %.1s", answer)
		}
		found, confirmed := answer, false
		if a.confirms(found, "") {
			if random.IntN(5) == 0 {
				step("git is down")
				return
			}
			found, confirmed = w.head, true
		}
		_, _, err := a.see(found, "", confirmed)
		save(err)
		if a.saved.Commit == "" {
			// Nothing can be applied until that can be saved, and the metric says so.
			if !a.gaveUp() && err != nil {
				broken = "nothing says that the server can't begin"
			}
			return
		}
		if !w.begun {
			w.begun, w.done = true, w.head
			if a.saved.Commit != w.head {
				broken = "the server begins at a commit that isn't the newest"
			}
		}
		if found != w.head {
			return
		}
		w.toldLeft = w.toldLeft || w.head != w.running
		if w.running == "" {
			// An attempt that is running can still be the last one of its commit.
			w.told.only(w.head)
			w.alarm = w.alarm && w.missing()
		}
		if why, gaveUp := w.told.gaveUp[w.head]; slices.Contains(w.lost, w.head) || gaveUp && !mayRepeat(why) {
			// Another commit has to come first, and the next time of the schedule applies that.
			w.due = false
		}
		says := said{alarm: a.gaveUp(), drift: a.driftState()}
		_, says.wanted, says.due = a.next("", w.blocked)
		known, _ := a.about()
		for _, left := range known.Left {
			says.locks = append(says.locks, left.RunID)
		}
		if broken == "" {
			broken = w.broken(says)
		}
	}
	restart()
	poll()
	for n := range 30 {
		switch random.IntN(9) {
		case 0, 1:
			push()
		case 2:
			schedule("due")
		case 3:
			restart()
			step("restart")
		case 4:
			w.blocked = false
			step("unblock")
		case 5:
			if commit, converged := a.toCheck(); commit == "" {
				if w.begun {
					t.Fatal("nobody knows what was applied")
				}
			} else if converged {
				if mustSave(a.beginDrift(commit)) {
					save(a.endDrift(driftResult{Result: result.Clean, Commit: commit}))
				}
			} else {
				save(a.endDrift(driftResult{Result: notConverged, Commit: commit}))
			}
			step("drift check")
		case 6:
			if !w.full && random.IntN(3) == 0 {
				full(true)
				step("full")
			}
		case 7:
			full(false)
			step("space")
		}
		poll()
		if broken != "" {
			return steps, broken
		}
		head, wanted, due := a.next("", w.blocked)
		if wanted && !due && !a.unsaved && random.IntN(4) != 0 {
			// Enough time passes.
			delete(w.told.waits, head)
			save(a.update(func(known *applied) { known.Attempts.After = time.Time{} }))
			step("later")
			_, _, due = a.next("", w.blocked)
		}
		if !due || random.IntN(4) == 0 {
			continue
		}
		wasDue := w.due
		if _, err := a.begin(head); !mustSave(err) {
			step("can't begin")
			continue
		}
		if head != w.head || random.IntN(8) == 0 {
			// The fetch finds that out, or fails.
			save(a.postpone(head))
			for _, known := range []tries{w.pushed, w.told} {
				if _, gaveUp := known.gaveUp[head]; gaveUp {
					// A new series of attempts has begun.
					known.forget(head)
				}
			}
			w.told.waits[head] = forServer
			step("not fetched")
			continue
		}
		if worldFiles[head] == worldFiles[w.done] && !w.touched && !wasDue && len(w.lost) == 0 && !w.forgot {
			save(a.skip(head, ""))
			w.pushed.forget(head)
			w.told.forget(head)
			step("skip")
			continue
		}
		if w.blocked {
			save(a.block(head))
			w.told.waits[head] = forCommit
			step("blocked")
			continue
		}
		if _, gaveUp := w.told.gaveUp[head]; gaveUp {
			w.pushed.forget(head)
			w.told.forget(head)
		}
		w.left, w.toldLeft = false, false
		// The time is used up, unless the attempt has to be repeated.
		w.due = false
		meanwhile := func() {
			// The server goes on polling during an attempt.
			w.running, w.left, w.toldLeft = head, false, false
			for range random.IntN(4) {
				switch random.IntN(4) {
				case 0:
					push()
				case 1:
					poll()
					step("poll")
				case 2:
					schedule("due meanwhile")
				case 3:
					if random.IntN(4) == 0 {
						full(true)
						step("full meanwhile")
					}
				}
			}
			w.running = ""
		}
		// over is for the end of each attempt. If main had another commit meanwhile, this one is new when it comes again.
		over := func() {
			if w.left {
				w.pushed.forget(head)
			}
			if w.toldLeft {
				w.told.forget(head)
			}
		}
		// end is about an attempt that failed, and takeBack about one that doesn't count.
		end := func(why gaveUpFor) {
			for _, known := range []tries{w.pushed, w.told} {
				if known.failures[head]++; why != "" {
					known.gaveUp[head] = why
				} else if known.failures[head] >= c.retry.Attempts {
					known.gaveUp[head] = allAttempts
				}
			}
			if _, gaveUp := w.told.gaveUp[head]; gaveUp {
				w.alarm = true
				delete(w.told.waits, head)
			} else {
				w.due = w.due || wasDue
				w.told.waits[head] = forCommit
			}
			over()
		}
		takeBack := func(waits bool) {
			w.due = w.due || wasDue
			if waits {
				w.told.waits[head] = forServer
			}
			over()
		}
		lose := func() {
			w.journal = crash{lost: true}
			w.lost, w.touched = append(w.lost, head), true
			end(lostState)
		}
		// run goes on until some point. If it can't save how far it is, nothing more happens, and that is a failure like any other.
		id := fmt.Sprintf("run %d", n)
		run := func(applying bool) bool {
			w.journal = crash{}
			fill := func(when string) {
				if random.IntN(12) == 0 {
					full(true)
					step("full before the %s", when)
				}
			}
			fill("plan")
			ok := mustSave(a.runs(head, id))
			if ok && applying {
				fill("apply")
				ok = mustSave(a.started(head))
				// If that failed, nothing was applied, but the server may treat it as if something was.
				w.touched = true
			}
			if !ok {
				save(a.fail(head, ""))
				end("")
				step("can't start")
			}
			return ok
		}
		crashes := func() {
			t.Helper()
			if !restart() {
				t.Fatal("the crash wasn't noticed")
			}
			w.touched = true
		}
		applying := random.IntN(2) == 0
		kind := random.IntN(13)
		if !run(applying || kind < 4) {
			continue
		}
		if meanwhile(); broken != "" {
			return steps, broken
		}
		switch kind {
		case 0, 1:
			ok := save(a.succeed(head, id))
			w.done, w.touched, w.lost, w.locks, w.alarm, w.pushed, w.told = head, false, nil, nil, false, noTries(), noTries()
			w.forgot = w.forgot && !ok
			step("applied")
		case 2:
			save(a.fail(head, ""))
			end("")
			step("failed")
		case 3:
			// Every state is saved, but not every lock is gone.
			w.journal = crash{left: &terragrunt.LeftLocks{RunID: id}}
			w.locks = append(w.locks, id)
			crashes()
			takeBack(true)
			step("killed with a lock")
		case 4:
			save(a.postpone(head))
			takeBack(true)
			step("postponed")
		case 5, 6:
			why := []gaveUpFor{tooSlow, unusableCommit}[random.IntN(2)]
			save(a.fail(head, why))
			end(why)
			step("%s", why)
		case 7:
			crashes()
			takeBack(true)
			step("killed, and nothing is lost")
		case 8:
			w.journal = crash{lost: true}
			crashes()
			lose()
			w.blocked = random.IntN(2) == 0
			step("killed, and a state may be lost")
		case 9:
			save(a.fail(head, lostState))
			lose()
			w.blocked = true
			step("lost a state")
		case 10:
			// The server stops and has to interrupt it.
			save(a.cancel(head))
			takeBack(false)
			restart()
			step("interrupted")
		case 11:
			save(a.fail(head, lostState))
			lose()
			restart()
			step("interrupted with hidden hooks")
		case 12:
			// The time limit is on disk, unless there was no space for that. Then the next server can't know about it.
			ok := save(a.tooLong(head))
			crashes()
			if ok {
				end(tooSlow)
			} else {
				takeBack(true)
			}
			step("killed after the time limit, which is saved: %t", ok)
		}
	}
	return steps, broken
}

// Without the file, nobody would know that the server can't even start with the newest commit.
func TestFirstStartThatCannotBeSaved(t *testing.T) {
	a := newApplies(config{stateDir: t.TempDir(), applyOnPush: true})
	if _, err := a.load(unharmed); err != nil {
		t.Fatal(err)
	}
	if a.gaveUp() {
		t.Error("something is wrong before the first poll")
	}
	good := a.dir
	// No file system has such a directory, so nothing can be saved.
	a.dir = good + "/missing\x00"
	if _, _, err := a.see(strings.Repeat("a", 40), "", true); err == nil || !a.gaveUp() {
		t.Errorf("got %v, and no metric shows it", err)
	}
	a.dir = good
	if first, _, err := a.see(strings.Repeat("a", 40), "", true); err != nil || !first || a.gaveUp() {
		t.Errorf("got %t, %v", first, err)
	}
}

// unharmed says that an apply that was killed has left nothing.
func unharmed(attempts applyAttempts) crash { return crash{attempts: attempts} }

// loaded returns what a server that starts knows about its state directory.
func loaded(t *testing.T, c config) *applies {
	t.Helper()
	a := newApplies(c)
	if _, err := a.load(unharmed); err != nil {
		t.Fatal(err)
	}
	return a
}

func seeing(t *testing.T, a *applies, head string) {
	t.Helper()
	if _, _, err := a.see(head, "", true); err != nil {
		t.Fatal(err)
	}
}

func isDue(a *applies) bool {
	_, _, due := a.next("", false)
	return due
}

// The reason for a wait can be gone when a server starts or a scheduled time comes. A commit that failed still has to wait.
func TestWaitsThatEndEarly(t *testing.T) {
	for _, failed := range []bool{false, true} {
		c := config{stateDir: t.TempDir(), pollInterval: time.Hour, applyOnPush: true, applySchedule: &cron.Schedule{},
			retry: run.Retry{Attempts: 3, First: time.Hour, Longest: time.Hour}}
		a := loaded(t, c)
		seeing(t, a, worldCommits[0])
		seeing(t, a, worldCommits[1])
		attempt := func() {
			t.Helper()
			_, err := a.begin(worldCommits[1])
			if err == nil && failed {
				err = a.fail(worldCommits[1], "")
			} else if err == nil {
				err = a.postpone(worldCommits[1])
			}
			if err != nil || isDue(a) {
				t.Errorf("failed: %t, got error %v, due: %t", failed, err, isDue(a))
			}
		}
		attempt()
		a = loaded(t, c)
		seeing(t, a, worldCommits[1])
		if isDue(a) == failed {
			t.Errorf("failed: %t, due after a restart: %t", failed, isDue(a))
		}
		attempt()
		if err := a.scheduleApply(); err != nil || isDue(a) == failed {
			t.Errorf("failed: %t, due at a scheduled time: %t, %v", failed, isDue(a), err)
		}
	}
}

// Nothing starts until the state directory works, and then it starts at once.
func TestApplyThatCannotBeSaved(t *testing.T) {
	c := config{stateDir: t.TempDir(), pollInterval: time.Hour, applyOnPush: true}
	a := loaded(t, c)
	seeing(t, a, worldCommits[0])
	seeing(t, a, worldCommits[1])
	// Nothing can replace a directory that has something in it.
	file := filepath.Join(c.stateDir, appliedFile)
	if err := errors.Join(os.Remove(file), os.MkdirAll(filepath.Join(file, "in-the-way"), 0o700)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.begin(worldCommits[1]); err == nil || isDue(a) {
		t.Errorf("got error %v, due: %t", err, isDue(a))
	}
	if err, _ := a.saveRest(); err == nil || isDue(a) {
		t.Errorf("got error %v, due: %t", err, isDue(a))
	}
	if err := os.RemoveAll(file); err != nil {
		t.Fatal(err)
	}
	if err, _ := a.saveRest(); err != nil || !isDue(a) {
		t.Errorf("got error %v, due: %t", err, isDue(a))
	}
	if number, err := a.begin(worldCommits[1]); number != 1 || err != nil {
		t.Errorf("got attempt %d, %v", number, err)
	}
}

// An earlier version only said it about the attempts. Then the metric has to say it too, and the commit is new when it comes again.
func TestGivenUpInAnOlderFile(t *testing.T) {
	c := config{stateDir: t.TempDir(), applyOnPush: true}
	content := fmt.Sprintf(`{"schema": 1, "commit": %q, "attempts": {"head": %q, "count": 1, "gave_up": true, "gave_up_for": "time_limit"}}`, worldCommits[0], worldCommits[1])
	if err := os.WriteFile(filepath.Join(c.stateDir, appliedFile), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	a := loaded(t, c)
	seeing(t, a, worldCommits[1])
	if !a.gaveUp() || isDue(a) {
		t.Errorf("gave up: %t, due: %t", a.gaveUp(), isDue(a))
	}
	seeing(t, a, worldCommits[2])
	seeing(t, a, worldCommits[1])
	if !isDue(a) {
		t.Error("the commit isn't applied when it comes again")
	}
}

// Attempts can begin and end while a poll waits for GitHub.
func TestAnswerDuringAnAttempt(t *testing.T) {
	a := loaded(t, config{stateDir: t.TempDir(), applyOnPush: true})
	seeing(t, a, worldCommits[0])
	seeing(t, a, worldCommits[1])
	if a.confirms(worldCommits[0], "") {
		t.Error("an answer has to be confirmed although nothing can be forgotten")
	}
	if _, err := a.begin(worldCommits[1]); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.see(worldCommits[0], "", false); err != nil {
		t.Fatal(err)
	}
	if _, head := a.about(); head != worldCommits[1] {
		t.Errorf("an answer that wasn't confirmed counts: %s", head)
	}
	if err := a.fail(worldCommits[1], tooSlow); err != nil {
		t.Fatal(err)
	}
	// This one was queued before, and is outdated by now.
	if _, err := a.begin(worldCommits[2]); err == nil {
		t.Error("an attempt for another commit began")
	}
	if known, _ := a.about(); !known.of(worldCommits[1]).GaveUp {
		t.Errorf("got %+v", known)
	}
}

// A commit can be pushed again while it is still being applied. That is new too, even if the server was killed meanwhile.
func TestPushedAgainDuringAnAttempt(t *testing.T) {
	for _, killed := range []bool{false, true} {
		for _, again := range []bool{false, true} {
			c := config{stateDir: t.TempDir(), pollInterval: time.Minute, applyOnPush: true, retry: run.Retry{Attempts: 1, First: time.Minute, Longest: time.Minute}}
			a := loaded(t, c)
			seeing(t, a, worldCommits[0])
			seeing(t, a, worldCommits[1])
			if _, err := a.begin(worldCommits[1]); err != nil {
				t.Fatal(err)
			}
			if again {
				seeing(t, a, worldCommits[2])
			}
			seeing(t, a, worldCommits[1])
			if killed {
				a = newApplies(c)
				if crashed, err := a.load(unharmed); err != nil || crashed == nil || crashed.attempts.Head != worldCommits[1] {
					t.Fatalf("got %+v, %v", crashed, err)
				}
			} else if err := a.fail(worldCommits[1], tooSlow); err != nil {
				t.Fatal(err)
			}
			seeing(t, a, worldCommits[1])
			if isDue(a) != again {
				t.Errorf("killed: %t, pushed again: %t, applied again: %t", killed, again, isDue(a))
			}
		}
	}
}

// Each question takes a git command, and a poll counts as failed without an answer. So there is one only if something would be forgotten.
func TestWhatNeedsConfirmation(t *testing.T) {
	a := loaded(t, config{stateDir: t.TempDir(), applyOnPush: true, retry: run.Retry{Attempts: 2}})
	first, second, third := worldCommits[0], worldCommits[1], worldCommits[2]
	expect := func(when, head string, want bool) {
		t.Helper()
		if got := a.confirms(head, ""); got != want {
			t.Errorf("%s: got %t, want %t", when, got, want)
		}
	}
	expect("at the first start", first, true)
	seeing(t, a, first)
	expect("without attempts", second, false)
	seeing(t, a, second)
	if _, err := a.begin(second); err != nil {
		t.Fatal(err)
	}
	expect("while the same commit is applied", second, false)
	expect("once there is a newer one", third, true)
	seeing(t, a, third)
	expect("when the server knows about the newer one", third, false)
	if err := a.fail(second, ""); err != nil {
		t.Fatal(err)
	}
	expect("after the end of the outdated attempt", third, true)
	seeing(t, a, third)
	expect("when that is forgotten", third, false)
}

// A crash doesn't use up an attempt. But an apply that kills every server must not go on forever without a metric that says so.
func TestApplyThatAlwaysKillsTheServer(t *testing.T) {
	c := config{stateDir: t.TempDir(), pollInterval: time.Minute, applySchedule: &cron.Schedule{}, retry: run.Retry{Attempts: 2}}
	head := worldCommits[1]
	a := loaded(t, c)
	seeing(t, a, worldCommits[0])
	seeing(t, a, head)
	if err := a.scheduleApply(); err != nil {
		t.Fatal(err)
	}
	for crash := 1; ; crash++ {
		if number, err := a.begin(head); err != nil || number != 1 {
			t.Fatalf("got attempt %d, %v", number, err)
		}
		a = loaded(t, c)
		seeing(t, a, head)
		_, wanted, due := a.next("", false)
		if crash == result.MaxAttempts {
			if wanted || !a.gaveUp() {
				t.Errorf("after %d crashes: got %t, and the metric says %t", crash, wanted, a.gaveUp())
			}
			break
		}
		if !wanted || due || a.gaveUp() {
			t.Fatalf("after %d crashes: got %t, %t, and the metric says %t", crash, wanted, due, a.gaveUp())
		}
	}
	// The next time of the schedule tries again.
	if err := a.scheduleApply(); err != nil {
		t.Fatal(err)
	}
	if _, wanted, due := a.next("", false); !wanted || !due {
		t.Errorf("got %t, %t", wanted, due)
	}
}

// Whoever turns applying on again needs the locks that an earlier server left.
func TestServerWithoutAppliesKeepsLocks(t *testing.T) {
	c := config{stateDir: t.TempDir(), pollInterval: time.Minute, applySchedule: &cron.Schedule{}, retry: run.Retry{Attempts: 2}}
	a := loaded(t, c)
	seeing(t, a, worldCommits[0])
	seeing(t, a, worldCommits[1])
	if err := a.scheduleApply(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.begin(worldCommits[1]); err != nil {
		t.Fatal(err)
	}
	left := terragrunt.LeftLocks{RunID: "run"}
	a = newApplies(c)
	if _, err := a.load(func(attempts applyAttempts) crash { return crash{attempts: attempts, left: &left} }); err != nil {
		t.Fatal(err)
	}
	if err := forgetSchedules(c.stateDir); err != nil {
		t.Fatal(err)
	}
	if known, _ := loaded(t, c).about(); known.ApplyDue || len(known.Left) != 1 || known.Left[0].RunID != "run" {
		t.Errorf("got %+v", known)
	}
}

// A server that stops takes back only what it stopped itself. Whatever had happened before that counts.
func TestEndOfAnApplyWhileTheServerStops(t *testing.T) {
	failed := &run.Outcome{Status: store.Failed, Summary: result.PublicSummary{Result: result.Incomplete}}
	complete := &run.Outcome{Status: store.Failed, Summary: result.PublicSummary{Result: result.Complete}}
	broken := errors.New("broken")
	for name, test := range map[string]struct {
		outcome *run.Outcome
		err     error
		why     gaveUpFor
		// count is how many attempts there are then.
		count            int
		stopped, blocked bool
	}{
		"interrupted":                          {failed, run.ErrInterrupted, "", 0, true, false},
		"interrupted during the plan":          {nil, run.ErrInterrupted, "", 0, true, false},
		"stopped before the run":               {nil, broken, "", 0, true, false},
		"too little space before the apply":    {nil, errNoSpace, "", 0, true, false},
		"too little space for a unit":          {&run.Outcome{Status: store.Failed, NoSpace: true}, nil, "", 0, true, false},
		"a failure before the interrupt":       {failed, nil, "", 1, false, false},
		"another failure before the interrupt": {failed, broken, "", 1, false, false},
		"only the cleanup failed":              {complete, broken, afterwards, 1, false, false},
		"the time limit":                       {failed, run.ErrTimeLimit, tooSlow, 1, false, false},
		"the time limit during the plan":       {nil, run.ErrTimeLimit, tooSlow, 1, false, false},
		"the time limit before the apply":      {nil, errors.Join(run.ErrTimeLimit, errNoSpace), tooSlow, 1, false, false},
		"the time limit with a hook":           {failed, errors.Join(run.ErrTimeLimit, run.ErrHidden), lostState, 1, false, false},
		"interrupted with a hook":              {failed, errors.Join(run.ErrInterrupted, run.ErrHidden), lostState, 1, false, false},
		"a block":                              {nil, run.ErrBlocked, "", 0, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := config{stateDir: t.TempDir(), workDir: t.TempDir(), applyOnPush: true, retry: run.Retry{Attempts: 3, First: time.Minute, Longest: time.Minute}}
			a := loaded(t, c)
			seeing(t, a, worldCommits[0])
			seeing(t, a, worldCommits[1])
			if _, err := a.begin(worldCommits[1]); err != nil {
				t.Fatal(err)
			}
			s := &server{config: c, applies: a, log: slog.New(slog.DiscardHandler)}
			ctx, stop := context.WithCancel(t.Context())
			stop()
			err := s.endApply(ctx, worldCommits[1], "run", test.outcome, test.err)
			attempts := a.saved.Attempts
			if err == nil || errors.Is(err, errStopped) != test.stopped || attempts.Running != test.stopped {
				t.Errorf("got error %v and attempts %+v", err, attempts)
			}
			if test.stopped {
				// This is what applyCommit does then.
				if err := a.cancel(worldCommits[1]); err != nil {
					t.Fatal(err)
				}
				attempts = a.saved.Attempts
			}
			if attempts.Count != test.count || attempts.Why != test.why || attempts.GaveUp != (test.why != "") || attempts.Blocked != test.blocked {
				t.Errorf("got attempts %+v", attempts)
			}
		})
	}
}
