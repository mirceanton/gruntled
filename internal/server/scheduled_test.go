package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/server"
	"github.com/mirceanton/gruntled/internal/store"
)

const day = 24 * time.Hour

// scheduled is an environment whose server does something once a day, each time that the test calls nextDay.
func scheduled(t *testing.T, settings ...string) (e *environment, nextDay func()) {
	t.Helper()
	e = setUp(t)
	t.Setenv("GRUNTLED_RETRY_INITIAL_BACKOFF", "50ms")
	for _, name := range settings {
		value := "0 3 * * *"
		if name == "GRUNTLED_APPLY_ON_PUSH" || name == "GRUNTLED_DRIFT_ISSUE" {
			value = "true"
		}
		t.Setenv(name, value)
	}
	advance := server.AdvanceClock(t)
	// For startKillable, whose server is another process.
	t.Setenv("SERVER_CLOCK", "fixed")
	return e, func() { advance(day) }
}

func (e *environment) waitForRuns(t *testing.T, kind string, count int) []map[string]any {
	t.Helper()
	eventually(t, "a "+kind, func() bool {
		runs := e.of(t, kind)
		return len(runs) >= count && runs[count-1]["status"] != "running"
	})
	e.waitForPoll(t)
	e.waitForPoll(t)
	runs := e.of(t, kind)
	if len(runs) != count {
		t.Errorf("got %d times %s, want %d", len(runs), kind, count)
	}
	return runs
}

// waitForState waits until gruntled_drift_state is 1 for a state, and checks that it is 0 for the others.
func (e *environment) waitForState(t *testing.T, state string) {
	t.Helper()
	eventually(t, "the state "+state, func() bool { return strings.Contains(e.metrics(t), `gruntled_drift_state{state="`+state+`"} 1`) })
	text := e.metrics(t)
	if strings.Count(text, "gruntled_drift_state{") != 5 || strings.Count(text, "gruntled_drift_state{state=\"") != 5 || strings.Count(text, `"} 1`+"\n") < 1 {
		t.Errorf("got\n%s", text)
	}
	for line := range strings.Lines(text) {
		if strings.HasPrefix(line, "gruntled_drift_state") && !strings.Contains(line, `"`+state+`"`) && !strings.HasSuffix(line, " 0\n") {
			t.Errorf("another state is set too: %s", line)
		}
	}
}

func (e *environment) hasMetric(t *testing.T, sample string) bool {
	t.Helper()
	return strings.Contains(e.metrics(t), sample+"\n")
}

