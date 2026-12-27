package server_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/store"
)

// applying is an environment whose server applies the branch, with retries that a test can wait for.
func applying(t *testing.T) *environment {
	t.Helper()
	e := setUp(t)
	t.Setenv("GRUNTLED_APPLY_ON_PUSH", "true")
	t.Setenv("GRUNTLED_RETRY_INITIAL_BACKOFF", "50ms")
	return e
}

func (e *environment) state() string { return filepath.Join(filepath.Dir(e.work), "state") }

// push gives a unit of main a plan, or changes a file that no plan reads if there is no unit.
func (e *environment) push(t *testing.T, unit, plan string) (commit string) {
	t.Helper()
	e.github.Checkout(t, "main")
	if unit == "" {
		write(t, filepath.Join(e.github.Work, "README.md"), time.Now().String())
	} else {
		e.unit(t, unit, plan)
	}
	return e.github.Push(t)
}

// of returns the saved runs of a kind, oldest first.
func (e *environment) of(t *testing.T, kind string) []map[string]any {
	t.Helper()
	return slices.DeleteFunc(e.runs(t), func(run map[string]any) bool { return run["kind"] != kind })
}

// started starts a server that has done its first drift check.
func (e *environment) started(t *testing.T) (stop func()) {
	t.Helper()
	stop = e.start(t)
	e.waitForDrift(t, 1)
	return stop
}

func (e *environment) waitForDrift(t *testing.T, count int) {
	t.Helper()
	eventually(t, "a drift check", func() bool {
		checks := e.of(t, "drift")
		return len(checks) == count && checks[count-1]["status"] == "succeeded" && !strings.Contains(e.lastApplied(t), `"pending": true`)
	})
}

func (e *environment) lastApplied(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(e.state(), "last-applied.json"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

// waitForApplied waits until a commit has been applied successfully.
func (e *environment) waitForApplied(t *testing.T, commit string) {
	t.Helper()
	eventually(t, "the apply of "+commit, func() bool {
		var saved struct {
			Commit   string
			Attempts any
		}
		return json.Unmarshal([]byte(e.lastApplied(t)), &saved) == nil && saved.Commit == commit
	})
}

func TestNothingIsAppliedByDefault(t *testing.T) {
	e := setUp(t)
	e.start(t)
	commit := e.push(t, "network", create)
	e.check(t, e.open(t, 1))
	e.waitForPoll(t)
	if exists(filepath.Join(e.calls, "applied")) || len(e.runs(t)) != 1 || len(e.github.Checks(commit)) > 0 || strings.Contains(e.github.Received(), "/git/ref/") {
		t.Errorf("the server did something with main: %v", e.runs(t))
	}
	text := e.metrics(t)
	if !strings.Contains(text, "gruntled_apply_blocked 0\n") || strings.Contains(text, `kind="apply"`) || strings.Contains(text, `kind="drift"`) {
		t.Errorf("got metrics\n%s", text)
	}
}

func TestAppliesAPushToMain(t *testing.T) {
	e := applying(t)
	e.unit(t, "database", noChanges)
	first := e.github.Push(t)
	e.started(t)
	if len(e.of(t, "apply")) > 0 || !strings.Contains(e.lastApplied(t), first) {
		t.Errorf("a first start must apply nothing and remember main: %v\n%s", e.runs(t), e.lastApplied(t))
	}

	commit := e.push(t, "network", create)
	check := e.check(t, commit)
	if check.Name != "gruntled apply" || check.Conclusion != "success" || check.Output.Title != "Applied to 2 units" ||
		!strings.Contains(check.Output.Summary, "| `network` | applied | 1 | 0 | 0 | 0 |") || !strings.Contains(check.Output.Summary, "1 unit had no changes.") {
		t.Errorf("got check %+v", check)
	}
	run := e.of(t, "apply")[0]
	if run["head"] != commit || run["status"] != "succeeded" || check.DetailsURL != "https://gruntled.example.invalid/runs/"+run["run_id"].(string) {
		t.Errorf("got run %v and link %s", run, check.DetailsURL)
	}
	e.waitForApplied(t, commit)

	// This changes nothing that an apply reads.
	readme := e.push(t, "", "")
	eventually(t, "the comparison", func() bool { return strings.Contains(e.log.String(), "nothing is applied\" commit="+readme) })
	e.waitForPoll(t)
	if applies := e.of(t, "apply"); len(applies) != 1 || len(e.github.Checks(readme)) > 0 || strings.Count(e.log.String(), "nothing is applied\" commit="+readme) != 1 {
		t.Errorf("got applies %v and checks %v", applies, e.github.Checks(readme))
	}
	text := e.metrics(t)
	for _, want := range []string{`gruntled_units{kind="apply",status="applied"} 2`, `gruntled_units{kind="drift",status="no_changes"} 2`, "gruntled_queue_length 0", "gruntled_apply_blocked 0"} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("%q is missing from\n%s", want, text)
		}
	}
}

