package server

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/cron"
	"github.com/mirceanton/gruntled/internal/run"
)

// Whatever happens, a commit of main that isn't applied waits for an apply, or a metric says that something is wrong. And a commit that
// may have lost a state isn't applied again before another one was. This goes through many sequences of pushes, results and restarts.
func TestEveryCommitIsAppliedOrReported(t *testing.T) {
	daily, err := cron.Parse("0 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	commits := []string{strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)}
	// The first and the last have the same infrastructure files.
	files := map[string]int{commits[0]: 0, commits[1]: 1, commits[2]: 2, commits[3]: 0}
	// 1,500 passed too, but take minutes, because each step is saved.
	for seed := range uint64(150) {
		random := rand.New(rand.NewPCG(seed, 17))
		c := config{stateDir: t.TempDir(), pollInterval: time.Minute, applyOnPush: seed%3 != 0,
			retry: run.Retry{Attempts: 2, First: time.Minute, Longest: time.Minute}}
		if seed%3 != 1 {
			c.applySchedule = daily
		}
		var steps []string
		step := func(format string, args ...any) { steps = append(steps, fmt.Sprintf(format, args...)) }
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		a := newApplies(c)
		_, err := a.load(func() bool { return false })
		check(err)
		head, done := commits[0], commits[0]
		// touched means that something may have been applied since done, lost are the commits that may have lost a state since, and asked
		// means that the newest commit was pushed after it was given up.
		touched, blocked, lost, gaveUp := false, false, []string(nil), []string(nil)
		_, err = a.see(head)
		check(err)
		for range 25 {
			switch random.IntN(6) {
			case 0, 1:
				if next := commits[random.IntN(len(commits))]; next != head {
					head = next
					step("push %.1s", head)
				}
			case 2:
				if c.applySchedule != nil {
					check(a.scheduleApply())
					step("due")
				}
			case 3:
				a = newApplies(c)
				_, err := a.load(func() bool { return false })
				check(err)
				step("restart")
			case 4:
				blocked = false
				step("unblock")
			}
			_, err := a.see(head)
			check(err)
			_, err = a.skipSchedule()
			check(err)
			if head == done && !touched && len(lost) == 0 {
				gaveUp = nil
			}
			_, wanted, _ := a.next("", blocked)
			missing := touched || files[head] != files[done]
			fail := func(what string) {
				t.Fatalf("seed %d: %s, head %.1s, done %.1s, after %s", seed, what, head, done, strings.Join(steps, ", "))
			}
			if c.applyOnPush && missing && !wanted && !a.gaveUp() {
				fail("nothing says that the commit isn't applied")
			}
			if c.applyOnPush && files[head] != files[done] && !wanted && !slices.Contains(gaveUp, head) && !slices.Contains(lost, head) {
				fail("a commit that was pushed isn't applied")
			}
			if wanted && slices.Contains(lost, head) {
				fail("a commit that may have lost a state is applied again")
			}
			if len(lost) > 0 && !a.gaveUp() {
				fail("nothing says that a state may be lost")
			}
			if !wanted || random.IntN(4) == 0 {
				continue
			}
			known, _ := a.about()
			scheduled := known.ApplyDue
			_, err = a.begin(head)
			check(err)
			if blocked {
				check(a.block(head))
				step("blocked")
				continue
			}
			if files[head] == files[done] && !touched && !scheduled && len(lost) == 0 {
				check(a.skip(head, ""))
				gaveUp = nil
				step("skip")
				continue
			}
			gone := func() {
				lost, blocked = append(lost, head), true
			}
			started := func() {
				check(a.started(head))
				touched = true
			}
			switch what := random.IntN(9); what {
			case 0, 1:
				started()
				check(a.succeed(head, "run"))
				done, touched, lost, gaveUp = head, false, nil, nil
				step("applied")
			case 2:
				check(a.postpone(head))
				step("postponed")
			case 3:
				started()
				check(a.fail(head, ""))
				step("failed")
			case 4, 5:
				why := []gaveUpFor{tooSlow, unusableCommit}[what-4]
				check(a.fail(head, why))
				step("%s", why)
			case 6:
				// A hook did it during the plan.
				check(a.fail(head, lostState))
				gone()
				step("lost while planning")
			case 7:
				a = newApplies(c)
				touched = true
				crashed, err := a.load(func() bool { return false })
				if crashed != head {
					err = errors.Join(err, errors.New("the crash wasn't noticed"))
				}
				check(err)
				step("killed while planning")
			case 8:
				started()
				gone()
				a = newApplies(c)
				_, err := a.load(func() bool { return false })
				check(err)
				step("killed while applying")
			}
			if known, _ := a.about(); known.Attempts.GaveUp && !slices.Contains(gaveUp, head) {
				gaveUp = append(gaveUp, head)
			}
		}
	}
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
	if _, err := a.see(strings.Repeat("a", 40)); err == nil || !a.gaveUp() {
		t.Errorf("got %v, and no metric shows it", err)
	}
	a.dir = good
	if first, err := a.see(strings.Repeat("a", 40)); err != nil || !first || a.gaveUp() {
		t.Errorf("got %t, %v", first, err)
	}
}