// failApplies makes every apply of the network unit fail from now on, without a change to the repo. repair ends that.
func (e *environment) failApplies(t *testing.T) (repair func()) {
	t.Helper()
	file := filepath.Join(e.calls, "broken-apply")
	write(t, file, "touch network/apply-fails")
	return func() {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScheduledApplyWithoutPushes(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE")
	stop := e.start(t)
	e.waitForDrift(t, 1)
	commit := e.push(t, "network", create)
	e.check(t, e.open(t, 1))
	e.waitForPoll(t)
	if len(e.of(t, "apply")) > 0 {
		t.Fatal("a push was applied although only the schedule may do that")
	}
	nextDay()
	e.waitForApplied(t, commit)
	e.waitForRuns(t, "apply", 1)
	// The next time counts even if nothing has changed, and several that pass at once count as one.
	nextDay()
	e.waitForRuns(t, "apply", 2)
	nextDay()
	nextDay()
	nextDay()
	if last := e.waitForRuns(t, "apply", 3)[2]; last["head"] != commit || last["status"] != "succeeded" {
		t.Errorf("got %v", last)
	}
	// What passes while no server is running is skipped.
	stop()
	nextDay()
	e.start(t)
	e.waitForPoll(t)
	e.waitForRuns(t, "apply", 3)
	if checks := e.github.Checks(commit); len(checks) != 1 || checks[0].Conclusion != "success" {
		t.Errorf("got checks %+v", checks)
	}
	if e.hasMetric(t, "gruntled_apply_gave_up 1") || strings.Contains(e.metrics(t), "gruntled_drift_state") {
		t.Errorf("got metrics\n%s", e.metrics(t))
	}
}

// All attempts of the schedule fail, so the commit is given up until the next time. That must not be forgotten.
func TestScheduledApplyAfterAllAttemptsFailed(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_ON_PUSH", "GRUNTLED_APPLY_SCHEDULE")
	t.Setenv("GRUNTLED_RETRY_MAX_ATTEMPTS", "2")
	stop := e.started(t)
	repair := e.failApplies(t)
	commit := e.push(t, "network", create)
	e.waitForRuns(t, "apply", 2)
	eventually(t, "the metric", func() bool { return e.hasMetric(t, "gruntled_apply_gave_up 1") })
	nextDay()
	if runs := e.waitForRuns(t, "apply", 4); runs[2]["attempt"] != 1.0 || runs[3]["attempt"] != 2.0 {
		t.Errorf("got %v", runs)
	}
	stop()
	e.start(t)
	e.waitForPoll(t)
	if !e.hasMetric(t, "gruntled_apply_gave_up 1") {
		t.Error("a restart hides that all attempts failed")
	}
	repair()
	nextDay()
	e.waitForApplied(t, commit)
	e.waitForRuns(t, "apply", 5)
	if !e.hasMetric(t, "gruntled_apply_gave_up 0") {
		t.Error("the metric stays after an apply that worked")
	}
}

// An apply that is due must survive a restart, and so must its retries.
func TestScheduledApplySurvivesARestart(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE")
	t.Setenv("GRUNTLED_RETRY_INITIAL_BACKOFF", "2s")
	stop := e.started(t)
	repair := e.failApplies(t)
	nextDay()
	e.waitForRuns(t, "apply", 1)
	stop()
	repair()
	e.start(t)
	if runs := e.waitForRuns(t, "apply", 2); runs[1]["status"] != "succeeded" || runs[1]["attempt"] != 2.0 {
		t.Errorf("got %v", runs)
	}
}

// The commit that may have lost a state must never be applied again, and nothing may be applied while applies are blocked.
func TestScheduleRespectsLostStates(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE")
	t.Setenv("GRUNTLED_RETRY_MAX_ATTEMPTS", "1")
	e.started(t)
	broken := filepath.Join(e.calls, "broken-apply")
	write(t, broken, "echo 'Failed to save state' >&2; touch network/apply-fails")
	lost := e.push(t, "network", create)
	e.waitForHead(t, lost)
	nextDay()
	e.waitForRuns(t, "apply", 1)
	eventually(t, "the block", func() bool { return e.hasMetric(t, "gruntled_apply_blocked 1") })
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	nextDay()
	eventually(t, "the skipped apply", func() bool { return strings.Contains(e.log.String(), "the scheduled apply is skipped") })

	// Another commit is applied, but only after the block.
	next := e.push(t, "network", destroy)
	e.waitForHead(t, next)
	nextDay()
	e.waitForRuns(t, "apply", 1)
	if len(e.github.Checks(next)) > 0 {
		t.Error("a scheduled apply that waits says something about the commit")
	}
	if !e.hasMetric(t, "gruntled_queue_length 1") {
		t.Error("the scheduled apply doesn't wait")
	}
	e.unblocked(t)
	e.waitForApplied(t, next)
}

// waitForHead waits until the server has asked for the newest commit of main after a push.
func (e *environment) waitForHead(t *testing.T, commit string) {
	t.Helper()
	asked := make(chan struct{}, 100)
	e.github.OnBranch(func(*http.Request) int {
		select {
		case asked <- struct{}{}:
		default:
		}
		return 0
	})
	for range 3 {
		<-asked
	}
	e.github.OnBranch(nil)
}

func TestScheduleAfterOtherReasonsToGiveUp(t *testing.T) {
	for name, test := range map[string]struct {
		reason string
		again  bool
	}{
		"attempts": {`"gave_up_for": "attempts"`, true}, "cleanup": {`"gave_up_for": "cleanup"`, true}, "checkout": {`"gave_up_for": "checkout"`, true},
		"time limit": {`"gave_up_for": "time_limit"`, false}, "lost state": {`"gave_up_for": "lost_state"`, false},
		// An older version didn't say why.
		"unknown": {`"count": 1`, false},
	} {
		t.Run(name, func(t *testing.T) {
			e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE")
			stop := e.started(t)
			stop()
			var saved struct{ Commit string }
			if err := json.Unmarshal([]byte(e.lastApplied(t)), &saved); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(e.state(), "last-applied.json"), `{"schema": 1, "commit": "`+saved.Commit+`", "partial": true, "attempts": {"head": "`+
				saved.Commit+`", "count": 1, "gave_up": true, `+test.reason+`}}`)
			e.start(t)
			e.waitForPoll(t)
			nextDay()
			if test.again {
				e.waitForRuns(t, "apply", 1)
				return
			}
			eventually(t, "the skipped apply", func() bool { return strings.Contains(e.log.String(), "the scheduled apply is skipped") })
			e.waitForPoll(t)
			if len(e.of(t, "apply")) > 0 {
				t.Error("the commit was applied again")
			}
		})
	}
}

func TestDriftIsCheckedAgainstTheLastApply(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE", "GRUNTLED_DRIFT_SCHEDULE", "GRUNTLED_DRIFT_ISSUE")
	e.github.AllowIssues()
	theirs := e.github.AddIssue(0, "gruntled", "<!-- gruntled drift -->\n")
	first := e.push(t, "network", noChanges)
	t.Setenv("GRUNTLED_APPLY_SCHEDULE", "0 3 1 1 *")
	e.started(t)
	e.waitForState(t, "clean")
	// This isn't applied yet, so it must not count as drift.
	e.push(t, "network", create)
	nextDay()
	runs := e.waitForRuns(t, "drift", 2)
	if runs[1]["head"] != nil && runs[1]["head"] != first || !strings.HasPrefix(first, runs[1]["commit"].(string)) {
		t.Errorf("got %v, want a check of %s", runs[1], first)
	}
	e.waitForState(t, "clean")
	e.waitForDrift(t, 2)
	e.waitForPoll(t)
	status, err := store.ReadServerStatus(e.results)
	if err != nil || status.NextDriftCheck == nil || !status.NextDriftCheck.Equal(time.Date(2027, 3, 12, 3, 0, 0, 0, time.UTC)) || status.NotConverged != nil {
		t.Errorf("got %+v, %v", status, err)
	}
	if issues := e.github.Issues(); len(issues) != 1 || issues[0].Number != theirs || issues[0].State != "open" {
		t.Errorf("got issues %+v", issues)
	}
}

// Whatever the result is, the issue says so, and only a clean one closes it.
func TestDriftIssueFollowsTheChecks(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_ON_PUSH", "GRUNTLED_DRIFT_SCHEDULE", "GRUNTLED_DRIFT_ISSUE")
	t.Setenv("GRUNTLED_RETRY_MAX_ATTEMPTS", "1")
	e.github.AllowIssues()
	stop := e.started(t)
	issue := func(state, title string) {
		t.Helper()
		eventually(t, "an issue that is "+state+": "+title, func() bool {
			issues := e.github.OwnIssues()
			return len(issues) == 1 && issues[0].State == state && strings.Contains(issues[0].Title, title)
		})
	}
	// What a plan finds can change without a commit, because the infrastructure can.
	broken := filepath.Join(e.calls, "broken")
	finds := func(plan string) {
		t.Helper()
		write(t, broken, "printf '%s' '"+plan+"' >network/plan.json")
	}
	finds(create)
	nextDay()
	e.waitForRuns(t, "drift", 2)
	e.waitForState(t, "drifted")
	issue("open", "Drift in 1 unit")

	finds("")
	nextDay()
	e.waitForState(t, "incomplete")
	issue("open", "Not every unit could be checked for drift")

	finds(noChanges)
	// The issue has to wait for GitHub, also across a restart.
	e.github.OnIssue(func(*http.Request) int { return http.StatusBadGateway })
	nextDay()
	e.waitForState(t, "clean")
	stop()
	e.github.OnIssue(nil)
	e.start(t)
	issue("closed", "")

	// An apply that failed is neither drift nor clean, and there is nothing to run.
	repair := e.failApplies(t)
	e.check(t, e.push(t, "network", create))
	e.waitForState(t, "not_converged")
	checks := len(e.of(t, "drift"))
	nextDay()
	issue("open", "the last apply didn't succeed")
	e.waitForState(t, "not_converged")
	if status, err := store.ReadServerStatus(e.results); err != nil || status.NotConverged == nil || time.Since(*status.NotConverged) > time.Minute {
		t.Errorf("got %+v, %v", status, err)
	}
	repair()
	e.waitForApplied(t, e.push(t, "network", noChanges))
	e.waitForState(t, "unknown")
	if n := len(e.of(t, "drift")); n != checks {
		t.Errorf("got %d drift checks, want %d", n, checks)
	}
	nextDay()
	e.waitForState(t, "clean")
	issue("closed", "")
}

// With both at the same time, the apply goes first, and the check still happens.
func TestApplyAndDriftAtTheSameTime(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE", "GRUNTLED_DRIFT_SCHEDULE")
	e.started(t)
	commit := e.push(t, "network", create)
	e.waitForHead(t, commit)
	nextDay()
	runs := e.waitForRuns(t, "drift", 2)
	applies := e.waitForRuns(t, "apply", 1)
	if !strings.HasPrefix(commit, runs[1]["commit"].(string)) || applies[0]["started_at"].(string) > runs[1]["started_at"].(string) {
		t.Errorf("got %v and %v", applies, runs[1])
	}
}

// Nothing tells this server what somebody else has applied.
func TestDriftWithoutApplies(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_DRIFT_SCHEDULE")
	stop := e.start(t)
	e.waitForState(t, "unknown")
	if len(e.of(t, "drift")) > 0 {
		t.Error("there was a check before its time")
	}
	commit := e.push(t, "network", create)
	e.waitForHead(t, commit)
	nextDay()
	if runs := e.waitForRuns(t, "drift", 1); !strings.HasPrefix(commit, runs[0]["commit"].(string)) {
		t.Errorf("got %v, want a check of %s", runs, commit)
	}
	e.waitForState(t, "drifted")
	stop()
	e.start(t)
	e.waitForPoll(t)
	e.waitForState(t, "drifted")
	text := e.metrics(t)
	if len(e.of(t, "apply")) > 0 || strings.Contains(text, `kind="apply"`) || strings.Contains(text, "gruntled_apply_gave_up") ||
		strings.Contains(e.log.String(), "can't be used") || strings.Contains(e.github.Received(), "/issues?") {
		t.Errorf("the server did something with applies or issues:\n%s", text)
	}
}

// A check that is overdue is done once GitHub is back.
func TestDriftCheckDuringAnOutage(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_ON_PUSH", "GRUNTLED_DRIFT_SCHEDULE")
	e.started(t)
	e.github.SetDown(true)
	e.waitForOutage(t)
	nextDay()
	e.waitForOutage(t)
	e.github.SetDown(false)
	e.waitForRuns(t, "drift", 2)
}

// waitForOutage waits until a poll that begins from now on has found GitHub unavailable.
func (e *environment) waitForOutage(t *testing.T) {
	t.Helper()
	failed := func() int { return strings.Count(e.log.String(), "GitHub is unavailable, waiting") }
	before := failed()
	eventually(t, "a poll that fails", func() bool { return failed() >= before+2 })
}

// What is due must be on disk before GitHub is back, or a restart in between would lose it.
func TestDueDuringAnOutageAndARestart(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE", "GRUNTLED_DRIFT_SCHEDULE")
	stop := e.started(t)
	e.github.SetDown(true)
	e.waitForOutage(t)
	nextDay()
	eventually(t, "both on disk", func() bool {
		saved := e.lastApplied(t)
		return strings.Contains(saved, `"apply_due": true`) && strings.Contains(saved, `"due_since"`)
	})
	stop()
	e.start(t)
	e.waitForOutage(t)
	e.github.SetDown(false)
	e.waitForRuns(t, "apply", 1)
	e.waitForRuns(t, "drift", 2)
}

// A server can also be stopped between a time and its next poll.
func TestDueBeforeTheNextPoll(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE")
	stop := e.started(t)
	stop()
	t.Setenv("GRUNTLED_POLL_INTERVAL", "1h")
	status := filepath.Join(e.results, "status.json")
	remove(t, status)
	stop = e.start(t)
	eventually(t, "the only poll", func() bool { return exists(status) })
	nextDay()
	stop()
	if !strings.Contains(e.lastApplied(t), `"apply_due": true`) {
		t.Errorf("the time is lost: %s", e.lastApplied(t))
	}
}

// Nobody wants what a schedule asked for once it is turned off, also if a server ran without any schedule before the next one is set.
func TestSchedulesThatAreTurnedOff(t *testing.T) {
	for name, between := range map[string]bool{"at once": false, "after a server that does neither": true} {
		t.Run(name, func(t *testing.T) {
			e, _ := scheduled(t, "GRUNTLED_APPLY_SCHEDULE", "GRUNTLED_DRIFT_SCHEDULE")
			stop := e.started(t)
			stop()
			var saved map[string]any
			if err := json.Unmarshal([]byte(e.lastApplied(t)), &saved); err != nil {
				t.Fatal(err)
			}
			saved["apply_due"], saved["drift_check"] = true, map[string]any{"pending": true, "due_since": "2027-03-10T03:00:00Z"}
			data, err := json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(e.state(), "last-applied.json"), string(data))
			t.Setenv("GRUNTLED_APPLY_SCHEDULE", "")
			t.Setenv("GRUNTLED_DRIFT_SCHEDULE", "")
			if between {
				stop = e.start(t)
				e.waitForPoll(t)
				stop()
				t.Setenv("GRUNTLED_APPLY_SCHEDULE", "0 3 * * *")
				t.Setenv("GRUNTLED_DRIFT_SCHEDULE", "0 3 * * *")
			} else {
				t.Setenv("GRUNTLED_APPLY_ON_PUSH", "true")
			}
			e.start(t)
			e.waitForPoll(t)
			e.waitForPoll(t)
			if strings.Contains(e.lastApplied(t), "due") || len(e.of(t, "apply")) > 0 || len(e.of(t, "drift")) > 1 {
				t.Errorf("got %v and %s", e.runs(t), e.lastApplied(t))
			}
		})
	}
}

