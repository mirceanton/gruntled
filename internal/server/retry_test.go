package server_test

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/store"
)

func (e *environment) requests() string { return filepath.Join(filepath.Dir(e.work), "requests") }

// failOnce opens a pull request whose plan fails, and then repairs what made it fail. The commit stays the same.
func (e *environment) failOnce(t *testing.T) (commit string) {
	t.Helper()
	broken := filepath.Join(e.calls, "broken")
	write(t, broken, ": >network/plan.json")
	commit = e.open(t, 1)
	if check := e.check(t, commit); check.Conclusion != "failure" {
		t.Errorf("got check %+v", check)
	}
	e.comment(t, 1, "| `network` | failed |")
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	return commit
}

// expectRetried waits for a second plan of a commit, which has its own check.
func (e *environment) expectRetried(t *testing.T, commit string) {
	t.Helper()
	eventually(t, "a second check", func() bool { return len(e.github.Checks(commit)) == 2 })
	if check := e.github.Checks(commit)[1]; check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}
	e.comment(t, 1, "No changes")
	e.waitForPoll(t)
	if runs := e.runs(t); len(runs) != 2 {
		t.Errorf("the commit was planned %d times, want 2", len(runs))
	}
}

func TestRetryByComment(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	commit := e.failOnce(t)
	e.github.CommentAs("maintainer", "write", 1, "Please run\n/gruntled-retry")
	e.github.CommentAs("maintainer", "write", 1, "/gruntled-retry-all")
	e.github.CommentAs("maintainer", "write", 99, "/gruntled-retry")
	e.github.CommentAs("stranger", "read", 1, "/gruntled-retry")
	e.github.CommentAs("renovate[bot]", "none", 1, "/gruntled-retry")
	e.github.CommentAs("gone", "", 1, "/gruntled-retry")
	eventually(t, "the last one to be ignored", func() bool { return strings.Count(e.log.String(), "ignored a comment") == 3 })
	e.waitForPoll(t)
	if runs := e.runs(t); len(runs) != 1 || strings.Count(e.log.String(), "ignored a comment") != 3 {
		t.Errorf("got %d runs, and the log\n%s", len(runs), e.log)
	}
	if strings.Contains(e.log.String(), "stranger") {
		t.Error("the log names a user")
	}

	// What is asked while the server is down isn't lost.
	stop()
	e.github.CommentAs("maintainer", "admin", 1, " /gruntled-retry \r\n\r\nThe provider had a timeout.")
	stop = e.start(t)
	e.expectRetried(t, commit)
	// Nor is it done twice.
	stop()
	e.start(t)
	e.waitForPoll(t)
	if runs := e.runs(t); len(runs) != 2 {
		t.Errorf("the commit was planned %d times after a restart", len(runs))
	}
}

// Who may ask is decided later if GitHub can't say it now.
func TestRetryWhenGitHubFails(t *testing.T) {
	e := setUp(t)
	e.start(t)
	commit := e.failOnce(t)
	e.github.OnPermission(func(*http.Request) int { return http.StatusForbidden })
	e.github.CommentAs("maintainer", "write", 1, "/gruntled-retry")
	eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), "could not look for comments") })
	e.waitForPoll(t)
	if runs := e.runs(t); len(runs) != 1 {
		t.Errorf("got %d runs", len(runs))
	}
	e.github.OnPermission(nil)
	e.expectRetried(t, commit)
}

func TestRetryFromTheUI(t *testing.T) {
	e := setUp(t)
	e.start(t)
	commit := e.failOnce(t)
	id, _ := e.runs(t)[0]["run_id"].(string)
	const unknown = "20260101T000000Z-plan-pr1"
	write(t, filepath.Join(e.requests(), "something-else"), "")
	for _, run := range []string{unknown, id, id} {
		if err := store.RequestRetry(e.requests(), run); err != nil {
			t.Fatal(err)
		}
	}
	e.expectRetried(t, commit)
	// This one doesn't count any more.
	if err := store.RequestRetry(e.requests(), id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the requests to be deleted", func() bool {
		left, err := store.RetryRequests(e.requests())
		return err == nil && len(left) == 0
	})
	e.waitForPoll(t)
	if runs := e.runs(t); len(runs) != 2 || !exists(filepath.Join(e.requests(), "something-else")) {
		t.Errorf("got %d runs", len(runs))
	}
	status, err := store.ReadServerStatus(e.results)
	if err != nil || status.PullRequests[0].Retried != id {
		t.Errorf("got %+v, %v", status, err)
	}
}

func TestRequestIsNoticedBetweenPolls(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	commit := e.failOnce(t)
	id, _ := e.runs(t)[0]["run_id"].(string)
	stop()
	t.Setenv("GRUNTLED_POLL_INTERVAL", "1h")
	polls := strings.Count(e.github.Received(), "/pulls?")
	e.start(t)
	eventually(t, "the only poll", func() bool { return strings.Count(e.github.Received(), "/pulls?") > polls })
	if err := store.RequestRetry(e.requests(), id); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a second check", func() bool { return len(e.github.Checks(commit)) == 2 })
}

// Somebody can ask for a commit that the server gave up on, and it gets all its attempts again. One that may have left a state that isn't saved is
// never planned again.
func TestRetryAfterGivingUp(t *testing.T) {
	e := setUp(t)
	commit := e.open(t, 1)
	e.crash(t, 1, commit, 5)
	e.start(t)
	e.comment(t, 1, "gave up after 5 attempts")
	e.github.CommentAs("maintainer", "write", 1, "/gruntled-retry")
	e.expectRetried(t, commit)
	if attempts := e.attempts(t, 1); attempts.Count != 0 {
		t.Errorf("got %+v", attempts)
	}
}

func TestNoRetryAfterAnUnsavedState(t *testing.T) {
	e := setUp(t)
	commit := e.open(t, 1)
	pr := store.PullRequest{Number: 1, Head: commit}
	run, err := store.Start(e.results, "plan", commit[:7], &pr, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	run.SetNotPlanned("unsaved_state")
	if err := run.Finish(store.Failed, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.start(t)
	e.check(t, commit)
	e.github.CommentAs("maintainer", "write", 1, "/gruntled-retry")
	if err := store.RequestRetry(e.requests(), run.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the request to be dropped", func() bool {
		left, err := store.RetryRequests(e.requests())
		return err == nil && len(left) == 0
	})
	e.waitForPoll(t)
	if runs := e.runs(t); len(runs) != 1 || strings.Contains(e.log.String(), "msg=planning") {
		t.Errorf("got runs %v", runs)
	}
}
