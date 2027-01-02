package server_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/server"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
	"github.com/mirceanton/gruntled/internal/ui"
	"github.com/mirceanton/gruntled/test/github"
)

// marker is what the stand-ins print as a plan and as errors. It must never be published.
const marker = "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH"

const (
	noChanges = `{"format_version": "1.2"}`
	create    = `{"format_version": "1.2", "resource_changes": [{"change": {"actions": ["create"]}}]}`
	destroy   = `{"format_version": "1.2", "resource_changes": [{"change": {"actions": ["delete"]}}]}`
)

// The private UI has no access to GitHub, so what it shows of pull requests must be saved.
func TestPullRequestsAreSaved(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "change")
	e.unit(t, "network", create)
	head := e.github.Push(t)
	e.github.SetPullRequest(1, head)
	e.github.SetForkPullRequest(2, head, false)
	e.github.SetPullRequestInto("develop", 3, head)
	before := time.Now().Truncate(time.Second)
	e.start(t)
	e.check(t, head)
	status, err := store.ReadServerStatus(e.results)
	if err != nil || status == nil {
		t.Fatalf("got %v, %v", status, err)
	}
	want := []store.OpenPullRequest{
		{Number: 1, Title: github.Title(1), Head: head},
		{Number: 2, Title: github.Title(2), Head: head, Skipped: "fork"},
		{Number: 3, Title: github.Title(3), Head: head, Skipped: "other_branch"},
	}
	if !slices.Equal(status.PullRequests, want) {
		t.Errorf("got %+v", status.PullRequests)
	}
	if status.Repo != github.Repo || status.Branch != "main" || status.PollInterval != 1 || status.RetainApplies != 90*24*60*60 || status.RetainRuns != 30*24*60*60 || status.PolledAt.Before(before) {
		t.Errorf("got %+v", status)
	}
	// The run keeps the title after the pull request is closed.
	saved, err := store.OpenRuns(e.results, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	runs := saved.Newest(10)
	if len(runs) != 1 || runs[0].Title != github.Title(1) || runs[0].Outcome() != store.Planned {
		t.Errorf("got %+v, %v", runs, err)
	}
}

// The stand-in for Terragrunt runs this test in place of OpenTofu, like Terragrunt runs gruntled.
func TestMain(m *testing.M) {
	if terragrunt.IsStandIn(os.Args) {
		fmt.Fprintln(os.Stderr, terragrunt.StandIn(os.Args))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// environment is a fake GitHub, a volume and secrets for one server. Real tools are replaced by the scripts in testdata,
// which take each unit's plan from the checkout and write what they were given to calls.
type environment struct {
	github                        *github.Server
	secrets, results, work, calls string
	log                           *syncBuffer
}

func setUp(t *testing.T) *environment {
	t.Helper()
	dir := t.TempDir()
	e := &environment{
		github:  github.Start(t, "127.0.0.1:0"),
		secrets: filepath.Join(dir, "secrets"), results: filepath.Join(dir, "results"),
		work: filepath.Join(dir, "work"), calls: filepath.Join(dir, "calls"),
		log: &syncBuffer{},
	}
	for _, dir := range []string{"secrets/terragrunt", "secrets/app", "calls", "bin"} {
		if err := os.MkdirAll(filepath.Join(filepath.Dir(e.secrets), dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e.github.NewKey(t, e.keyFile())
	e.secret(t, "AWS_SECRET_ACCESS_KEY", "first")

	bin := filepath.Join(dir, "bin")
	for _, tool := range []string{"terragrunt", "tofu"} {
		script, err := os.ReadFile(filepath.Join("testdata", tool+".sh"))
		if err != nil {
			t.Fatal(err)
		}
		// The scripts can't be told where to write through their environment, because that is what is being tested.
		script = bytes.ReplaceAll(script, []byte("@CALLS@"), []byte(e.calls))
		if err := os.WriteFile(filepath.Join(bin, tool), script, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range map[string]string{
		"PATH":                     bin + ":" + os.Getenv("PATH"),
		"GRUNTLED_REPO":            github.Repo,
		"GRUNTLED_GITHUB_APP_ID":   github.AppID,
		"GRUNTLED_GITHUB_API_URL":  e.github.URL,
		"GRUNTLED_GIT_URL":         e.github.GitURL,
		"GRUNTLED_PUBLIC_URL":      "https://gruntled.example.invalid/",
		"GRUNTLED_POLL_INTERVAL":   "20ms",
		"GRUNTLED_SECRETS_DIR":     e.secrets,
		"GRUNTLED_RESULTS_DIR":     e.results,
		"GRUNTLED_SCRATCH_DIR":     filepath.Join(dir, "scratch"),
		"GRUNTLED_WORK_DIR":        e.work,
		"GRUNTLED_CACHE_DIR":       filepath.Join(dir, "cache"),
		"GRUNTLED_STATE_DIR":       filepath.Join(dir, "state"),
		"GRUNTLED_REQUESTS_DIR":    filepath.Join(dir, "requests"),
		"GRUNTLED_METRICS_ADDRESS": "127.0.0.1:0",
		"UNRELATED_SERVER_SETTING": "must-not-reach-terragrunt",
	} {
		t.Setenv(name, value)
	}

	e.unit(t, "network", noChanges)
	e.github.Push(t)
	return e
}

func (e *environment) keyFile() string { return filepath.Join(e.secrets, "app", "private-key.pem") }

func (e *environment) secret(t *testing.T, name, value string) {
	t.Helper()
	write(t, filepath.Join(e.secrets, "terragrunt", name), value)
}

// unit sets a unit's plan in the branch that is checked out. Without a plan, the unit fails.
func (e *environment) unit(t *testing.T, name, plan string) {
	t.Helper()
	dir := filepath.Join(e.github.Work, "infrastructure", name)
	write(t, filepath.Join(dir, "plan.json"), plan)
	// The stand-in for OpenTofu applies only units with this file.
	write(t, filepath.Join(dir, "terragrunt.hcl"), "")
}

// start runs a server until the test ends or stop is called.
func (e *environment) start(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Run(ctx, e.log) }()
	stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the server failed: %v", err)
		}
	})
	t.Cleanup(func() {
		stop()
		// The log can be public.
		for _, private := range []string{filepath.Dir(e.work), e.github.URL, "infrastructure/", github.RemoteText, "fatal:", "error: "} {
			if strings.Contains(e.log.String(), private) {
				t.Errorf("the log contains %q", private)
			}
		}
		for name, text := range map[string]string{"GitHub": e.github.Received(), "the log": e.log.String()} {
			if strings.Contains(text, marker) {
				t.Errorf("%s contains the marker:\n%s", name, text)
			}
		}
		if t.Failed() {
			t.Logf("server log:\n%s", e.log)
		}
	})
	return stop
}

// check waits for the check on a commit.
func (e *environment) check(t *testing.T, commit string) github.Check {
	t.Helper()
	eventually(t, "a check on "+commit, func() bool { return len(e.github.Checks(commit)) > 0 })
	return e.github.Checks(commit)[0]
}

// runs returns the content of every run.json.
func (e *environment) runs(t *testing.T) []map[string]any {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(e.results, "runs", "[0-9]*", "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var runs []map[string]any
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var run map[string]any
		if err := json.Unmarshal(data, &run); err != nil {
			t.Fatal(err)
		}
		runs = append(runs, run)
	}
	return runs
}

func TestPlansNewPullRequestsAndCommits(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)

	e.github.Checkout(t, "feature")
	e.unit(t, "network", create)
	first := e.github.Push(t)
	e.github.SetPullRequest(189, first)
	check := e.check(t, first)
	if check.Name != "gruntled plan" || check.Conclusion != "success" || check.Output.Title != "Low risk" {
		t.Errorf("got check %+v", check)
	}
	run := e.runs(t)[0]
	id, _ := run["run_id"].(string)
	if !strings.HasSuffix(id, "Z-plan-pr189") || run["pr"] != 189.0 || run["head"] != first || run["commit"] != first[:7] {
		t.Errorf("got run %v for commit %s", run, first)
	}
	// Without this the checks for the marker would prove nothing.
	for _, file := range []string{"private/log.txt", "private/plans/network.txt"} {
		if data, err := os.ReadFile(filepath.Join(e.results, "runs", id, file)); err != nil || !strings.Contains(string(data), marker) {
			t.Errorf("%s doesn't contain the marker: %v\n%s", file, err, data)
		}
	}
	if want := "https://gruntled.example.invalid/runs/" + id; check.DetailsURL != want {
		t.Errorf("the check links to %q, want %q", check.DetailsURL, want)
	}

	e.unit(t, "network", destroy)
	second := e.github.Push(t)
	e.github.SetPullRequest(189, second)
	if check := e.check(t, second); check.Conclusion != "neutral" {
		t.Errorf("got check %+v", check)
	}

	// A commit is planned once, even by a new server.
	eventually(t, "the run to be marked", func() bool { return e.runs(t)[1]["posted_at"] != nil })
	stop()
	e.start(t)
	time.Sleep(200 * time.Millisecond)
	if runs := e.runs(t); len(runs) != 2 || len(e.github.Checks(first)) != 1 || len(e.github.Checks(second)) != 1 {
		t.Errorf("got %d runs and checks %v and %v, want one per commit", len(runs), e.github.Checks(first), e.github.Checks(second))
	}
}

// comment waits until the App's only comment on a pull request contains a text.
func (e *environment) comment(t *testing.T, pr int, text string) string {
	t.Helper()
	eventually(t, "a comment with "+text, func() bool {
		comments := e.github.Comments(pr)
		return len(comments) > 0 && strings.Contains(comments[0].Body, text)
	})
	comments := e.github.Comments(pr)
	if len(comments) != 1 {
		t.Errorf("got %d comments, want 1: %+v", len(comments), comments)
	}
	return comments[0].Body
}

func TestCommentIsUpdatedInPlace(t *testing.T) {
	e := setUp(t)
	// Neither may be changed, whatever they say. There is more than one page.
	for i := range 100 {
		e.github.AddComment(1, i%2, "<!-- gruntled plan -->")
	}
	e.github.Checkout(t, "feature")
	e.unit(t, "network", destroy)
	first := e.github.Push(t)
	e.github.SetPullRequest(1, first)
	// GitHub creates the comment, but its answer is lost.
	e.github.OnComment(func(r *http.Request) int {
		if r.Method == http.MethodPost {
			e.github.OnComment(nil)
			e.github.LoseNextAnswer()
		}
		return 0
	})
	stop := e.start(t)
	body := e.comment(t, 1, first[:7])
	for _, want := range []string{"gruntled plan: HIGH risk", "| `network` | changes | 0 | 0 | 0 | 1 |", "Full plan: https://gruntled.example.invalid/runs/"} {
		if !strings.Contains(body, want) {
			t.Errorf("%q is missing from:\n%s", want, body)
		}
	}

	e.unit(t, "network", "")
	second := e.github.Push(t)
	e.github.SetPullRequest(1, second)
	if body := e.comment(t, 1, second[:7]); !strings.Contains(body, "| `network` | failed | - | - | - | - |") {
		t.Errorf("the failed unit is missing from:\n%s", body)
	}

	// Going back to an old commit doesn't need another plan, but the comment must show its result again.
	e.github.SetPullRequest(1, first)
	e.comment(t, 1, first[:7])
	stop()
	e.start(t)
	e.unit(t, "network", create)
	third := e.github.Push(t)
	e.github.SetPullRequest(1, third)
	e.comment(t, 1, third[:7])
	if runs := e.runs(t); len(runs) != 3 {
		t.Errorf("got %d runs, want one per commit", len(runs))
	}
}

// Only what failed may be posted again.
func TestCheckAndCommentAreRetriedSeparately(t *testing.T) {
	for _, test := range []struct {
		name         string
		fail, count  func(*environment, func(*http.Request) int)
		posted       func(e *environment, commit string) int
		stillMissing func(e *environment, commit string) int
	}{
		{
			"comment fails", func(e *environment, hook func(*http.Request) int) { e.github.OnComment(hook) },
			func(e *environment, hook func(*http.Request) int) { e.github.OnCheck(hook) },
			func(e *environment, commit string) int { return len(e.github.Checks(commit)) },
			func(e *environment, _ string) int { return len(e.github.Comments(1)) },
		},
		{
			"check fails", func(e *environment, hook func(*http.Request) int) { e.github.OnCheck(hook) },
			func(e *environment, hook func(*http.Request) int) { e.github.OnComment(hook) },
			func(e *environment, _ string) int { return len(e.github.Comments(1)) },
			func(e *environment, commit string) int { return len(e.github.Checks(commit)) },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := setUp(t)
			var failed, succeeded atomic.Int32
			test.fail(e, func(*http.Request) int { failed.Add(1); return http.StatusForbidden })
			test.count(e, func(r *http.Request) int {
				if r.Method != http.MethodGet {
					succeeded.Add(1)
				}
				return 0
			})
			commit := e.open(t, 1)
			stop := e.start(t)
			eventually(t, "a few attempts", func() bool { return failed.Load() > 3 })
			eventually(t, "the other one", func() bool { return test.posted(e, commit) == 1 })
			// A restart must not forget which one is missing.
			stop()
			e.start(t)
			before := failed.Load()
			eventually(t, "another attempt", func() bool { return failed.Load() > before })
			if test.stillMissing(e, commit) != 0 || succeeded.Load() != 1 {
				t.Errorf("the one that worked was posted %d times", succeeded.Load())
			}
			test.fail(e, nil)
			eventually(t, "the one that failed", func() bool { return test.stillMissing(e, commit) == 1 })
			e.waitForPoll(t)
			if succeeded.Load() != 1 {
				t.Errorf("the one that worked was posted %d times", succeeded.Load())
			}
		})
	}
}

// Only main has the new unit, and only the pull request has the change.
func TestPlansTheMergeIntoCurrentMain(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "feature")
	e.unit(t, "network", create)
	commit := e.github.Push(t)
	e.github.Checkout(t, "main")
	e.unit(t, "added-to-main", destroy)
	e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	e.start(t)

	first := e.check(t, commit)
	for _, want := range []string{"| `network` | changes | 1 | 0 | 0 | 0 |", "| `added-to-main` | changes | 0 | 0 | 0 | 1 |"} {
		if !strings.Contains(first.Output.Summary, want) {
			t.Errorf("%q is missing from:\n%s", want, first.Output.Summary)
		}
	}

	// main moves again while the server runs.
	e.github.Checkout(t, "main")
	e.unit(t, "added-later", create)
	e.github.Push(t)
	e.github.Checkout(t, "another")
	e.touch(t)
	commit = e.github.Push(t)
	e.github.Checkout(t, "main")
	e.unit(t, "added-last", create)
	e.github.Push(t)
	e.github.SetPullRequest(2, commit)
	if second := e.check(t, commit); !strings.Contains(second.Output.Summary, "added-last") {
		t.Errorf("the plan doesn't cover current main:\n%s", second.Output.Summary)
	}
}