// No run says that a check was given up, because none of them has ended.
func TestDriftChecksThatCrashTheServer(t *testing.T) {
	for _, applies := range []bool{false, true} {
		t.Run(fmt.Sprintf("a server that applies: %t", applies), func(t *testing.T) {
			e, nextDay := scheduled(t, "GRUNTLED_DRIFT_SCHEDULE", "GRUNTLED_DRIFT_ISSUE")
			e.github.AllowIssues()
			commit := e.push(t, "network", noChanges)
			applied := ""
			if applies {
				t.Setenv("GRUNTLED_APPLY_ON_PUSH", "true")
				applied = commit
			}
			state := func(crashes int, checked string) string {
				return fmt.Sprintf(`{"schema": 1, "commit": %q, "drift_check": {"pending": true, "running": true, "due_since": "2027-03-10T03:00:00Z", "commit": %q, "crashes": %d}}`,
					applied, checked, crashes)
			}
			write(t, filepath.Join(e.state(), "last-applied.json"), state(3, commit))
			// The fifth crash is a real one.
			hold := filepath.Join(e.calls, "hold")
			write(t, hold, "")
			kill := e.startKillable(t)
			eventually(t, "the last attempt", func() bool { return exists(filepath.Join(e.calls, "started")) })
			kill()
			remove(t, hold)
			for range 2 {
				stop := e.start(t)
				eventually(t, "the issue", func() bool {
					issues := e.github.OwnIssues()
					return len(issues) == 1 && issues[0].State == "open" && strings.Contains(issues[0].Title, "The drift check failed") &&
						strings.Contains(issues[0].Body, commit[:7]) && !strings.Contains(issues[0].Body, "Details:")
				})
				e.waitForPoll(t)
				e.waitForState(t, "incomplete")
				status, err := store.ReadServerStatus(e.results)
				if err != nil || status.DriftCheckCrashed == nil || status.NextDriftCheck == nil || !status.NextDriftCheck.Equal(time.Date(2027, 3, 11, 3, 0, 0, 0, time.UTC)) {
					t.Errorf("got %+v, %v", status, err)
				}
				stop()
			}
			e.start(t)
			e.waitForPoll(t)
			nextDay()
			e.waitForState(t, "clean")
			eventually(t, "the end of the issue", func() bool { return e.github.OwnIssues()[0].State == "closed" })
		})
	}
}