// Whatever happened to main while no server was running must be applied, and so must what follows a failure.
func TestMissedAndFailedAppliesArePickedUp(t *testing.T) {
	e := applying(t)
	t.Setenv("GRUNTLED_RETRY_MAX_ATTEMPTS", "2")
	stop := e.started(t)
	stop()
	e.push(t, "network", create)
	last := e.push(t, "", "")
	stop = e.start(t)
	e.waitForApplied(t, last)

	write(t, filepath.Join(e.github.Work, "infrastructure", "network", "apply-fails"), "")
	failing := e.github.Push(t)
	given := func() bool { return strings.Contains(e.lastApplied(t), `"gave_up": true`) }
	eventually(t, "both attempts", given)
	e.waitForPoll(t)
	check := e.check(t, failing)
	eventually(t, "the check of the last attempt", func() bool {
		check = e.github.Checks(failing)[0]
		return strings.HasSuffix(check.DetailsURL, e.of(t, "apply")[2]["run_id"].(string))
	})
	if check.Conclusion != "failure" || check.Output.Title != "Not every unit was applied" || len(e.github.Checks(failing)) != 1 {
		t.Errorf("got checks %+v", e.github.Checks(failing))
	}
	// It isn't tried again, not even by another server.
	stop()
	e.start(t)
	e.waitForPoll(t)
	if applies := e.of(t, "apply"); len(applies) != 3 || applies[2]["attempt"] != 2.0 {
		t.Errorf("got applies %v", applies)
	}

	// The files are those of the last successful apply again, but the failed one may have changed something.
	e.github.Checkout(t, "main")
	if err := os.Remove(filepath.Join(e.github.Work, "infrastructure", "network", "apply-fails")); err != nil {
		t.Fatal(err)
	}
	reverted := e.github.Push(t)
	e.waitForApplied(t, reverted)
}