func TestConclusion(t *testing.T) {
	e := setUp(t)
	e.start(t)
	for i, test := range []struct{ name, plan, conclusion, title string }{
		{"no changes", noChanges, "success", "No changes"},
		{"create", create, "success", "Low risk"},
		{"destroy", destroy, "neutral", "High risk"},
		{"failed unit", "", "failure", "Not every unit was planned"},
		{"unrecognised plan", "{}", "failure", "Not every unit was planned"},
	} {
		e.github.Checkout(t, "pr"+strings.ReplaceAll(test.name, " ", "-"))
		e.unit(t, "app", test.plan)
		commit := e.github.Push(t)
		e.github.SetPullRequest(i+1, commit)
		if check := e.check(t, commit); check.Conclusion != test.conclusion || check.Output.Title != test.title {
			t.Errorf("%s: got %s with title %q, want %s with %q", test.name, check.Conclusion, check.Output.Title, test.conclusion, test.title)
		}
	}
}

// Nothing can be planned here, so there are no units to report. The reason stays private.
func TestRunsWithoutUnitsFail(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "conflict")
	e.unit(t, "network", create)
	conflict := e.github.Push(t)
	e.github.Checkout(t, "main")
	e.unit(t, "network", destroy)
	e.github.Push(t)
	e.github.SetPullRequest(1, conflict)
	e.start(t)
	checkFailed := func(commit, title string) {
		t.Helper()
		check := e.check(t, commit)
		if check.Conclusion != "failure" || check.Output.Title != title || strings.Contains(check.Output.Summary, "network") {
			t.Errorf("got check %+v", check)
		}
	}
	checkFailed(conflict, "Merge conflict")
	if body := e.comment(t, 1, conflict[:7]); !strings.Contains(body, "conflicts with the branch it targets") || strings.Contains(body, "network") {
		t.Errorf("got comment:\n%s", body)
	}
	logs, err := filepath.Glob(filepath.Join(e.results, "runs", "*-pr1", "private", "log.txt"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("got logs %v and error %v", logs, err)
	}
	if log, err := os.ReadFile(logs[0]); err != nil || !strings.Contains(string(log), "infrastructure/network/plan.json") {
		t.Errorf("the private log doesn't name the conflict: %q %v", log, err)
	}

	e.github.Checkout(t, "main")
	if err := os.RemoveAll(filepath.Join(e.github.Work, "infrastructure/network")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(e.github.Work, "infrastructure", "OTHER"), "")
	e.github.Push(t)
	e.github.Checkout(t, "no-units")
	e.touch(t)
	commit := e.github.Push(t)
	e.github.SetPullRequest(2, commit)
	checkFailed(commit, "The run failed")
}

func TestForksAreNeverPlanned(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "fork")
	e.touch(t)
	fork := e.github.Push(t)
	e.github.Checkout(t, "deleted-fork")
	e.touch(t)
	deleted := e.github.Push(t)
	e.github.Checkout(t, "own")
	e.touch(t)
	own := e.github.Push(t)
	e.github.SetForkPullRequest(1, fork, false)
	e.github.SetForkPullRequest(2, deleted, true)
	e.github.SetPullRequest(3, own)
	stop := e.start(t)
	e.check(t, own)
	for _, commit := range []string{fork, deleted} {
		check := e.check(t, commit)
		if check.Name != "gruntled plan" || check.Conclusion != "neutral" || check.Output.Title != "Not planned" || check.DetailsURL != "" {
			t.Errorf("got check %+v", check)
		}
		// Fetching a commit names it in the body of a request to the remote.
		if strings.Contains(e.github.Received(), "want "+commit) {
			t.Errorf("%s was fetched", commit)
		}
	}
	if !strings.Contains(e.github.Received(), "want "+own) {
		t.Error("the search for fetched commits proves nothing")
	}
	if runs := e.runs(t); len(runs) != 1 || runs[0]["head"] != own {
		t.Errorf("got runs %v, want only %s", runs, own)
	}
	if comments := slices.Concat(e.github.Comments(1), e.github.Comments(2)); len(comments) > 0 {
		t.Errorf("got comments %+v", comments)
	}
	e.comment(t, 3, own[:7])
	e.checkPostsNothing(t, stop)
}

// checkPostsNothing checks that neither this server nor the next one posts anything that was posted before.
func (e *environment) checkPostsNothing(t *testing.T, stop func()) {
	t.Helper()
	e.waitForAnswers(t)
	posts := func() int {
		received := e.github.Received()
		// Each poll also looks for comments that ask for a retry.
		return strings.Count(received, "/check-runs") + strings.Count(received, "/comments") - strings.Count(received, "/issues/comments?")
	}
	before := posts()
	e.waitForPoll(t)
	stop()
	e.start(t)
	e.waitForPoll(t)
	if after := posts(); after != before {
		t.Errorf("%d requests were made to post again what was posted before", after-before)
	}
}

// waitForAnswers waits until the server has nothing left to post.
func (e *environment) waitForAnswers(t *testing.T) {
	t.Helper()
	posts := func() int { return strings.Count(e.log.String(), "msg=\"posted the") }
	for before := -1; before != posts(); {
		before = posts()
		e.waitForPoll(t)
		e.waitForPoll(t)
	}
}