// Without its run, a result can't be shown. That must neither stop the server nor be tried forever.
func TestDriftResultThatCannotBePosted(t *testing.T) {
	for name, checked := range map[string]string{
		"no commit":  `{"result": "incomplete", "commit": "", "at": "2026-12-28T00:00:00Z"}`,
		"no run":     `{"result": "drifted", "commit": "c15c54e", "run": "20261227T230550Z-drift", "at": "2026-12-28T00:00:00Z"}`,
		"not a hash": `{"result": "not_converged", "commit": "x", "at": "2026-12-28T00:00:00Z"}`,
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := scheduled(t, "GRUNTLED_DRIFT_SCHEDULE", "GRUNTLED_DRIFT_ISSUE")
			e.github.AllowIssues()
			write(t, filepath.Join(e.state(), "last-applied.json"), `{"schema": 1, "commit": "", "last_drift_check": `+checked+`}`)
			e.start(t)
			eventually(t, "the end", func() bool { return strings.Contains(e.lastApplied(t), `"posted": true`) })
			if issues := e.github.OwnIssues(); len(issues) != 1 || issues[0].State != "open" {
				t.Errorf("got %+v", issues)
			}
		})
	}
}

// What comes during a run isn't done by it.
func TestTimesDuringARun(t *testing.T) {
	due := func(e *environment, what string) {
		t.Helper()
		before := strings.Count(e.log.String(), what)
		eventually(t, what, func() bool { return strings.Count(e.log.String(), what) > before })
	}
	t.Run("drift", func(t *testing.T) {
		e, nextDay := scheduled(t, "GRUNTLED_DRIFT_SCHEDULE")
		hold := filepath.Join(e.calls, "hold")
		write(t, hold, "")
		e.start(t)
		e.waitForPoll(t)
		nextDay()
		e.waitForPlan(t)
		// Two of them are one check.
		nextDay()
		due(e, "a drift check is due")
		nextDay()
		due(e, "a drift check is due")
		remove(t, hold)
		e.waitForRuns(t, "drift", 2)
	})
	for name, slow := range map[string]bool{"an apply that is given up": false, "an apply that no schedule may repeat": true} {
		t.Run(name, func(t *testing.T) {
			e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE")
			t.Setenv("GRUNTLED_RETRY_MAX_ATTEMPTS", "1")
			if slow {
				t.Setenv("GRUNTLED_RUN_TIMEOUT", "5s")
			}
			e.started(t)
			remove(t, filepath.Join(e.calls, "started"))
			hold := filepath.Join(e.calls, "hold-apply")
			write(t, hold, "")
			e.failApplies(t)
			nextDay()
			eventually(t, "the apply", func() bool {
				return exists(filepath.Join(e.calls, "applying")) || strings.Contains(e.lastApplied(t), `"applying": true`)
			})
			nextDay()
			due(e, "an apply is due")
			if slow {
				eventually(t, "the skipped apply", func() bool { return strings.Contains(e.log.String(), "the scheduled apply is skipped") })
				e.waitForRuns(t, "apply", 1)
				return
			}
			remove(t, hold)
			e.waitForRuns(t, "apply", 2)
		})
	}
}

// force makes main point at a commit that was pushed before.
func (e *environment) force(t *testing.T, commit string) {
	t.Helper()
	e.github.Checkout(t, "main")
	for _, args := range [][]string{{"reset", "--quiet", "--hard", commit}, {"push", "--quiet", "--force", "origin", "main"}} {
		if output, err := exec.Command("git", append([]string{"-C", e.github.Work}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, output)
		}
	}
}

