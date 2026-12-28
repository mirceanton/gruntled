package server

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/cron"
	"github.com/mirceanton/gruntled/internal/run"
)

// tries says why commits were given up, and how often they failed since.
type tries struct {
	gaveUp   map[string]gaveUpFor
	failures map[string]int
}

// only forgets every commit but one. If main has that one, any other that comes again is a new push.
func (k tries) only(head string) {
	maps.DeleteFunc(k.gaveUp, func(commit string, _ gaveUpFor) bool { return commit != head })
	maps.DeleteFunc(k.failures, func(commit string, _ int) bool { return commit != head })
}

func (k tries) forget(commit string) {
	delete(k.gaveUp, commit)
	delete(k.failures, commit)
}

// world is what really happened to main and to the infrastructure. The rules are about this, not about what the server remembers.
type world struct {
	onPush, onSchedule bool
	// head is the newest commit of main, and done what the last successful apply applied.
	head, done string
	// touched means that something may have been applied since then, and lost has the commits that may have lost a state since.
	touched bool
	lost    []string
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

// broken returns a rule that the server breaks right after a poll that found the newest commit. wanted means that it is going to apply that,
// and alarm that the metric says that a commit was given up.
func (w *world) broken(wanted, alarm bool) string {
	if w.running != "" {
		// What comes next depends on how the attempt ends.
		return ""
	}
	lost := slices.Contains(w.lost, w.head)
	known, wasGivenUp := w.told.gaveUp[w.head]
	refused, isGivenUp := w.pushed.gaveUp[w.head]
	switch {
	case wanted && lost:
		return "a commit that may have lost a state is applied again"
	case wanted && isGivenUp && (!w.due || !mayRepeat(refused)):
		return "a commit that was given up is applied again, although nobody asked for that"
	case wanted && !w.due && (!w.onPush || !w.missing() && w.head == w.done):
		return "a commit is applied, although nobody asked for that"
	case !wanted && w.due && !lost && (!wasGivenUp || mayRepeat(known)):
		return "a scheduled time doesn't apply what is allowed"
	case !wanted && w.onPush && w.missing() && !lost && !wasGivenUp:
		return "a commit that was pushed isn't applied"
	case !alarm && len(w.lost) > 0:
		return "nothing says that a state may be lost"
	case !alarm && w.alarm:
		return "nothing says that the commit was given up"
	case alarm && !w.missing() && !wasGivenUp && !wanted && (w.onPush || w.head == w.done):
		return "the metric says that something is missing, although nothing is"
	}
	return ""
}

// Whatever happens, main is applied, or a metric says that something is wrong. This goes through many sequences of pushes, scheduled times,
// results, restarts and outdated answers from GitHub.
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
					for seed := range uint64(50) {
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
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	empty := func() tries { return tries{map[string]gaveUpFor{}, map[string]int{}} }
	w := world{onPush: c.applyOnPush, onSchedule: c.applySchedule != nil, head: worldCommits[0], done: worldCommits[0], pushed: empty(), told: empty()}
	step := func(format string, args ...any) { steps = append(steps, fmt.Sprintf(format, args...)) }
	var a *applies
	restart := func() (crashed string) {
		a = newApplies(c)
		crashed, err := a.load(func() bool { return false })
		check(err)
		return crashed
	}
	push := func() {
		if next := worldCommits[random.IntN(len(worldCommits))]; next != w.head {
			w.head = next
			w.pushed.only(next)
			w.left = w.left || next != w.running
			step("push %.1s", next)
		}
	}
	// poll does what the server does.
	poll := func() (answer string) {
		answer = w.head
		if len(steps) > 0 && random.IntN(6) == 0 {
			answer = worldCommits[random.IntN(len(worldCommits))]
			step("answer %.1s", answer)
		}
		found, confirmed := answer, false
		if a.confirms(found, "") {
			found, confirmed = w.head, true
		}
		_, _, err := a.see(found, "", confirmed)
		check(err)
		if found != w.head {
			return found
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
		_, wanted, _ := a.next("", w.blocked)
		if broken == "" {
			broken = w.broken(wanted, a.gaveUp())
		}
		return found
	}
	restart()
	poll()
	for range 25 {
		switch random.IntN(6) {
		case 0, 1:
			push()
		case 2:
			if w.onSchedule {
				check(a.scheduleApply())
				w.due = true
				step("due")
			}
		case 3:
			restart()
			step("restart")
		case 4:
			w.blocked = false
			step("unblock")
		}
		head := poll()
		if broken != "" {
			return steps, broken
		}
		if _, wanted, _ := a.next("", w.blocked); !wanted || random.IntN(4) == 0 {
			continue
		}
		due := w.due
		_, err := a.begin(head)
		check(err)
		if head != w.head {
			// The fetch finds that out.
			check(a.postpone(head))
			step("outdated")
			continue
		}
		if worldFiles[head] == worldFiles[w.done] && !w.touched && !due && len(w.lost) == 0 {
			check(a.skip(head, ""))
			w.pushed.forget(head)
			w.told.forget(head)
			step("skip")
			continue
		}
		if w.blocked {
			check(a.block(head))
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
				switch random.IntN(3) {
				case 0:
					push()
				case 1:
					poll()
					step("poll")
				case 2:
					if w.onSchedule {
						check(a.scheduleApply())
						w.due = true
						step("due meanwhile")
					}
				}
			}
			w.running = ""
		}
		// end is about an attempt that failed. If main had another commit meanwhile, this one is new when it comes again.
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
			} else {
				w.due = w.due || due
			}
			if w.left {
				w.pushed.forget(head)
			}
			if w.toldLeft {
				w.told.forget(head)
			}
		}
		started := func() {
			check(a.started(head))
			w.touched = true
		}
		switch random.IntN(9) {
		case 0, 1:
			started()
			meanwhile()
			check(a.succeed(head, "run"))
			w.done, w.touched, w.lost, w.alarm, w.pushed, w.told = head, false, nil, false, empty(), empty()
			step("applied")
		case 2:
			meanwhile()
			check(a.postpone(head))
			w.due = w.due || due
			step("postponed")
		case 3:
			started()
			meanwhile()
			check(a.fail(head, ""))
			end("")
			step("failed")
		case 4, 5:
			why := []gaveUpFor{tooSlow, unusableCommit}[random.IntN(2)]
			meanwhile()
			check(a.fail(head, why))
			end(why)
			step("%s", why)
		case 6:
			// A hook did it during the plan.
			check(a.fail(head, lostState))
			end(lostState)
			w.lost, w.blocked = append(w.lost, head), true
			step("lost while planning")
		case 7:
			meanwhile()
			if restart() != head {
				t.Fatal("the crash wasn't noticed")
			}
			w.touched = true
			end("")
			step("killed while planning")
		case 8:
			started()
			restart()
			end(lostState)
			w.lost, w.blocked = append(w.lost, head), true
			step("killed while applying")
		}
	}
	return steps, broken
}

// Without the file, nobody would know that the server can't even start with the newest commit.
func TestFirstStartThatCannotBeSaved(t *testing.T) {
	a := newApplies(config{stateDir: t.TempDir(), applyOnPush: true})
	if _, err := a.load(func() bool { return false }); err != nil {
		t.Fatal(err)
	}
	if a.gaveUp() {
		t.Error("something is wrong before the first poll")
	}
	good := a.dir
	// No file system has such a directory, so nothing can be saved.
	a.dir = good + "/missing\x00"
	if _, _, err := a.see(strings.Repeat("a", 40), "", false); err == nil || !a.gaveUp() {
		t.Errorf("got %v, and no metric shows it", err)
	}
	a.dir = good
	if first, _, err := a.see(strings.Repeat("a", 40), "", false); err != nil || !first || a.gaveUp() {
		t.Errorf("got %t, %v", first, err)
	}
}

// loaded returns what a server that starts knows about its state directory.
func loaded(t *testing.T, c config) *applies {
	t.Helper()
	a := newApplies(c)
	if _, err := a.load(func() bool { return false }); err != nil {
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
				if crashed, err := a.load(func() bool { return false }); err != nil || crashed != worldCommits[1] {
					t.Fatalf("got %q, %v", crashed, err)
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