// waitForCommentSearch waits until the server looks for an old comment. It does that after posting the check, and says nothing if there is
// none.
func (e *environment) waitForCommentSearch(t *testing.T) {
	t.Helper()
	eventually(t, "the search for a comment", func() bool {
		return regexp.MustCompile(`/issues/\d+/comments\?`).MatchString(e.github.Received())
	})
}

// A check belongs to a commit, so a fork's check would hide that of a pull request with the same commit.
func TestForkCannotHideACheck(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "own")
	e.unit(t, "network", "")
	own := e.github.Push(t)
	e.github.SetForkPullRequest(1, own, false)
	e.github.SetPullRequest(2, own)
	e.start(t)
	e.check(t, own)
	e.waitForAnswers(t)
	if checks := e.github.Checks(own); len(checks) != 1 || checks[0].Conclusion != "failure" {
		t.Errorf("got checks %+v", checks)
	}
}

// GitHub shows only the newest check of a commit. The pull request that failed isn't open while the fork's is answered.
func TestForkCannotHideAnEarlierCheck(t *testing.T) {
	for _, forget := range []bool{false, true} {
		e := setUp(t)
		e.github.Checkout(t, "own")
		e.unit(t, "network", "")
		commit := e.github.Push(t)
		e.github.SetPullRequest(1, commit)
		stop := e.start(t)
		e.check(t, commit)
		e.waitForAnswers(t)
		e.github.ClosePullRequest(1)
		e.waitForPoll(t)
		stop()
		if forget {
			for _, dir := range []string{filepath.Join(filepath.Dir(e.work), "state", "pull-requests.json"), e.results} {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			}
		}
		e.github.SetForkPullRequest(2, commit, false)
		e.start(t)
		// Another fork shows that forks are answered.
		e.github.Checkout(t, "fork")
		other := e.github.Push(t)
		e.github.SetForkPullRequest(3, other, false)
		e.check(t, other)
		e.waitForAnswers(t)
		if checks := e.github.Checks(commit); len(checks) != 1 || checks[0].Conclusion != "failure" {
			t.Errorf("everything forgotten: %t: got checks %+v", forget, checks)
		}
	}
}

// Anyone can open many of them, and GitHub limits the number of requests.
func TestForksNeedFewRequests(t *testing.T) {
	e := setUp(t)
	const forks = 20
	e.github.Checkout(t, "fork")
	for number := range forks {
		e.github.SetForkPullRequest(number+1, e.github.Push(t), false)
	}
	t.Setenv("GRUNTLED_POLL_INTERVAL", "1h")
	e.start(t)
	eventually(t, "the checks", func() bool { return strings.Count(e.log.String(), "posted the check") == forks })
	time.Sleep(100 * time.Millisecond)
	received := e.github.Received()
	if lists, comments := strings.Count(received, "/pulls?"), strings.Count(received, "/comments"); lists != 1 || comments != 0 {
		t.Errorf("listed pull requests %d times and used comments %d times, want 1 and 0", lists, comments)
	}
}

// Without its records, the server can't know whether there is an old comment. It looks once and then remembers.
func TestCommentIsLookedForOnce(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "docs")
	docs := func() string {
		t.Helper()
		write(t, filepath.Join(e.github.Work, "README.md"), rand.Text())
		commit := e.github.Push(t)
		e.github.SetPullRequest(1, commit)
		e.check(t, commit)
		e.waitForAnswers(t)
		return commit
	}
	stop := e.start(t)
	docs()
	e.waitForCommentSearch(t)
	docs()
	if lists := strings.Count(e.github.Received(), "/comments?"); lists != 1 {
		t.Errorf("looked for a comment %d times, want 1", lists)
	}
	if strings.Contains(e.log.String(), "posted the comment") {
		t.Error("the log mentions a comment that nobody posted")
	}

	// GitHub creates the comment, but the server stops before it knows.
	e.unit(t, "network", destroy)
	e.github.OnComment(func(r *http.Request) int {
		if r.Method == http.MethodPost {
			e.github.LoseNextAnswer()
			e.github.OnComment(func(*http.Request) int { return http.StatusServiceUnavailable })
		}
		return 0
	})
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	e.comment(t, 1, "HIGH risk")
	stop()
	e.github.OnComment(nil)
	if err := os.RemoveAll(filepath.Join(e.github.Work, "infrastructure", "network")); err != nil {
		t.Fatal(err)
	}
	e.unit(t, "network", noChanges)
	stop = e.start(t)
	last := docs()
	e.comment(t, 1, last[:7])
	stop()

	// The same if the file is lost.
	if err := os.Remove(filepath.Join(filepath.Dir(e.work), "state", "pull-requests.json")); err != nil {
		t.Fatal(err)
	}
	e.start(t)
	last = docs()
	e.comment(t, 1, last[:7])
}

// Neither needs anything that Terragrunt does.
func TestAnswerWithoutPlanNeedsNoSecrets(t *testing.T) {
	e := setUp(t)
	if err := os.RemoveAll(filepath.Join(e.secrets, "terragrunt")); err != nil {
		t.Fatal(err)
	}
	e.github.Checkout(t, "docs")
	write(t, filepath.Join(e.github.Work, "README.md"), "new")
	docs := e.github.Push(t)
	e.github.SetPullRequest(1, docs)
	planned := e.open(t, 2)
	e.start(t)
	if check := e.check(t, docs); check.Output.Title != "No infrastructure changes" {
		t.Errorf("got check %+v", check)
	}
	e.waitForAnswers(t)
	if checks, runs := e.github.Checks(planned), e.runs(t); len(checks) > 0 || len(runs) > 0 {
		t.Errorf("got checks %+v and runs %v", checks, runs)
	}
}

func TestLinkOnTheWayToAPattern(t *testing.T) {
	e := setUp(t)
	t.Setenv("GRUNTLED_INFRA_PATHS", "root.hcl,modules/**/*.tf")
	write(t, filepath.Join(e.github.Work, "shared", "net", "main.tf"), "old")
	write(t, filepath.Join(e.github.Work, "shared", "other", "main.tf"), "old")
	write(t, filepath.Join(e.github.Work, "modules", "README.md"), "")
	link := filepath.Join(e.github.Work, "modules", "net")
	if err := os.Symlink("../shared/net", link); err != nil {
		t.Fatal(err)
	}
	e.github.Push(t)
	e.start(t)
	e.github.Checkout(t, "behind")
	write(t, filepath.Join(e.github.Work, "shared", "net", "main.tf"), "new")
	behind := e.github.Push(t)
	e.github.SetPullRequest(1, behind)
	e.github.Checkout(t, "link")
	if err := errors.Join(os.Remove(link), os.Symlink("../shared/other", link)); err != nil {
		t.Fatal(err)
	}
	changed := e.github.Push(t)
	e.github.SetPullRequest(2, changed)
	for _, commit := range []string{behind, changed} {
		if check := e.check(t, commit); check.Output.Title != "No changes" {
			t.Errorf("got check %+v", check)
		}
	}
}

func TestPullRequestWithoutInfrastructureChanges(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "docs")
	write(t, filepath.Join(e.github.Work, "README.md"), "new")
	docs := e.github.Push(t)
	e.github.SetPullRequest(1, docs)
	stop := e.start(t)
	check := e.check(t, docs)
	if check.Name != "gruntled plan" || check.Conclusion != "success" || check.Output.Title != "No infrastructure changes" || check.DetailsURL != "" {
		t.Errorf("got check %+v", check)
	}
	e.waitForCommentSearch(t)
	e.checkPostsNothing(t, stop)
	if runs, comments := e.runs(t), e.github.Comments(1); len(runs) > 0 || len(comments) > 0 {
		t.Errorf("got runs %v and comments %+v", runs, comments)
	}

	// A comment about an earlier commit must not stay.
	e.unit(t, "network", destroy)
	changed := e.github.Push(t)
	e.github.SetPullRequest(1, changed)
	e.comment(t, 1, "HIGH risk")
	e.unit(t, "network", noChanges)
	reverted := e.github.Push(t)
	e.github.SetPullRequest(1, reverted)
	if body := e.comment(t, 1, reverted[:7]); !strings.Contains(body, "No infrastructure changes") || strings.Contains(body, "HIGH") {
		t.Errorf("got comment:\n%s", body)
	}
}

// Files outside the working directory can matter too. main has moved since, which isn't the pull request's change.
func TestInfraPathsSetting(t *testing.T) {
	e := setUp(t)
	t.Setenv("GRUNTLED_INFRA_PATHS", "root.hcl")
	e.github.Checkout(t, "module")
	write(t, filepath.Join(e.github.Work, "modules", "app", "main.tf"), "")
	module := e.github.Push(t)
	e.github.Checkout(t, "main")
	e.unit(t, "added-to-main", create)
	e.github.Push(t)
	e.github.SetPullRequest(1, module)
	stop := e.start(t)
	if check := e.check(t, module); check.Output.Title != "No infrastructure changes" {
		t.Errorf("got check %+v", check)
	}
	e.waitForAnswers(t)
	skipped := func() string {
		status, err := store.ReadServerStatus(e.results)
		if err != nil || status == nil || len(status.PullRequests) != 1 {
			t.Fatalf("got %+v, %v", status, err)
		}
		return string(status.PullRequests[0].Skipped)
	}
	eventually(t, "the private UI to be told", func() bool { return skipped() == "no_infrastructure_changes" })
	stop()

	// The old answer isn't valid with another setting.
	t.Setenv("GRUNTLED_INFRA_PATHS", "root.hcl,modules/**")
	stop = e.start(t)
	e.comment(t, 1, "added-to-main")
	stop()

	// Once there is a plan, the first answer doesn't come back with the first setting.
	t.Setenv("GRUNTLED_INFRA_PATHS", "root.hcl")
	stop = e.start(t)
	e.waitForPoll(t)
	stop()
	if skipped() != "" {
		t.Errorf("got %q for a pull request with a plan", skipped())
	}

	// A file that can't be read must not stop the server either.
	write(t, filepath.Join(filepath.Dir(e.work), "state", "pull-requests.json"), "{")
	e.start(t)
	eventually(t, "the comment to be posted again", func() bool { return strings.Count(e.log.String(), "posted the comment") > 1 })
	e.comment(t, 1, "added-to-main")
	if runs := e.runs(t); len(runs) != 1 {
		t.Errorf("got runs %v", runs)
	}
}