// Going back to what was applied last and then forward again is a new push, unless a state may be lost.
func TestGivenUpCommitIsPushedAgain(t *testing.T) {
	for _, settings := range [][]string{{"GRUNTLED_APPLY_ON_PUSH"}, {"GRUNTLED_APPLY_SCHEDULE"}} {
		for _, restart := range []bool{false, true} {
			for _, lost := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, restart: %t, lost: %t", settings[0], restart, lost), func(t *testing.T) {
					e, nextDay := scheduled(t, settings...)
					t.Setenv("GRUNTLED_RUN_TIMEOUT", "3s")
					before := e.push(t, "network", noChanges)
					stop := e.started(t)
					hold := filepath.Join(e.calls, "hold")
					write(t, hold, "")
					commit := e.push(t, "network", create)
					e.waitForHead(t, commit)
					nextDay()
					eventually(t, "the end of the attempt", func() bool { return e.applyAttempts(t).GaveUp })
					remove(t, hold)
					if lost {
						stop()
						write(t, filepath.Join(e.state(), "last-applied.json"), strings.ReplaceAll(e.lastApplied(t), `"time_limit"`, `"lost_state"`))
						stop = e.start(t)
						e.waitForPoll(t)
					}
					e.force(t, before)
					e.waitForHead(t, before)
					if lost && settings[0] == "GRUNTLED_APPLY_ON_PUSH" {
						// What the other one has changed may be missing in a state, so this one is applied again. Then nothing is lost any more.
						e.waitForRuns(t, "apply", 2)
						lost = false
					}
					e.waitForPoll(t)
					want := "gruntled_apply_gave_up 0"
					if lost {
						want = "gruntled_apply_gave_up 1"
					}
					eventually(t, want+" after going back", func() bool { return e.hasMetric(t, want) })
					if restart {
						stop()
						e.start(t)
						e.waitForPoll(t)
					}
					e.force(t, commit)
					e.waitForHead(t, commit)
					nextDay()
					if !lost {
						e.waitForApplied(t, commit)
						return
					}
					e.waitForPoll(t)
					e.waitForPoll(t)
					if !e.hasMetric(t, want) || len(e.of(t, "apply")) != 1 {
						t.Errorf("got applies %v and\n%s", e.of(t, "apply"), e.metrics(t))
					}
					// As the README says, an empty commit applies whatever is left.
					next := e.push(t, "", "")
					e.waitForHead(t, next)
					nextDay()
					e.waitForApplied(t, next)
					if !e.hasMetric(t, "gruntled_apply_gave_up 0") {
						t.Error("the metric stays after an apply")
					}
				})
			}
		}
	}
}

// A state directory that nobody can write to is one problem, and not one for each poll.
func TestDueApplyThatCannotBeSaved(t *testing.T) {
	for _, setting := range []string{"GRUNTLED_APPLY_ON_PUSH", "GRUNTLED_APPLY_SCHEDULE"} {
		t.Run(setting, func(t *testing.T) {
			e, nextDay := scheduled(t, setting)
			e.started(t)
			hold := filepath.Join(e.calls, "hold")
			write(t, hold, "")
			e.waitForPoll(t)
			writable := readOnly(t, e.state())
			e.push(t, "network", create)
			nextDay()
			const problem = "what was applied may be forgotten after a restart"
			eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), problem) })
			for range 10 {
				e.waitForPoll(t)
			}
			// The first line is from the attempt, and the second from the polls that go on trying to save what it left.
			forgotten, failed := strings.Count(e.log.String(), problem), strings.Count(e.log.String(), "could not apply")
			if forgotten > 2 || failed > 1 {
				t.Errorf("reported %d and %d times", forgotten, failed)
			}
			writable()
			remove(t, hold)
			e.waitForRuns(t, "apply", 1)
		})
	}
}

// giveUp pushes a commit whose apply reaches the time limit during its plan.
func (e *environment) giveUp(t *testing.T, nextDay func()) (commit string) {
	t.Helper()
	hold := filepath.Join(e.calls, "hold")
	write(t, hold, "")
	commit = e.push(t, "network", create)
	e.waitForHead(t, commit)
	nextDay()
	eventually(t, "the end of the attempt", func() bool { return e.applyAttempts(t).GaveUp })
	remove(t, hold)
	return commit
}

// A commit is new when it is pushed again, whatever main had in between and even if nothing was done about that.
func TestGivenUpCommitIsPushedAgainAfterAnother(t *testing.T) {
	for _, setting := range []string{"GRUNTLED_APPLY_ON_PUSH", "GRUNTLED_APPLY_SCHEDULE"} {
		t.Run(setting+", documentation", func(t *testing.T) {
			e, nextDay := scheduled(t, setting)
			t.Setenv("GRUNTLED_RUN_TIMEOUT", "3s")
			e.push(t, "network", noChanges)
			stop := e.started(t)
			between := e.push(t, "", "")
			e.waitForHead(t, between)
			e.waitForPoll(t)
			commit := e.giveUp(t, nextDay)
			e.force(t, between)
			e.waitForHead(t, between)
			e.waitForPoll(t)
			if setting == "GRUNTLED_APPLY_ON_PUSH" && !e.hasMetric(t, "gruntled_apply_gave_up 0") {
				t.Error("the metric says that something is missing, although nothing is")
			}
			stop()
			e.start(t)
			e.waitForPoll(t)
			e.force(t, commit)
			e.waitForHead(t, commit)
			nextDay()
			e.waitForApplied(t, commit)
		})
		t.Run(setting+", while something else runs", func(t *testing.T) {
			e, nextDay := scheduled(t, setting)
			t.Setenv("GRUNTLED_RUN_TIMEOUT", "3s")
			e.push(t, "network", noChanges)
			e.started(t)
			commit := e.giveUp(t, nextDay)
			started, hold := filepath.Join(e.calls, "started"), filepath.Join(e.calls, "hold")
			_ = os.Remove(started)
			write(t, hold, "")
			e.open(t, 1)
			eventually(t, "the plan", func() bool { return exists(started) })
			between := e.push(t, "network", noChanges)
			e.waitForHead(t, between)
			e.force(t, commit)
			e.waitForHead(t, commit)
			remove(t, hold)
			nextDay()
			e.waitForApplied(t, commit)
		})
	}
}