func TestLostVolumeAppliesNothing(t *testing.T) {
	for name, damage := range map[string]func(string) error{
		"lost":    os.Remove,
		"damaged": func(file string) error { return os.WriteFile(file, []byte("{"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			e := applying(t)
			stop := e.started(t)
			stop()
			if err := damage(filepath.Join(e.state(), "last-applied.json")); err != nil {
				t.Fatal(err)
			}
			commit := e.push(t, "network", create)
			e.start(t)
			eventually(t, "another drift check", func() bool { checks := e.of(t, "drift"); return len(checks) == 2 && checks[1]["status"] == "succeeded" })
			e.waitForPoll(t)
			if len(e.of(t, "apply")) > 0 || !strings.Contains(e.lastApplied(t), commit) {
				t.Errorf("got runs %v and\n%s", e.runs(t), e.lastApplied(t))
			}
			// The next push is applied.
			e.waitForApplied(t, e.push(t, "network", destroy))
		})
	}
}

func TestNewerPushReplacesAWaitingRetry(t *testing.T) {
	e := applying(t)
	t.Setenv("GRUNTLED_RETRY_INITIAL_BACKOFF", "1h")
	t.Setenv("GRUNTLED_RETRY_MAX_BACKOFF", "1h")
	e.started(t)
	write(t, filepath.Join(e.github.Work, "infrastructure", "network", "apply-fails"), "")
	failing := e.github.Push(t)
	e.check(t, failing)
	if text := e.metrics(t); !strings.Contains(text, "gruntled_queue_length 1\n") {
		t.Errorf("a retry that waits isn't counted:\n%s", text)
	}
	// It must not keep pull requests waiting either.
	e.check(t, e.open(t, 1))

	e.github.Checkout(t, "main")
	if err := os.Remove(filepath.Join(e.github.Work, "infrastructure", "network", "apply-fails")); err != nil {
		t.Fatal(err)
	}
	commit := e.github.Push(t)
	e.waitForApplied(t, commit)
	e.waitForPoll(t)
	applies := e.of(t, "apply")
	if len(applies) != 2 || applies[1]["head"] != commit || applies[1]["attempt"] != 1.0 {
		t.Errorf("got applies %v", applies)
	}
}

func TestPullRequestsArePlannedAgainAfterAnApply(t *testing.T) {
	e := applying(t)
	planned := e.open(t, 1)
	e.github.Checkout(t, "docs")
	write(t, filepath.Join(e.github.Work, "shared", "b"), "b")
	docs := e.github.Push(t)
	e.github.SetPullRequest(2, docs)
	e.github.Checkout(t, "conflict")
	e.unit(t, "network", destroy)
	conflict := e.github.Push(t)
	e.github.SetPullRequest(3, conflict)
	stop := e.started(t)
	e.check(t, planned)
	e.check(t, docs)
	e.check(t, conflict)

	// The link makes the second pull request change infrastructure files, and the unit conflicts with the third.
	e.github.Checkout(t, "main")
	write(t, filepath.Join(e.github.Work, "shared", "a"), "a")
	if err := os.Symlink("../shared", filepath.Join(e.github.Work, "infrastructure", "shared")); err != nil {
		t.Fatal(err)
	}
	commit := e.push(t, "network", create)
	e.waitForApplied(t, commit)
	e.comment(t, 2, docs[:7])
	eventually(t, "new checks", func() bool { return len(e.github.Checks(planned)) == 2 && len(e.github.Checks(conflict)) == 2 })
	if title := e.github.Checks(conflict)[1].Output.Title; title != "Merge conflict" {
		t.Errorf("got title %q", title)
	}
	if summary := e.github.Checks(planned)[1].Output.Summary; !strings.Contains(summary, "| `network` | changes | 1 |") {
		t.Errorf("got summary\n%s", summary)
	}
	// Once is enough, also for another server.
	e.waitForAnswers(t)
	stop()
	e.start(t)
	e.waitForPoll(t)
	e.waitForPoll(t)
	if plans := e.of(t, "plan"); len(plans) != 5 {
		t.Errorf("got %d plans, want two of 1 and 3, and one of 2: %v", len(plans), plans)
	}
}

func TestUnsavedStateBlocksApplies(t *testing.T) {
	e := applying(t)
	stop := e.started(t)
	broken := filepath.Join(e.calls, "broken-apply")
	write(t, broken, `echo '{"lineage": "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH"}' >network/errored.tfstate; touch network/apply-fails`)
	lost := e.push(t, "network", create)
	check := e.check(t, lost)
	if check.Conclusion != "failure" || strings.Contains(check.Output.Summary, "errored") {
		t.Errorf("got check %+v", check)
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(e.work, "apply", "infrastructure", "network", "errored.tfstate")
	blocked := func() bool {
		status, err := store.ReadServerStatus(e.results)
		return err == nil && status != nil && status.Blocked != nil && strings.Contains(e.metrics(t), "gruntled_apply_blocked 1\n")
	}
	eventually(t, "the block", blocked)

	// Neither a newer commit nor another server may touch the evidence. Pull requests are still planned.
	next := e.push(t, "network", destroy)
	if check := e.check(t, next); check.Conclusion != "failure" || check.Output.Title != "Applies are blocked" {
		t.Errorf("got check %+v", check)
	}
	stop()
	stop = e.start(t)
	e.check(t, e.open(t, 1))
	e.waitForPoll(t)
	applies := e.of(t, "apply")
	if !exists(state) || !blocked() || len(applies) != 2 || applies[0]["status"] != "failed" || applies[1]["status"] != "blocked" {
		t.Fatalf("the state is there: %t, applies %v", exists(state), applies)
	}

	// This is what gruntled unblock does after someone has recovered the state.
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	blocks, err := block.List(e.state())
	if err != nil || len(blocks) == 0 {
		t.Fatalf("got blocks %v, %v", blocks, err)
	}
	for _, b := range blocks {
		if err := b.Remove(); err != nil {
			t.Fatal(err)
		}
	}
	e.waitForApplied(t, next)
	eventually(t, "the end of the block", func() bool { return !blocked() })
	eventually(t, "the check", func() bool { return e.github.Checks(next)[0].Conclusion == "success" })
	if n := len(e.github.Checks(next)); n != 1 {
		t.Errorf("got %d checks, want one", n)
	}
	_ = stop
}

// The apply that lost a state must not be repeated even after gruntled unblock. Only another commit is applied.
func TestApplyThatLostAStateIsNotRepeated(t *testing.T) {
	e := applying(t)
	e.started(t)
	write(t, filepath.Join(e.calls, "broken-apply"), "echo 'Failed to save state' >&2; touch network/apply-fails")
	lost := e.push(t, "network", create)
	e.check(t, lost)
	if err := os.Remove(filepath.Join(e.calls, "broken-apply")); err != nil {
		t.Fatal(err)
	}
	blocks, err := block.List(e.state())
	if err != nil || len(blocks) != 1 {
		t.Fatalf("got blocks %v, %v", blocks, err)
	}
	if err := blocks[0].Remove(); err != nil {
		t.Fatal(err)
	}
	e.waitForPoll(t)
	e.waitForPoll(t)
	if applies := e.of(t, "apply"); len(applies) != 1 {
		t.Errorf("got applies %v", applies)
	}
	e.waitForApplied(t, e.push(t, "", ""))
}

// The branch must be polled again, and what is known already must go on.
func TestBranchThatCannotBeAskedFor(t *testing.T) {
	e := applying(t)
	e.started(t)
	e.github.OnBranch(func(*http.Request) int { return http.StatusInternalServerError })
	commit := e.push(t, "network", create)
	e.check(t, e.open(t, 1))
	e.waitForPoll(t)
	if got := strings.Count(e.log.String(), "could not look for new commits to apply"); got != 1 || len(e.of(t, "apply")) > 0 {
		t.Errorf("reported %d times, with runs %v", got, e.runs(t))
	}
	e.github.OnBranch(nil)
	e.waitForApplied(t, commit)
}

// Without the file, a later server would never apply what comes until then.
func TestNothingIsAppliedWhileStateCannotBeSaved(t *testing.T) {
	e := applying(t)
	if err := os.MkdirAll(filepath.Join(e.state(), "last-applied.json", "in-the-way"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.start(t)
	e.check(t, e.open(t, 1))
	e.push(t, "network", create)
	e.waitForPoll(t)
	if len(e.of(t, "apply")) > 0 || len(e.of(t, "drift")) > 0 || !strings.Contains(e.log.String(), "nothing is applied") {
		t.Errorf("got runs %v", e.runs(t))
	}
	if err := os.RemoveAll(filepath.Join(e.state(), "last-applied.json")); err != nil {
		t.Fatal(err)
	}
	e.waitForDrift(t, 1)
}

// OpenTofu would never be able to save anything next to it, and it would block every apply.
func TestCommittedStateIsNotApplied(t *testing.T) {
	e := applying(t)
	e.started(t)
	write(t, filepath.Join(e.github.Work, "infrastructure", "network", "errored.tfstate"), "{}")
	commit := e.push(t, "network", create)
	if check := e.check(t, commit); check.Conclusion != "failure" || check.Output.Title != "The apply failed" {
		t.Errorf("got check %+v", check)
	}
	e.waitForPoll(t)
	if applies := e.of(t, "apply"); len(applies) != 1 || exists(filepath.Join(e.calls, "applied")) || !strings.Contains(e.metrics(t), "gruntled_apply_blocked 0\n") {
		t.Errorf("got applies %v", applies)
	}
}

// Something can kill the server at any time. What it had begun counts, and a state that may be lost isn't risked again.
func TestApplyThatNeverEnded(t *testing.T) {
	for _, lost := range []bool{false, true} {
		e := applying(t)
		stop := e.started(t)
		stop()
		commit := e.push(t, "", "")
		var saved map[string]any
		if err := json.Unmarshal([]byte(e.lastApplied(t)), &saved); err != nil {
			t.Fatal(err)
		}
		saved["attempts"] = map[string]any{"head": commit, "count": 1, "running": true}
		data, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(e.state(), "last-applied.json"), string(data))
		if lost {
			if err := block.Add(e.state(), block.Block{Dir: e.work, Checkout: block.AnyCheckout}); err != nil {
				t.Fatal(err)
			}
		}
		stop = e.start(t)
		if lost {
			e.waitForPoll(t)
			e.waitForPoll(t)
			if applies := e.of(t, "apply"); len(applies) > 0 || !strings.Contains(e.lastApplied(t), `"gave_up": true`) {
				t.Errorf("got applies %v and\n%s", applies, e.lastApplied(t))
			}
		} else {
			// Although it changes no infrastructure, nobody knows how far the other one came.
			e.waitForApplied(t, commit)
			if applies := e.of(t, "apply"); len(applies) != 1 || applies[0]["attempt"] != 2.0 {
				t.Errorf("got applies %v", applies)
			}
		}
		stop()
	}
}

// The result of an apply must reach its commit, even if GitHub is away at first and another server has to post it.
func TestCheckOfAnApplyIsPostedLater(t *testing.T) {
	e := applying(t)
	stop := e.started(t)
	hold := filepath.Join(e.calls, "hold-apply")
	write(t, hold, "")
	commit := e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, "started-apply")) })
	e.github.SetDown(true)
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	e.waitForApplied(t, commit)
	stop()
	if n := len(e.github.Checks(commit)); n != 0 {
		t.Fatalf("got %d checks without GitHub", n)
	}
	e.github.SetDown(false)
	e.start(t)
	if check := e.check(t, commit); check.Conclusion != "success" || check.Output.Title != "Applied to 1 unit" {
		t.Errorf("got check %+v", check)
	}
	e.waitForPoll(t)
	if applies := e.of(t, "apply"); len(applies) != 1 || len(e.github.Checks(commit)) != 1 {
		t.Errorf("got applies %v and %d checks", applies, len(e.github.Checks(commit)))
	}
}