func TestRemovedUnits(t *testing.T) {
	e := setUp(t)
	e.unit(t, "old", noChanges)
	for _, name := range []string{"old", "network"} {
		write(t, filepath.Join(e.github.Work, "infrastructure", name, "terragrunt.hcl"), "")
	}
	e.github.Push(t)
	e.github.Checkout(t, "remove")
	if err := os.RemoveAll(filepath.Join(e.github.Work, "infrastructure", "old")); err != nil {
		t.Fatal(err)
	}
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	e.start(t)
	const note = "**1 unit removed, resources not destroyed:** `old`"
	e.comment(t, 1, note)
	if check := e.check(t, commit); !strings.Contains(check.Output.Summary, note) || check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}

	// A run that fails before its units are known must not lose the note.
	if err := os.RemoveAll(filepath.Join(e.github.Work, "infrastructure")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(e.github.Work, "infrastructure", "OTHER"), "")
	commit = e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	if body := e.comment(t, 1, commit[:7]); !strings.Contains(body, "The run failed") ||
		!strings.Contains(body, "**2 units removed, resources not destroyed:** `network`, `old`") {
		t.Errorf("got comment:\n%s", body)
	}
}

// GitHub lists at most 100 pull requests at a time.
func TestManyPullRequests(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "own")
	e.touch(t)
	own := e.github.Push(t)
	for number := range 100 {
		e.github.SetForkPullRequest(number+1, own, false)
	}
	e.github.SetPullRequest(101, own)
	e.start(t)
	e.check(t, own)
}

func TestTerragruntEnvironment(t *testing.T) {
	e := setUp(t)
	e.secret(t, "TF_ENCRYPTION", "line one\nline two\n")
	e.secret(t, "PATH", "/not/this")
	// These would replace or hide what is planned.
	e.secret(t, "TG_FILTER", "!./network")
	e.secret(t, "TF_DATA_DIR", "/old")
	// How Kubernetes mounts a secret.
	write(t, filepath.Join(e.secrets, "terragrunt", "..data", "HIDDEN"), "not a variable")
	if err := os.Symlink(filepath.Join("..data", "HIDDEN"), filepath.Join(e.secrets, "terragrunt", "LINKED")); err != nil {
		t.Fatal(err)
	}
	e.github.Checkout(t, "feature")
	e.touch(t)
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	e.start(t)
	e.check(t, commit)

	key, err := os.ReadFile(e.keyFile())
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(e.calls, "*-t*"))
	if err != nil {
		t.Fatal(err)
	}
	// Two versions before the plan and again during it, the plan, the one that OpenTofu makes, finding the units and
	// showing the plan.
	if len(files) != 8 {
		t.Errorf("got %d calls, want 8: %v", len(files), files)
	}
	standIns := 0
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		got := string(data)
		var names []string
		for line := range strings.Lines(got) {
			// The shell that runs the stand-ins adds the first three.
			if name, _, ok := strings.Cut(line, "="); ok && !slices.Contains([]string{"PWD", "SHLVL", "_", "OLDPWD"}, name) {
				names = append(names, name)
			}
		}
		if marked := strings.Contains(got, "GRUNTLED_STAND_IN=1\n"); marked {
			standIns++
			names = slices.DeleteFunc(names, func(name string) bool { return name == "GRUNTLED_STAND_IN" })
		}
		slices.Sort(names)
		want := []string{
			"AWS_SECRET_ACCESS_KEY", "HOME", "LINKED", "PATH", "TF_ENCRYPTION",
			"TG_NON_INTERACTIVE", "TG_NO_COLOR", "TG_PROVIDER_CACHE_DIR",
		}
		if !slices.Equal(names, want) {
			t.Errorf("%s got variables %v, want %v", filepath.Base(file), names, want)
		}
		for _, want := range []string{"AWS_SECRET_ACCESS_KEY=first\n", "TF_ENCRYPTION=line one\nline two\n", "PATH=" + os.Getenv("PATH") + "\n"} {
			if !strings.Contains(got, want) {
				t.Errorf("%s lacks %q:\n%s", filepath.Base(file), want, got)
			}
		}
		if strings.Contains(got, "PRIVATE KEY") || strings.Contains(got, strings.Split(string(key), "\n")[1]) ||
			strings.Contains(got, "fake-installation-token") {
			t.Errorf("%s got the App's credentials", filepath.Base(file))
		}
	}
	// Terragrunt starts OpenTofu only through gruntled.
	if standIns != 1 {
		t.Errorf("%d calls came through gruntled, want 1", standIns)
	}
}

func TestReplacedSecretsAreUsed(t *testing.T) {
	e := setUp(t)
	e.start(t)
	e.github.Checkout(t, "feature")
	e.touch(t)
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	e.check(t, commit)
	if tokens := e.github.Tokens(); tokens != 1 {
		t.Errorf("signed in %d times, want once", tokens)
	}

	// The old key and its token stop working.
	e.github.NewKey(t, e.keyFile())
	e.secret(t, "AWS_SECRET_ACCESS_KEY", "second")
	if err := os.RemoveAll(e.calls); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(e.calls, 0o700); err != nil {
		t.Fatal(err)
	}
	e.touch(t)
	commit = e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	e.check(t, commit)
	files, err := filepath.Glob(filepath.Join(e.calls, "*-terragrunt"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no calls: %v", err)
	}
	for _, file := range files {
		if data, err := os.ReadFile(file); err != nil || !strings.Contains(string(data), "AWS_SECRET_ACCESS_KEY=second\n") {
			t.Errorf("Terragrunt got an old secret: %v\n%s", err, data)
		}
	}

	// GitHub can also end a token early.
	e.github.RevokeToken()
	e.touch(t)
	commit = e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	e.check(t, commit)
}

// The plan must not be repeated, even if the server restarts before GitHub is back.
func TestResultIsPostedOnceGitHubIsBack(t *testing.T) {
	e := setUp(t)
	hold := filepath.Join(e.calls, "hold")
	write(t, hold, "")
	e.github.Checkout(t, "feature")
	e.unit(t, "network", destroy)
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	stop := e.start(t)
	eventually(t, "the plan", func() bool { return exists(filepath.Join(e.calls, "started")) })
	e.github.OnCheck(func(*http.Request) int { return http.StatusServiceUnavailable })
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a failed post", func() bool { return strings.Contains(e.log.String(), "will be posted later") })
	e.github.SetDown(true)
	e.github.OnCheck(nil)
	run := e.runs(t)[0]
	if run["status"] != "succeeded" || run["posted_at"] != nil {
		t.Errorf("got run %v", run)
	}
	stop()

	e.start(t)
	time.Sleep(100 * time.Millisecond)
	e.github.SetDown(false)
	if check := e.check(t, commit); check.Conclusion != "neutral" {
		t.Errorf("got check %+v", check)
	}
	eventually(t, "the run to be marked", func() bool { return e.runs(t)[0]["posted_at"] != nil })
	if runs := e.runs(t); len(runs) != 1 {
		t.Errorf("the commit was planned %d times", len(runs))
	}
}

// touch changes a file that plans read, without changing any plan.
func (e *environment) touch(t *testing.T) {
	t.Helper()
	write(t, filepath.Join(e.github.Work, "infrastructure", "touched"), rand.Text())
}

// open pushes a commit that changes no plan on a new branch and opens a pull request for it.
func (e *environment) open(t *testing.T, number int) (commit string) {
	t.Helper()
	e.github.Checkout(t, fmt.Sprintf("open-%d", number))
	e.touch(t)
	commit = e.github.Push(t)
	e.github.SetPullRequest(number, commit)
	return commit
}

// What a git that was killed can leave behind must not stop later plans.
func TestLeftoversOfKilledGit(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	e.check(t, e.open(t, 1))
	repo := filepath.Join(e.work, "repo.git")
	for i, test := range []struct {
		name  string
		leave func()
	}{
		{"checkout", func() {
			write(t, filepath.Join(repo, "worktrees", "plan", "locked"), "initializing")
			if err := os.RemoveAll(filepath.Join(e.work, "plan")); err != nil {
				t.Fatal(err)
			}
		}},
		{"lock files", func() {
			for _, file := range []string{"HEAD", "config", "packed-refs", "shallow", "refs/heads/main", "objects/info/commit-graph"} {
				write(t, filepath.Join(repo, file+".lock"), "")
			}
		}},
		{"empty config", func() { write(t, filepath.Join(repo, "config"), "") }},
		{"broken config", func() { write(t, filepath.Join(repo, "config"), "[core") }},
		{"empty objects", func() {
			// Every object, so it includes those of main and of pull requests.
			err := filepath.WalkDir(filepath.Join(repo, "objects"), func(path string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				if err := os.Chmod(path, 0o600); err != nil {
					return err
				}
				return os.Truncate(path, 0)
			})
			if err != nil {
				t.Fatal(err)
			}
		}},
		{"half-created repo", func() {
			if err := os.RemoveAll(repo); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(repo, "HEAD"), "")
			write(t, filepath.Join(repo, "config.lock"), "")
		}},
	} {
		t.Log(test.name)
		stop()
		test.leave()
		commit := e.open(t, i+2)
		stop = e.start(t)
		e.check(t, commit)
	}
}

// A plan that was killed can't delete what it downloaded, and part of that can be read-only.
func TestDownloadsDoNotBuildUp(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	e.check(t, e.open(t, 1))
	cache := filepath.Join(e.work, "plan", "infrastructure", ".terragrunt-cache")
	for number := range 2 {
		stop()
		// What an earlier plan left.
		module := filepath.Join(cache, "gruntled-1", "module")
		write(t, filepath.Join(module, "file"), "")
		if err := os.Chmod(module, 0o500); err != nil {
			t.Fatal(err)
		}
		commit := e.open(t, number+2)
		stop = e.start(t)
		if check := e.check(t, commit); check.Conclusion != "success" {
			t.Errorf("got check %+v", check)
		}
		if exists(cache) {
			t.Error("downloads were left behind")
		}
	}
}