// GitHub can answer with an older commit for a while. That isn't a push.
func TestOutdatedAnswerForgetsNothing(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_ON_PUSH", "GRUNTLED_APPLY_SCHEDULE")
	t.Setenv("GRUNTLED_RUN_TIMEOUT", "3s")
	before := e.push(t, "network", noChanges)
	stop := e.started(t)
	e.giveUp(t, nextDay)
	for range 2 {
		e.github.AnswerBranch(before)
		e.waitForHead(t, before)
		e.waitForPoll(t)
		e.github.AnswerBranch("")
		e.waitForPoll(t)
		e.waitForPoll(t)
		if attempts := e.applyAttempts(t); !attempts.GaveUp || !e.hasMetric(t, "gruntled_apply_gave_up 1") || len(e.of(t, "apply")) != 1 {
			t.Errorf("got attempts %+v and applies %v", attempts, e.of(t, "apply"))
		}
		stop()
		stop = e.start(t)
		e.waitForPoll(t)
	}
}

// Without the newest commit, nothing is applied, however well everything else works. So nothing may say that all is well.
func TestPollWithoutTheBranch(t *testing.T) {
	polled := func(e *environment) time.Time {
		status, err := store.ReadServerStatus(e.results)
		if err != nil || status == nil {
			t.Fatalf("got %v, %v", status, err)
		}
		return status.PolledAt
	}
	lastPoll := func(e *environment) time.Time {
		found := regexp.MustCompile(`(?m)^gruntled_last_successful_poll_timestamp_seconds (.*)$`).FindStringSubmatch(e.metrics(t))
		seconds, err := strconv.ParseFloat(found[1], 64)
		if err != nil {
			t.Fatal(err)
		}
		// status.json has no fractions, and a restart takes the time from there.
		return time.Unix(int64(seconds), 0)
	}
	for _, setting := range []string{"GRUNTLED_APPLY_ON_PUSH", "GRUNTLED_APPLY_SCHEDULE", "GRUNTLED_DRIFT_SCHEDULE", "none"} {
		t.Run(setting, func(t *testing.T) {
			e := setUp(t)
			switch setting {
			case "GRUNTLED_APPLY_ON_PUSH":
				t.Setenv(setting, "true")
			case "none":
			default:
				t.Setenv(setting, "0 3 1 1 *")
			}
			beats := monitoringService(t, nil)
			stop := e.start(t)
			eventually(t, "a heartbeat", func() bool { return beats.Load() > 0 })
			e.waitForPoll(t)
			e.github.OnBranch(func(*http.Request) int { return http.StatusNotFound })
			e.waitForPoll(t)
			e.waitForPoll(t)
			beat, status, metric := beats.Load(), polled(e), lastPoll(e)
			time.Sleep(1100 * time.Millisecond)
			e.check(t, e.open(t, 1))
			e.waitForPoll(t)
			works := setting == "none"
			if got := []bool{beats.Load() > beat, polled(e).After(status), lastPoll(e).After(metric)}; !slices.Equal(got, []bool{works, works, works}) {
				t.Errorf("the heartbeat, status.json and the metric go on: %v, want %t", got, works)
			}
			if found, err := store.ReadServerStatus(e.results); err != nil || len(found.PullRequests) != 1 {
				t.Errorf("got %+v, %v", found, err)
			}
			if works {
				return
			}
			stop()
			e.start(t)
			e.waitForPoll(t)
			if got := lastPoll(e); !got.Equal(metric) {
				t.Errorf("got %s after a restart, want %s", got, metric)
			}
			e.github.OnBranch(nil)
			eventually(t, "a poll that works", func() bool { return beats.Load() > beat && polled(e).After(status) && lastPoll(e).After(metric) })
		})
	}
}

// What is missing dates from the attempt, not from the restart.
func TestNotConvergedSinceTheAttempt(t *testing.T) {
	e, _ := scheduled(t, "GRUNTLED_APPLY_ON_PUSH")
	e.push(t, "network", noChanges)
	stop := e.started(t)
	stop()
	var saved struct{ Commit string }
	if err := json.Unmarshal([]byte(e.lastApplied(t)), &saved); err != nil {
		t.Fatal(err)
	}
	// The commit is given up, so that no apply hides the time.
	t.Setenv("GRUNTLED_RETRY_MAX_ATTEMPTS", "1")
	write(t, filepath.Join(e.state(), "last-applied.json"), fmt.Sprintf(
		`{"schema": 1, "commit": %q, "attempts": {"head": %q, "count": 1, "running": true, "began": "2026-12-26T10:00:00Z"}}`, saved.Commit, saved.Commit))
	e.start(t)
	e.waitForPoll(t)
	status, err := store.ReadServerStatus(e.results)
	if err != nil || status.NotConverged == nil || !status.NotConverged.Equal(time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("got %+v, %v", status, err)
	}
}

// What this server applied when it still did says nothing about now, unless something of it may be missing.
func TestDriftAfterAppliesWereTurnedOff(t *testing.T) {
	for name, partial := range map[string]bool{"after an apply that succeeded": false, "after one that didn't": true} {
		t.Run(name, func(t *testing.T) {
			e, nextDay := scheduled(t, "GRUNTLED_DRIFT_SCHEDULE")
			before := e.push(t, "network", noChanges)
			write(t, filepath.Join(e.state(), "last-applied.json"), fmt.Sprintf(`{"schema": 1, "commit": %q, "partial": %t}`, before, partial))
			newest := e.push(t, "network", create)
			e.start(t)
			e.waitForPoll(t)
			nextDay()
			if partial {
				eventually(t, "the result", func() bool { return strings.Contains(e.log.String(), "drift isn't checked") })
				e.waitForPoll(t)
				e.waitForState(t, "not_converged")
				if found := e.of(t, "drift"); len(found) > 0 {
					t.Errorf("got %v", found)
				}
				return
			}
			if runs := e.waitForRuns(t, "drift", 1); !strings.HasPrefix(newest, runs[0]["commit"].(string)) {
				t.Errorf("got %v, want a check of %s", runs, newest)
			}
			e.waitForState(t, "drifted")
			if len(e.of(t, "apply")) > 0 {
				t.Error("the server applied something")
			}
		})
	}
}

func TestDriftCheckWhileNoServerRuns(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_DRIFT_SCHEDULE")
	stop := e.start(t)
	e.waitForPoll(t)
	stop()
	nextDay()
	e.start(t)
	e.waitForPoll(t)
	e.waitForPoll(t)
	if found := e.of(t, "drift"); len(found) > 0 {
		t.Errorf("a time that nobody was there for is made up for: %v", found)
	}
	nextDay()
	e.waitForRuns(t, "drift", 1)
}

// These say themselves why no schedule may repeat them, and that lasts across a restart and after gruntled unblock.
func TestScheduleNeverRepeats(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(e *environment)
		blocks  bool
	}{
		"an apply that took too long": {func(e *environment) {
			t.Setenv("GRUNTLED_RUN_TIMEOUT", "3s")
			write(t, filepath.Join(e.calls, "hold-apply"), "")
		}, false},
		"an apply that may have lost a state": {func(e *environment) {
			write(t, filepath.Join(e.calls, "broken-apply"), "echo 'Failed to save state' >&2; touch network/apply-fails")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE")
			stop := e.started(t)
			stop()
			test.prepare(e)
			e.push(t, "network", create)
			stop = e.start(t)
			e.waitForPoll(t)
			nextDay()
			e.waitForRuns(t, "apply", 1)
			eventually(t, "the end", func() bool { return e.applyAttempts(t).GaveUp })
			if test.blocks {
				e.unblocked(t)
			}
			for range 2 {
				skipped := strings.Count(e.log.String(), "the scheduled apply is skipped")
				nextDay()
				eventually(t, "the skipped apply", func() bool { return strings.Count(e.log.String(), "the scheduled apply is skipped") > skipped })
				e.waitForRuns(t, "apply", 1)
				if !e.hasMetric(t, "gruntled_apply_gave_up 1") {
					t.Error("the metric doesn't show it")
				}
				stop()
				stop = e.start(t)
				e.waitForPoll(t)
			}
		})
	}
}

// Otherwise tests that kill a server could get an extra run at 03:00.
func TestServerProcessHasTheFixedClock(t *testing.T) {
	e, _ := scheduled(t, "GRUNTLED_DRIFT_SCHEDULE")
	kill := e.startKillable(t)
	eventually(t, "the status", func() bool { return exists(filepath.Join(e.results, "status.json")) })
	kill()
	status, err := store.ReadServerStatus(e.results)
	if err != nil || status.NextDriftCheck == nil || !status.NextDriftCheck.Equal(time.Date(2027, 3, 11, 3, 0, 0, 0, time.UTC)) {
		t.Errorf("got %+v, %v", status, err)
	}
}

// A scheduled apply that is killed is done again without waiting for the next time, unless a state may be lost.
func TestScheduledApplyThatIsKilled(t *testing.T) {
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("a state may be lost: %t", lost), func(t *testing.T) {
			e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE")
			hold, started := "hold", "started"
			if lost {
				write(t, filepath.Join(e.calls, "stand-in"), "")
				hold, started = "hold-change", "started-change"
			}
			// This server is another process, whose clock the test can't set. So the file says that the time has passed.
			kill := e.startKillable(t)
			e.waitForDrift(t, 1)
			_ = os.Remove(filepath.Join(e.calls, "started"))
			commit := e.push(t, "network", create)
			kill()
			write(t, filepath.Join(e.calls, hold), "")
			saved := strings.Replace(e.lastApplied(t), `"schema": 1`, `"schema": 1, "apply_due": true`, 1)
			write(t, filepath.Join(e.state(), "last-applied.json"), saved)
			kill = e.startKillable(t)
			eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, started)) })
			kill()
			remove(t, filepath.Join(e.calls, hold))
			e.waitForTerragrunt(t)
			if lost {
				e.notSaved(t)
			}
			e.start(t)
			if !lost {
				e.waitForApplied(t, commit)
				if applies := e.waitForRuns(t, "apply", 2); applies[0]["not_planned"] != "killed_early" || applies[1]["attempt"] != 1.0 {
					t.Errorf("got applies %v", applies)
				}
				return
			}
			if check := e.check(t, commit); check.Conclusion != "failure" || check.Output.Title != "Interrupted, and a state may not be saved" {
				t.Errorf("got check %+v", check)
			}
			e.waitForPoll(t)
			if text := e.metrics(t); !strings.Contains(text, "gruntled_apply_gave_up 1\n") {
				t.Errorf("got metrics\n%s", text)
			}
			nextDay()
			eventually(t, "the skipped time", func() bool { return strings.Contains(e.log.String(), "the scheduled apply is skipped") })
			e.waitForRuns(t, "apply", 1)
			// Even a commit that changes nothing is applied now, but still not before its time.
			next := e.push(t, "", "")
			e.waitForHead(t, next)
			e.waitForPoll(t)
			e.waitForRuns(t, "apply", 1)
			nextDay()
			e.waitForApplied(t, next)
		})
	}
}

// Whatever ends a drift check early, the next server repeats it, and nothing is blocked.
func TestDriftCheckThatIsEndedEarly(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(fmt.Sprintf("killed: %t", killed), func(t *testing.T) {
			e, nextDay := scheduled(t, "GRUNTLED_APPLY_ON_PUSH", "GRUNTLED_DRIFT_SCHEDULE")
			hold := filepath.Join(e.calls, "hold")
			write(t, hold, "")
			start := e.start
			if killed {
				start = e.startKillable
			}
			end := start(t)
			eventually(t, "the check", func() bool { return exists(filepath.Join(e.calls, "started")) })
			began := time.Now()
			end()
			if took := time.Since(began); took > 20*time.Second {
				t.Errorf("the server took %s to end", took)
			}
			// Only a crash counts, because after a few the check is given up.
			if saved := e.lastApplied(t); strings.Contains(saved, `"running": true`) != killed || !strings.Contains(saved, `"pending": true`) {
				t.Errorf("got %s", saved)
			}
			remove(t, hold)
			e.waitForTerragrunt(t)
			stop := e.start(t)
			e.waitForPoll(t)
			e.waitForState(t, "clean")
			if checks := e.waitForRuns(t, "drift", 2); checks[0]["status"] != "interrupted" || checks[1]["status"] != "succeeded" {
				t.Errorf("got checks %v", checks)
			}
			if !e.hasMetric(t, "gruntled_apply_blocked 0") || !e.hasMetric(t, "gruntled_apply_gave_up 0") {
				t.Errorf("got metrics\n%s", e.metrics(t))
			}
			e.waitForApplied(t, e.push(t, "network", create))
			nextDay()
			e.waitForRuns(t, "drift", 3)
			stop()
		})
	}
}