// The server never fetches submodules, so nobody knows which units are in one.
func TestSubmoduleIsUnknown(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "submodule")
	for _, args := range [][]string{
		{"config", "--file", ".gitmodules", "submodule.sub.path", "infrastructure/sub"},
		{"config", "--file", ".gitmodules", "submodule.sub.url", "https://example.invalid/sub.git"},
		{"update-index", "--add", "--cacheinfo", "160000," + strings.Repeat("a", 40) + ",infrastructure/sub"},
	} {
		if output, err := exec.Command("git", append([]string{"-C", e.github.Work}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, output)
		}
	}
	// Without it, git add would remove the submodule from the index.
	if err := os.Mkdir(filepath.Join(e.github.Work, "infrastructure", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	e.start(t)
	check := e.check(t, commit)
	if check.Conclusion != "failure" || !strings.Contains(check.Output.Summary, "| `sub` | unknown | - |") ||
		!strings.Contains(check.Output.Summary, "1 unit has no changes") {
		t.Errorf("got check %+v", check)
	}
}

// These come from the pull request, so it fails right away. What is wrong stays private.
func TestProjectThatCannotBePlanned(t *testing.T) {
	for _, test := range []struct {
		name string
		// change breaks the project in the directory it is given.
		change func(t *testing.T, project string)
		want   string
	}{
		{"excludes file", func(t *testing.T, project string) {
			write(t, filepath.Join(project, ".terragrunt-excludes"), "network")
		}, ".terragrunt-excludes"},
		{"unit and stack in one directory", func(t *testing.T, project string) {
			write(t, filepath.Join(project, "network", "terragrunt.hcl"), "")
			write(t, filepath.Join(project, "network", "terragrunt.stack.hcl"), "")
		}, "contains both"},
		{"no place for downloads", func(t *testing.T, project string) {
			write(t, filepath.Join(project, ".terragrunt-cache"), "")
		}, "directory for downloads"},
		{"link to itself", func(t *testing.T, project string) {
			if err := errors.Join(os.RemoveAll(project), os.Symlink(filepath.Base(project), project)); err != nil {
				t.Fatal(err)
			}
		}, "working directory can't be read"},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := setUp(t)
			e.github.Checkout(t, "broken")
			test.change(t, filepath.Join(e.github.Work, "infrastructure"))
			commit := e.github.Push(t)
			e.github.SetPullRequest(1, commit)
			e.start(t)
			if check := e.check(t, commit); check.Conclusion != "failure" || strings.Contains(check.Output.Summary, test.want) {
				t.Errorf("got check %+v", check)
			}
			if log := e.log.String(); strings.Contains(log, "could not update") || strings.Contains(log, test.want) {
				t.Errorf("it was tried again, or the log says why:\n%s", log)
			}
			logs, err := filepath.Glob(filepath.Join(e.results, "runs", "*", "private", "log.txt"))
			if err != nil || len(logs) != 1 {
				t.Fatalf("got logs %v and error %v", logs, err)
			}
			if log, err := os.ReadFile(logs[0]); err != nil || !strings.Contains(string(log), test.want) {
				t.Errorf("the private log doesn't say why: %q %v", log, err)
			}
		})
	}
}

// Docker kills a container after 10 seconds.
func TestStopsWhileGitIsStalled(t *testing.T) {
	e := setUp(t)
	e.open(t, 1)
	e.github.StallGit(true)
	stop := e.start(t)
	eventually(t, "a fetch", func() bool { return strings.Contains(e.github.Received(), "GET /git/") })
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	stop()
	if took := time.Since(start); took > 6*time.Second {
		t.Errorf("it took %v to stop", took)
	}
}

func TestChecksAreUpdatedInPlace(t *testing.T) {
	e := setUp(t)
	commit := e.open(t, 1)
	// Another App's check must be left alone, even one that claims to be for the same run. There is more than one page.
	for range 100 {
		e.github.AddCheck(github.Check{Name: "gruntled plan", HeadSHA: commit})
	}
	own := func() (own []github.Check) {
		for _, check := range e.github.Checks(commit) {
			if fmt.Sprint(check.App.ID) == github.AppID {
				own = append(own, check)
			}
		}
		return own
	}
	posted := func() bool {
		runs := e.runs(t)
		return len(runs) == 1 && runs[0]["posted_at"] != nil
	}

	// GitHub creates the check, but its answer is lost.
	e.github.LoseNextAnswer()
	stop := e.start(t)
	eventually(t, "the check", posted)
	if checks := own(); len(checks) != 1 {
		t.Errorf("after a lost answer there are %d checks, want 1", len(checks))
	}

	// The server stops after posting the check, but before recording that.
	stop()
	files, err := filepath.Glob(filepath.Join(e.results, "runs", "[0-9]*", "run.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("got runs %v and error %v", files, err)
	}
	run := e.runs(t)[0]
	e.github.AddCheck(github.Check{Name: "gruntled plan", HeadSHA: commit, ExternalID: run["run_id"].(string)})
	delete(run, "posted_at")
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	write(t, files[0], string(data))
	e.start(t)
	eventually(t, "the check to be posted again", posted)
	if checks := own(); len(checks) != 1 || checks[0].ExternalID != run["run_id"] || checks[0].Conclusion != "success" {
		t.Errorf("after a restart the checks are %+v, want 1", checks)
	}
}

const backingOff = "GitHub is unavailable, waiting"

// A pull request with a problem of its own must not make the others wait.
func TestPollingBacksOffOnlyWithoutGitHub(t *testing.T) {
	e := setUp(t)
	e.github.SetPullRequest(1, strings.Repeat("d", 40))
	e.start(t)
	eventually(t, "two attempts", func() bool { return strings.Count(e.log.String(), "could not update") > 1 })
	if strings.Contains(e.log.String(), backingOff) {
		t.Error("polling slowed down because of one pull request")
	}
	e.check(t, e.open(t, 2))

	e.github.SetDown(true)
	eventually(t, "polling to slow down", func() bool { return strings.Contains(e.log.String(), backingOff) })
}

// The list of pull requests still works, so new commits must be noticed as fast as ever.
func TestPollingGoesOnWithoutGitRemote(t *testing.T) {
	e := setUp(t)
	t.Setenv("GRUNTLED_GIT_URL", "http://127.0.0.1:1/nothing-listens-here.git")
	e.open(t, 1)
	e.start(t)
	eventually(t, "a few attempts", func() bool { return strings.Count(e.log.String(), "could not update") > 4 })
	if strings.Contains(e.log.String(), backingOff) {
		t.Error("polling slowed down")
	}
	if runs := e.runs(t); len(runs) > 0 {
		t.Errorf("got runs %v", runs)
	}
}

func TestPullRequestThatCanNeverBeCheckedOut(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "long-name")
	commit := e.github.PushFile(t, "infrastructure/"+strings.Repeat("x", 300))
	e.github.SetPullRequest(1, commit)
	e.start(t)
	if check := e.check(t, commit); check.Conclusion != "failure" || check.Output.Title != "The run failed" {
		t.Errorf("got check %+v", check)
	}
	logs, err := filepath.Glob(filepath.Join(e.results, "runs", "*", "private", "log.txt"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("got logs %v and error %v", logs, err)
	}
	if log, err := os.ReadFile(logs[0]); err != nil || !strings.Contains(string(log), "File name too long") {
		t.Errorf("the private log doesn't say why: %q %v", log, err)
	}
	if strings.Contains(e.log.String(), "xxx") {
		t.Error("the server's log names the file")
	}
}

// A problem on this machine says nothing about the pull request, however long it lasts.
func TestLocalProblemsAreRetried(t *testing.T) {
	unusable := func(dir func(*environment) string) func(*testing.T, *environment) func() {
		return func(t *testing.T, e *environment) func() {
			path := dir(e)
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, 0o500); err != nil {
				t.Fatal(err)
			}
			repair := func() { _ = os.Chmod(path, 0o700) }
			t.Cleanup(repair)
			return repair
		}
	}
	secret := func(name, value string) func(*testing.T, *environment) func() {
		return func(t *testing.T, e *environment) func() {
			e.secret(t, name, value)
			return func() {
				if err := os.Remove(filepath.Join(e.secrets, "terragrunt", name)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	missing := func(tool string) func(*testing.T, *environment) func() {
		return func(t *testing.T, e *environment) func() {
			path := filepath.Join(filepath.Dir(e.work), "bin", tool)
			script, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			replace := func(script string) {
				// A running script can't be overwritten.
				if err := errors.Join(os.WriteFile(path+".new", []byte(script), 0o700), os.Rename(path+".new", path)); err != nil {
					t.Fatal(err)
				}
			}
			replace("#!/bin/sh\nexit 127\n")
			return func() { replace(string(script)) }
		}
	}
	for _, test := range []struct {
		name string
		// fail breaks something until repair is called.
		fail func(t *testing.T, e *environment) (repair func())
	}{
		{"work", unusable(func(e *environment) string { return e.work })},
		{"results", unusable(func(e *environment) string { return e.results })},
		{"scratch", unusable(func(e *environment) string { return filepath.Join(filepath.Dir(e.work), "scratch") })},
		{"cache", unusable(func(e *environment) string { return filepath.Join(filepath.Dir(e.work), "cache") })},
		{"terragrunt", missing("terragrunt")},
		{"tofu", missing("tofu")},
		{"setting for unit files", secret("TG_CONFIG", "other.hcl")},
		{"setting for part of a plan", secret("TF_CLI_ARGS_plan", "-target=a.b")},
		{"full volume", func(t *testing.T, e *environment) func() {
			fill(t, func(string) bool { return true })
			return func() { fill(t, func(string) bool { return false }) }
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := setUp(t)
			commit := e.open(t, 1)
			repair := test.fail(t, e)
			e.start(t)
			eventually(t, "many attempts", func() bool { return strings.Count(e.log.String(), "could not update") > 7 })
			if len(e.github.Checks(commit)) > 0 || strings.Contains(e.log.String(), backingOff) {
				t.Errorf("got checks %v and log\n%s", e.github.Checks(commit), e.log)
			}
			repair()
			if check := e.check(t, commit); check.Conclusion != "success" {
				t.Errorf("got check %+v", check)
			}
			if runs := e.runs(t); len(runs) != 1 {
				t.Errorf("got runs %v, want one", runs)
			}
		})
	}
}

var full atomic.Pointer[func(dir string) bool]

func init() {
	real := disk.Free
	disk.Free = func(dir string) (uint64, error) {
		if isFull := full.Load(); isFull != nil && (*isFull)(dir) {
			return 0, nil
		}
		return real(dir)
	}
}

// fill makes volumes look full until the test ends.
func fill(t *testing.T, isFull func(dir string) bool) {
	t.Helper()
	full.Store(&isFull)
	t.Cleanup(func() { full.Store(nil) })
}

// These start only once a pull request is being planned, so it could be to blame. They are tried again, but not forever.
func TestProblemsDuringAPlan(t *testing.T) {
	// shim replaces git with a script that runs commands for one of its subcommands.
	shim := func(subcommand, commands string) func(*testing.T, *environment) {
		return func(t *testing.T, e *environment) {
			real, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			script := fmt.Sprintf("#!/bin/sh\nif [ -e %q ]; then case \"$*\" in *%q*) %s ;; esac; fi\nexec %q \"$@\"\n",
				filepath.Join(e.calls, "broken"), subcommand, commands, real)
			if err := os.WriteFile(filepath.Join(filepath.Dir(e.work), "bin", "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	nothing := func(*testing.T, *environment) {}
	for _, test := range []struct {
		name string
		// Before the plan, prepare makes git fail, or broken makes the stand-in for Terragrunt fail, as long as broken exists.
		prepare func(*testing.T, *environment)
		broken  string
	}{
		{"git was killed", shim("worktree add", "kill -9 $$"), ""},
		{"a child of git was killed", shim("worktree add", "exit 137"), ""},
		{"git can't list submodules", shim("ls-files --stage", "echo fatal: "+marker+" >&2; exit 128"), ""},
		{"git was killed while listing submodules", shim("ls-files --stage", "kill -9 $$"), ""},
		{"Terragrunt was killed", nothing, "kill -9 $$"},
		{"no stand-in for OpenTofu", func(t *testing.T, e *environment) {
			// Only a run has a directory there, and this takes the place of the one for the stand-in.
			write(t, filepath.Join(e.calls, "version"), fmt.Sprintf(
				"if [ -e %q ]; then for run in %q/*-pr1; do [ ! -d \"$run\" ] || mkdir \"$run/bin\"; done; fi",
				filepath.Join(e.calls, "broken"), filepath.Join(filepath.Dir(e.work), "scratch")))
		}, ""},
		{"the volume filled up", func(t *testing.T, e *environment) {
			fill(t, func(string) bool { return exists(filepath.Join(e.calls, "full")) })
		}, `touch "$calls/full"; sleep 0.2; rm "$calls/full"; exit 1`},
	} {
		for _, lasting := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, lasting: %t", test.name, lasting), func(t *testing.T) {
				e := setUp(t)
				test.prepare(t, e)
				broken := filepath.Join(e.calls, "broken")
				write(t, broken, test.broken)
				commit := e.open(t, 1)
				e.start(t)
				eventually(t, "an attempt", func() bool { return strings.Contains(e.log.String(), "could not update") })
				if len(e.github.Checks(commit)) > 0 {
					t.Error("the pull request was blamed right away")
				}
				want := "failure"
				if !lasting {
					want = "success"
					if err := os.Remove(broken); err != nil {
						t.Fatal(err)
					}
				}
				check := e.check(t, commit)
				if check.Conclusion != want || (check.Output.Title == "Gave up") != lasting {
					t.Errorf("got %s, want %s: %+v", check.Conclusion, want, check)
				}
				if lasting && !strings.HasPrefix(check.Output.Summary, "gruntled gave up after 5 attempts, so nothing was planned. Push a new commit or comment `/gruntled-retry` to try again.\n\nDetails: ") {
					t.Errorf("the check says something else:\n%s", check.Output.Summary)
				}
				if attempts := strings.Count(e.log.String(), "msg=planning"); lasting && attempts != 5 {
					t.Errorf("got %d attempts, want 5", attempts)
				}
				if runs := e.runs(t); len(runs) != 1 {
					t.Errorf("got runs %v, want one", runs)
				}
				// The run belongs to the last attempt, whose log tells the owner what went wrong.
				logs, err := filepath.Glob(filepath.Join(filepath.Dir(e.work), "results", "runs", "*", "private", "log.txt"))
				if err != nil || len(logs) == 0 {
					t.Errorf("the run has no log: %v", err)
				}
				for _, file := range logs {
					if data, err := os.ReadFile(file); err != nil || strings.Contains(string(data), "The last one never ended") {
						t.Errorf("%s: %v\n%s", file, err, data)
					}
				}
			})
		}
	}
}

// Names in a pull request must not decide who is to blame.
func TestMisleadingFileName(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "misleading")
	commit := e.github.PushFile(t, "infrastructure/out of memory/unable to write/No space left on device/"+strings.Repeat("x", 300))
	e.github.SetPullRequest(1, commit)
	e.start(t)
	if check := e.check(t, commit); check.Conclusion != "failure" {
		t.Errorf("got check %+v", check)
	}
	if strings.Contains(e.log.String(), "could not update") {
		t.Error("it was tried more than once")
	}
}

// Nobody can tell why a download fails, so only an outage that also affects the branch excuses the commit.
func TestCommitThatCannotBeDownloaded(t *testing.T) {
	attempts := func(e *environment) int { return strings.Count(e.log.String(), "could not update") }
	details := func(t *testing.T, e *environment, want string) {
		t.Helper()
		if details, err := os.ReadFile(filepath.Join(e.work, "last-problem.txt")); err != nil || !strings.Contains(string(details), want) {
			t.Errorf("the details don't say why: %v\n%s", err, details)
		}
	}
	gaveUp := func(t *testing.T, e *environment, commit string) {
		t.Helper()
		if check := e.check(t, commit); check.Conclusion != "failure" || check.Output.Title != "Gave up" {
			t.Errorf("got check %+v", check)
		}
		if got := strings.Count(e.log.String(), "msg=planning pr=1 "); got != 5 {
			t.Errorf("got %d attempts, want 5", got)
		}
	}
	for _, status := range []int{http.StatusInternalServerError, http.StatusTooManyRequests} {
		t.Run(fmt.Sprintf("only the commit, %d", status), func(t *testing.T) {
			e := setUp(t)
			commit := e.open(t, 1)
			e.github.RefusePacks(status, commit)
			start := time.Now()
			e.start(t)
			eventually(t, "attempts", func() bool { return attempts(e) > 0 })
			details(t, e, fmt.Sprint(status))
			if check := e.check(t, e.open(t, 2)); check.Conclusion != "success" {
				t.Errorf("got check %+v", check)
			}
			gaveUp(t, e, commit)
			// The waits before the fifth attempt are 20 ms and double each time.
			if took := time.Since(start); took < 300*time.Millisecond || strings.Contains(e.log.String(), backingOff) {
				t.Errorf("5 attempts took only %v, or polling slowed down", took)
			}
		})
		// The branch is up to date after the first pull request, so git needn't download anything for it.
		t.Run(fmt.Sprintf("every download, %d", status), func(t *testing.T) {
			e := setUp(t)
			first := e.open(t, 1)
			e.start(t)
			e.check(t, first)
			e.github.RefusePacks(status)
			commit := e.open(t, 2)
			eventually(t, "many attempts", func() bool { return attempts(e) > 6 })
			details(t, e, fmt.Sprint(status))
			if got := e.attempts(t, 2); got.Count > 1 || len(e.github.Checks(commit)) > 0 {
				t.Errorf("the pull request was blamed: %+v", got)
			}
			e.github.RefusePacks(0)
			if check := e.check(t, commit); check.Conclusion != "success" {
				t.Errorf("got check %+v", check)
			}
		})
	}
	// git reports a child that was killed like a remote that hung up.
	for name, commands := range map[string]string{"git was killed": "kill -KILL $$", "a part of git was killed": "echo 'fatal: invalid index-pack output' >&2; exit 128"} {
		t.Run(name, func(t *testing.T) {
			e := setUp(t)
			commit := e.open(t, 1)
			e.shim(t, "refs/heads/main "+commit, commands)
			e.start(t)
			gaveUp(t, e, commit)
			if check := e.check(t, e.open(t, 2)); check.Conclusion != "success" {
				t.Errorf("got check %+v", check)
			}
		})
	}
}

// If git has a problem of its own, fetching everything again and again doesn't help.
func TestBrokenGitFetchesNothing(t *testing.T) {
	e := setUp(t)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *is-bare-repository*) exit 128 ;; esac\nexec %q \"$@\"\n", real)
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.work), "bin", "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	commit := e.open(t, 1)
	e.start(t)
	time.Sleep(2 * time.Second)
	if packs := strings.Count(e.github.Received(), "command=fetch"); packs > 0 {
		t.Errorf("commits were fetched %d times", packs)
	}
	if attempts := strings.Count(e.log.String(), "could not update"); attempts == 0 || attempts > 8 {
		t.Errorf("got %d attempts in 2 seconds, want fewer and fewer", attempts)
	}
	if len(e.github.Checks(commit)) > 0 {
		t.Error("the pull request was blamed")
	}
}

func TestForeignWorkDirectory(t *testing.T) {
	for _, name := range []string{"plan", "repo.git"} {
		t.Run(name, func(t *testing.T) {
			e := setUp(t)
			file := filepath.Join(e.work, name, "precious")
			write(t, file, "")
			e.open(t, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := server.Run(ctx, e.log); err == nil || !strings.Contains(err.Error(), "GRUNTLED_WORK_DIR") {
				t.Errorf("got error %v", err)
			}
			if !exists(file) {
				t.Error("a file that gruntled didn't create was deleted")
			}
		})
	}
}

func TestBranchSetting(t *testing.T) {
	e := setUp(t)
	t.Setenv("GRUNTLED_BRANCH", "tmp_release/1.0")
	e.github.Checkout(t, "tmp_release/1.0")
	e.unit(t, "only-in-release", create)
	e.github.Push(t)
	e.github.Checkout(t, "into-main")
	ignored := e.github.Push(t)
	e.github.SetPullRequest(1, ignored)
	e.github.Checkout(t, "into-release")
	for number := range 2 {
		e.touch(t)
		commit := e.github.Push(t)
		e.github.SetPullRequestInto("tmp_release/1.0", number+2, commit)
		if number == 0 {
			e.start(t)
		}
		if check := e.check(t, commit); !strings.Contains(check.Output.Summary, "`only-in-release` | changes") {
			t.Errorf("the plan doesn't cover the branch:\n%s", check.Output.Summary)
		}
	}
	if len(e.github.Checks(ignored)) > 0 {
		t.Error("a pull request into main was planned")
	}
}

func TestOnlyPullRequestsIntoMainArePlanned(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "stacked")
	e.touch(t)
	stacked := e.github.Push(t)
	e.github.SetPullRequestInto("develop", 1, stacked)
	e.start(t)
	e.check(t, e.open(t, 2))
	if runs := e.runs(t); len(runs) != 1 || len(e.github.Checks(stacked)) > 0 {
		t.Errorf("got runs %v and checks %v", runs, e.github.Checks(stacked))
	}
	e.github.SetPullRequest(1, stacked)
	e.check(t, stacked)
}

func TestStoppedPlanIsRepeated(t *testing.T) {
	e := setUp(t)
	hold := filepath.Join(e.calls, "hold")
	write(t, hold, "")
	e.github.Checkout(t, "feature")
	e.touch(t)
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	stop := e.start(t)
	eventually(t, "the plan", func() bool { return exists(filepath.Join(e.calls, "started")) })
	stop()
	if runs := e.runs(t); len(runs) != 1 || runs[0]["status"] != "interrupted" || len(e.github.Checks(commit)) > 0 {
		t.Errorf("got runs %v and checks %v", runs, e.github.Checks(commit))
	}
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	e.start(t)
	e.check(t, commit)
}

// hold makes every plan wait until release is called.
func (e *environment) hold(t *testing.T) (release func()) {
	t.Helper()
	hold := filepath.Join(e.calls, "hold")
	write(t, hold, "")
	return func() {
		t.Helper()
		if err := os.Remove(hold); err != nil {
			t.Fatal(err)
		}
	}
}

// waitForPlan waits until Terragrunt has started a plan since the last call.
func (e *environment) waitForPlan(t *testing.T) {
	t.Helper()
	eventually(t, "a plan", func() bool { return os.Remove(filepath.Join(e.calls, "started")) == nil })
}

// waitForPoll waits until the server has dealt with the pull requests as they are now. While no result is waiting to be
// posted, only polls list them, and one at a time. So once a second list from now is requested, the first has been dealt with.
func (e *environment) waitForPoll(t *testing.T) {
	t.Helper()
	polls := func() int { return strings.Count(e.github.Received(), "/pulls?") }
	before := polls()
	eventually(t, "a poll", func() bool { return polls() >= before+2 })
}

// One commit whose check always fails must not hold up anything else.
func TestCheckThatCannotBePosted(t *testing.T) {
	e := setUp(t)
	commit := e.open(t, 1)
	e.github.OnCheck(func(r *http.Request) int {
		if strings.Contains(r.URL.Path, commit) {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	e.start(t)
	eventually(t, "a few attempts", func() bool { return strings.Count(e.log.String(), "will be posted later") > 4 })
	e.check(t, e.open(t, 2))
	if strings.Contains(e.log.String(), backingOff) {
		t.Error("polling slowed down")
	}
	e.github.OnCheck(nil)
	e.check(t, commit)
}

func TestSlowPostDoesNotDelayCancelling(t *testing.T) {
	e := setUp(t)
	posting, answer := make(chan struct{}, 10), make(chan struct{})
	t.Cleanup(sync.OnceFunc(func() { close(answer) }))
	e.github.OnCheck(func(r *http.Request) int {
		posting <- struct{}{}
		select {
		case <-answer:
		case <-r.Context().Done():
		}
		return 0
	})
	e.open(t, 1)
	e.start(t)
	<-posting
	e.waitForPlan(t)
	e.hold(t)
	e.open(t, 2)
	e.waitForPlan(t)
	e.github.ClosePullRequest(2)
	eventually(t, "the plan to be cancelled", func() bool { return strings.Contains(e.log.String(), "the plan was cancelled") })
}

// checkCleanedUp checks that no plan has left files or processes behind.
func (e *environment) checkCleanedUp(t *testing.T) {
	t.Helper()
	for _, pattern := range []string{
		filepath.Join(filepath.Dir(e.work), "scratch", "*"),
		filepath.Join(e.work, "plan", "infrastructure", ".terragrunt-cache", "gruntled-*"),
	} {
		if left, err := filepath.Glob(pattern); err != nil || len(left) > 0 {
			t.Errorf("left behind: %v %v", left, err)
		}
	}
	calls, err := filepath.Glob(filepath.Join(e.calls, "*-t*"))
	if err != nil || len(calls) == 0 {
		t.Fatalf("no calls: %v", err)
	}
	for _, call := range calls {
		id, _, _ := strings.Cut(filepath.Base(call), "-")
		pid, err := strconv.Atoi(id)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(pid, 0); err == nil {
			t.Errorf("%s is still running", filepath.Base(call))
		}
	}
}

func TestOutdatedPlanIsCancelled(t *testing.T) {
	for _, test := range []struct {
		name string
		// outdate returns the commit that is planned next.
		outdate func(t *testing.T, e *environment, commit string) (next string)
	}{
		{"new commit", func(t *testing.T, e *environment, _ string) string { return e.open(t, 1) }},
		{"closed", func(t *testing.T, e *environment, _ string) string {
			e.github.ClosePullRequest(1)
			return e.open(t, 2)
		}},
		{"other target", func(t *testing.T, e *environment, commit string) string {
			e.github.SetPullRequestInto("develop", 1, commit)
			return e.open(t, 2)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := setUp(t)
			release := e.hold(t)
			outdated := e.open(t, 1)
			e.start(t)
			e.waitForPlan(t)
			next := test.outdate(t, e, outdated)
			eventually(t, "the plan to be cancelled", func() bool { return e.runs(t)[0]["status"] == "interrupted" })
			e.waitForPlan(t)
			release()
			e.check(t, next)
			eventually(t, "the run to be marked", func() bool { return e.runs(t)[1]["posted_at"] != nil })

			runs := e.runs(t)
			if len(runs) != 2 || runs[0]["head"] != outdated || runs[1]["head"] != next {
				t.Errorf("got runs %v", runs)
			}
			if checks := e.github.Checks(outdated); len(checks) > 0 {
				t.Errorf("the outdated commit got checks %+v", checks)
			}
			// That is what a failed attempt logs.
			if strings.Contains(e.log.String(), "level=ERROR") {
				t.Error("the cancelled plan counts as a problem")
			}
			e.checkCleanedUp(t)

			// The old commit can become the newest again, and then it still needs a plan.
			e.github.SetPullRequest(1, outdated)
			if check := e.check(t, outdated); check.Conclusion != "success" {
				t.Errorf("got check %+v", check)
			}
		})
	}
}

func TestOnlyTheNewestCommitWaits(t *testing.T) {
	e := setUp(t)
	release := e.hold(t)
	first := e.open(t, 1)
	e.start(t)
	e.waitForPlan(t)
	var second string
	for range 3 {
		second = e.open(t, 2)
		e.waitForPoll(t)
	}
	closed := e.open(t, 3)
	e.waitForPoll(t)
	e.github.ClosePullRequest(3)
	e.waitForPoll(t)
	release()
	e.check(t, second)
	runs := e.runs(t)
	if len(runs) != 2 || runs[0]["head"] != first || runs[1]["head"] != second {
		t.Errorf("got runs %v, want one for %s and one for %s", runs, first, second)
	}
	if len(e.github.Checks(first)) != 1 || len(e.github.Checks(closed)) > 0 {
		t.Errorf("got checks %+v and %+v", e.github.Checks(first), e.github.Checks(closed))
	}
}

// Repeating it would take as long again, so it fails and other pull requests have their turn.
func TestTimeLimit(t *testing.T) {
	e := setUp(t)
	// Everything before Terragrunt has to fit in as well, and so does the whole plan of the second pull request.
	t.Setenv("GRUNTLED_RUN_TIMEOUT", "10s")
	release := e.hold(t)
	slow := e.open(t, 1)
	e.start(t)
	if check := e.check(t, slow); check.Conclusion != "failure" || check.Output.Title != "The run failed" {
		t.Errorf("got check %+v", check)
	}
	e.checkCleanedUp(t)
	run := e.runs(t)[0]
	log, err := os.ReadFile(filepath.Join(e.results, "runs", fmt.Sprint(run["run_id"]), "private", "log.txt"))
	if run["status"] != "failed" || err != nil || !strings.Contains(string(log), "time limit") {
		t.Errorf("got run %v with log %q and error %v", run, log, err)
	}
	// The check comes first.
	eventually(t, "the reason in the log", func() bool { return strings.Contains(e.log.String(), "it took longer than GRUNTLED_RUN_TIMEOUT") })
	release()
	e.check(t, e.open(t, 2))
	if runs := e.runs(t); len(runs) != 2 {
		t.Errorf("got runs %v, want one for each commit", runs)
	}
}

// Before Terragrunt starts, the server may be the one that is slow. So there are more attempts, but not endless ones.
func TestTimeLimitOfCheckout(t *testing.T) {
	for name, commands := range map[string]string{
		"merged": "sleep 60",
		// The merged commit can't be checked out, and it takes too long to find out whether main can.
		"main alone": "if rm %[1]q 2>/dev/null; then sleep 60; else touch %[1]q; exit 1; fi",
	} {
		t.Run(name, func(t *testing.T) {
			e := setUp(t)
			// The server's check of itself and the fetch have to fit in as well.
			t.Setenv("GRUNTLED_RUN_TIMEOUT", "4s")
			real, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(commands, "%") {
				commands = fmt.Sprintf(commands, filepath.Join(e.calls, "second"))
			}
			hanging := filepath.Join(e.calls, "checkouts")
			script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *\"worktree add\"*) echo >>%q; %s ;; esac\nexec %q \"$@\"\n", hanging, commands, real)
			if err := os.WriteFile(filepath.Join(filepath.Dir(e.work), "bin", "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			commit := e.open(t, 1)
			e.start(t)
			eventually(t, "an attempt", func() bool { return strings.Contains(e.log.String(), "could not update") })
			if len(e.github.Checks(commit)) > 0 {
				t.Error("the pull request was blamed right away")
			}
			eventually(t, "a check", func() bool { return len(e.github.Checks(commit)) > 0 })
			if check := e.github.Checks(commit)[0]; check.Conclusion != "failure" {
				t.Errorf("got check %+v", check)
			}
			if !strings.Contains(e.log.String(), "checking out the commit took longer than GRUNTLED_RUN_TIMEOUT") ||
				strings.Contains(e.log.String(), "GRUNTLED_BRANCH") {
				t.Error("the log gives the wrong reason")
			}
			if runs := e.runs(t); len(runs) != 1 {
				t.Errorf("got runs %v, want one", runs)
			}
		})
	}
}

// The time that is left for a plan says nothing about the server.
func TestPlanThatFailsJustBeforeTheTimeLimit(t *testing.T) {
	e := setUp(t)
	t.Setenv("GRUNTLED_RUN_TIMEOUT", "8s")
	// The plan and the server's check of itself fit within the limit, but not both of them.
	write(t, filepath.Join(e.calls, "broken"), `touch "$calls/slow"; sleep 5; exit 1`)
	write(t, filepath.Join(e.calls, "version"), fmt.Sprintf("if [ -e %q ]; then sleep 5; fi", filepath.Join(e.calls, "slow")))
	commit := e.open(t, 1)
	e.start(t)
	if check := e.check(t, commit); check.Conclusion != "failure" {
		t.Errorf("got check %+v", check)
	}
	if attempts := strings.Count(e.log.String(), "msg=planning"); attempts != 1 {
		t.Errorf("got %d attempts, want 1, because the server is fine", attempts)
	}
}

func TestSelfCheckThatTakesTooLong(t *testing.T) {
	e := setUp(t)
	t.Setenv("GRUNTLED_RUN_TIMEOUT", "1s")
	write(t, filepath.Join(e.calls, "version"), "sleep 60")
	commit := e.open(t, 1)
	e.start(t)
	eventually(t, "two attempts", func() bool { return strings.Count(e.log.String(), "could not update") > 1 })
	if !strings.Contains(e.log.String(), "the server's check of itself took longer than GRUNTLED_RUN_TIMEOUT") {
		t.Error("the log doesn't say why")
	}
	if len(e.github.Checks(commit)) > 0 {
		t.Error("the pull request was blamed")
	}
}

func TestSecondServerOnTheSameVolume(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	e.check(t, e.open(t, 1))
	second := &syncBuffer{}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := server.Run(ctx, second); err == nil || !strings.HasPrefix(err.Error(), "another gruntled server is using GRUNTLED_STATE_DIR") {
		t.Errorf("got error %v", err)
	}
	if second.String() != "" {
		t.Errorf("the second server did something:\n%s", second)
	}
	e.check(t, e.open(t, 2))

	// The file is still there, but nobody holds the lock on it.
	stop()
	e.start(t)
	e.check(t, e.open(t, 3))
}

func TestStateDirectoryThatCannotBeLocked(t *testing.T) {
	e := setUp(t)
	file := filepath.Join(filepath.Dir(e.work), "file")
	write(t, file, "")
	t.Setenv("GRUNTLED_STATE_DIR", file)
	err := server.Run(t.Context(), e.log)
	if err == nil || !strings.HasPrefix(err.Error(), "GRUNTLED_STATE_DIR can't be used") ||
		strings.Contains(err.Error(), file) || strings.Contains(err.Error(), syscall.ENOTDIR.Error()) {
		t.Errorf("got error %v", err)
	}
}

func TestInvalidConfiguration(t *testing.T) {
	setUp(t)
	for name, value := range map[string]string{
		"GRUNTLED_REPO": "", "GRUNTLED_GITHUB_APP_ID": "", "GRUNTLED_PUBLIC_URL": "gruntled.example.invalid", "GRUNTLED_POLL_INTERVAL": "0s",
		"GRUNTLED_RUN_TIMEOUT":      "30",
		"GRUNTLED_SHUTDOWN_TIMEOUT": "0s",
		"GRUNTLED_BRANCH":           "not a branch",
		"GRUNTLED_RETAIN_APPLIES":   "d", "GRUNTLED_RETAIN_RUNS": "0d",
		// Anything else could mean either.
		"GRUNTLED_APPLY_ON_PUSH":      "yes",
		"GRUNTLED_RETRY_MAX_ATTEMPTS": "0",
		"GRUNTLED_APPLY_SCHEDULE":     "daily",
		"GRUNTLED_DRIFT_SCHEDULE":     "0 0 31 2 *",
		// Without a schedule, nothing would ever close it.
		"GRUNTLED_DRIFT_ISSUE": "true",
		"TZ":                   "Europe/Bukarest",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if err := server.Run(t.Context(), &syncBuffer{}); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("got error %v", err)
			}
		})
	}
}

// Otherwise the server would post links to a UI that doesn't start.
func TestPublicURLThatTheUIRefuses(t *testing.T) {
	setUp(t)
	for _, address := range []string{
		"https://gruntled.example.invalid/a%2Fb", "https://gruntled.example.invalid/{id}", "https://gruntled.example.invalid/a//b",
		"https://gruntled.example.invalid/.hidden", "https://:8080", "ftp://gruntled.example.invalid",
		"https://gruntled.example.invalid/?a=b", "https://gruntled.example.invalid/#top", "https://user:pass@gruntled.example.invalid/",
	} {
		t.Setenv("GRUNTLED_PUBLIC_URL", address)
		// If the server accepts it, it stops right away.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		serverErr := server.Run(ctx, &syncBuffer{})
		_, uiErr := ui.New(ui.Config{Results: t.TempDir(), PublicURL: address, Now: time.Now}, slog.New(slog.DiscardHandler))
		for who, err := range map[string]error{"serve": serverErr, "ui": uiErr} {
			if err == nil || !strings.Contains(err.Error(), "GRUNTLED_PUBLIC_URL") || strings.Contains(err.Error(), "pass") {
				t.Errorf("%s: %s: got %v", address, who, err)
			}
		}
	}
}

// metrics asks the server that was started last.
func (e *environment) metrics(t *testing.T) string {
	t.Helper()
	var address string
	eventually(t, "the metrics", func() bool {
		found := regexp.MustCompile(`msg="serving metrics" address=(\S+)`).FindAllStringSubmatch(e.log.String(), -1)
		if found != nil {
			address = found[len(found)-1][1]
		}
		return found != nil
	})
	response, err := http.Get("http://" + address + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("got %d %s, %v", response.StatusCode, body, err)
	}
	for _, private := range []string{marker, "network", "infrastructure", github.Title(1), filepath.Dir(e.work)} {
		if strings.Contains(string(body), private) {
			t.Errorf("the metrics contain %q:\n%s", private, body)
		}
	}
	return string(body)
}

// The commit is done, although its plan never started. Nobody can say so but the server, because polls don't work any more.
func TestConflictDoesNotWaitWhileGitHubIsAway(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "conflict")
	e.unit(t, "network", create)
	commit := e.github.Push(t)
	e.github.Checkout(t, "main")
	e.unit(t, "network", destroy)
	e.github.Push(t)
	shim := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *merge*) touch %q; while [ -e %q ]; do sleep 0.05; done;; esac\nexec %q \"$@\"\n",
		filepath.Join(e.calls, "merging"), filepath.Join(e.calls, "hold-merge"), realGit(t))
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.work), "bin", "git"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(e.calls, "hold-merge"), "")
	e.github.SetPullRequest(1, commit)
	e.start(t)
	eventually(t, "a merge", func() bool { return exists(filepath.Join(e.calls, "merging")) })
	if text := e.metrics(t); !strings.Contains(text, "gruntled_queue_length 1\n") {
		t.Errorf("got\n%s", text)
	}
	e.github.SetDown(true)
	if err := os.Remove(filepath.Join(e.calls, "hold-merge")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the failed run", func() bool { runs := e.runs(t); return len(runs) == 1 && runs[0]["status"] == "failed" })
	eventually(t, "an empty queue", func() bool { return strings.Contains(e.metrics(t), "gruntled_queue_length 0\n") })
}