// Nothing is checked if a crash during the check couldn't be noticed, and one line in the log says why.
func TestDriftCheckThatCannotBeRecorded(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_DRIFT_SCHEDULE")
	e.start(t)
	e.waitForPoll(t)
	nextDay()
	e.waitForRuns(t, "drift", 1)
	// The server records the end of a check after the end of its run.
	e.waitForDrift(t, 1)
	writable := readOnly(t, e.state())
	nextDay()
	const problem = "what was applied may be forgotten after a restart"
	eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), problem) })
	for range 10 {
		e.waitForPoll(t)
	}
	if lines := strings.Count(e.log.String(), "GRUNTLED_STATE_DIR"); lines != 1 || len(e.of(t, "drift")) != 1 {
		t.Errorf("got %d lines and checks %v", lines, e.of(t, "drift"))
	}
	writable()
	e.waitForRuns(t, "drift", 2)
}

// What is older than the starting point is never applied, so GitHub's word isn't enough.
func TestOutdatedAnswerAtTheFirstStart(t *testing.T) {
	e := applying(t)
	older := e.push(t, "network", noChanges)
	newest := e.push(t, "network", create)
	e.github.AnswerBranch(older)
	e.start(t)
	e.waitForDrift(t, 1)
	if saved := e.lastApplied(t); !strings.Contains(saved, `"commit": "`+newest+`"`) {
		t.Errorf("got %s", saved)
	}
}

// The branch can move while an attempt is prepared. That is normal, and the newer commit is applied soon.
func TestNewerCommitWhileAnAttemptIsPrepared(t *testing.T) {
	e := applying(t)
	t.Setenv("GRUNTLED_RETRY_INITIAL_BACKOFF", "2s")
	e.started(t)
	repair := e.failApplies(t)
	outdated := e.push(t, "network", create)
	e.waitForRuns(t, "apply", 1)
	// GitHub still says so when the next attempt starts.
	e.github.AnswerBranch(outdated)
	repair()
	newest := e.push(t, "network", noChanges)
	eventually(t, "the outdated attempt", func() bool { return strings.Contains(e.log.String(), "there is a newer commit already") })
	e.github.AnswerBranch("")
	e.waitForApplied(t, newest)
	if count := strings.Count(e.log.String(), "could not apply"); count != 1 || len(e.of(t, "apply")) != 2 {
		t.Errorf("got %d errors and applies %v", count, e.of(t, "apply"))
	}
}

// The file can also become read-only between the time that is due and the check.
func TestDriftCheckThatCannotBeRecordedAnyMore(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_DRIFT_SCHEDULE")
	e.start(t)
	hold := filepath.Join(e.calls, "hold")
	write(t, hold, "")
	e.open(t, 1)
	eventually(t, "the plan", func() bool { return exists(filepath.Join(e.calls, "started")) })
	nextDay()
	eventually(t, "the check on disk", func() bool { return strings.Contains(e.lastApplied(t), `"pending": true`) })
	e.waitForPoll(t)
	writable := readOnly(t, e.state())
	remove(t, hold)
	eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), "could not check for drift") })
	e.waitForPoll(t)
	e.waitForPoll(t)
	if len(e.of(t, "drift")) > 0 {
		t.Error("a check started that isn't on record")
	}
	writable()
	e.waitForRuns(t, "drift", 1)
	for _, problem := range []string{"could not check for drift", "what was applied may be forgotten after a restart"} {
		if lines := strings.Count(e.log.String(), problem); lines != 1 {
			t.Errorf("the log says %d times: %s", lines, problem)
		}
	}
}

// A server that finishes an apply before it stops is busy and not down, so the next one does what comes due meanwhile. One of each kind is
// enough.
func TestTimesDuringAStop(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE", "GRUNTLED_DRIFT_SCHEDULE")
	stop := e.started(t)
	hold := filepath.Join(e.calls, "hold-apply")
	write(t, hold, "")
	// Otherwise the server would wait for it after a failure too.
	t.Cleanup(func() { _ = os.Remove(hold) })
	e.waitForHead(t, e.push(t, "network", create))
	nextDay()
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, "started-apply")) })
	// This one is from before the stop.
	e.waitForPoll(t)
	ended := make(chan struct{})
	go func() { stop(); close(ended) }()
	eventually(t, "the stop", func() bool { return strings.Contains(e.log.String(), "the server finishes the apply that is running") })
	time.Sleep(200 * time.Millisecond)
	if saved := e.lastApplied(t); strings.Contains(saved, `"apply_due": true`) {
		t.Fatalf("it is due too early: %s", saved)
	}
	for range 2 {
		nextDay()
		time.Sleep(100 * time.Millisecond)
	}
	eventually(t, "the times on disk", func() bool {
		saved := e.lastApplied(t)
		return strings.Contains(saved, `"apply_due": true`) && strings.Contains(saved, `"pending": true`)
	})
	remove(t, hold)
	<-ended
	// This time has passed while no server runs, and changes nothing.
	nextDay()
	e.start(t)
	e.waitForRuns(t, "apply", 2)
	e.waitForDrift(t, 2)
}

// Without a push, nothing on the commit says that a scheduled apply waits for the end of a block. So it doesn't even begin.
func TestScheduledApplyWaitsForABlock(t *testing.T) {
	e, nextDay := scheduled(t, "GRUNTLED_APPLY_SCHEDULE")
	e.started(t)
	e.block(t)
	nextDay()
	eventually(t, "the time on disk", func() bool { return strings.Contains(e.lastApplied(t), `"apply_due": true`) })
	for range 5 {
		e.waitForPoll(t)
	}
	if saved := e.lastApplied(t); !strings.Contains(saved, `"apply_due": true`) || strings.Contains(saved, `"attempts"`) || strings.Contains(e.log.String(), "could not apply") {
		t.Errorf("it began: %s", saved)
	}
	e.unblocked(t)
	e.waitForRuns(t, "apply", 1)
}