func realGit(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNoRunStartsWhileAVolumeIsFull(t *testing.T) {
	e := setUp(t)
	// The failed unit has an error text, which must not reach the metrics.
	e.unit(t, "network", "")
	expired := filepath.Join(e.results, "runs", "20200101T000000Z-drift")
	write(t, filepath.Join(expired, "run.json"), `{"kind": "drift", "run_id": "another"}`)
	write(t, filepath.Join(e.results, "runs", "20200102T000000Z-drift", "run.json"), `{"kind": "drift", "run_id": "another"}`)
	fill(t, func(dir string) bool { return strings.HasPrefix(dir, e.results) })
	commit := e.open(t, 1)
	e.start(t)
	eventually(t, "a refused plan", func() bool { return strings.Contains(e.log.String(), "GRUNTLED_RESULTS_DIR is full") })
	e.waitForPoll(t)
	if exists(filepath.Join(e.calls, "started")) || len(e.runs(t)) > 2 {
		t.Error("a run started although the volume was full")
	}
	if text := e.metrics(t); !strings.Contains(text, "gruntled_volume_full{volume=\"results\"} 1\n") ||
		!strings.Contains(text, "gruntled_volume_full{volume=\"work\"} 0\n") {
		t.Errorf("got\n%s", text)
	}
	// This may be all it takes to make room.
	eventually(t, "old runs to be deleted", func() bool { return !exists(expired) })

	full.Store(nil)
	e.check(t, commit)
	text := e.metrics(t)
	if !strings.Contains(text, "gruntled_volume_full{volume=\"results\"} 0\n") ||
		strings.Contains(text, "kind=\"plan\",result=\"failed\"} 0\n") || !strings.Contains(text, "result=\"failed\"") {
		t.Errorf("got\n%s", text)
	}
}

func exists(file string) bool {
	_, err := os.Stat(file)
	return err == nil
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func write(t *testing.T, file, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// syncBuffer is a buffer that can be read while it is written to.
type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}
