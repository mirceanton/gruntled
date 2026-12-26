package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/server"
	"github.com/mirceanton/gruntled/test/github"
)

// marker is what the stand-ins print as a plan and as errors. It must never be published.
const marker = "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH"

const (
	noChanges = `{"format_version": "1.2"}`
	create    = `{"format_version": "1.2", "resource_changes": [{"change": {"actions": ["create"]}}]}`
	destroy   = `{"format_version": "1.2", "resource_changes": [{"change": {"actions": ["delete"]}}]}`
)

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
	write(t, filepath.Join(e.github.Work, "infrastructure", name, "plan.json"), plan)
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
	files, err := filepath.Glob(filepath.Join(e.results, "runs", "*", "run.json"))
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
	checkFailed := func(commit string) {
		t.Helper()
		check := e.check(t, commit)
		if check.Conclusion != "failure" || check.Output.Title != "The run failed" || strings.Contains(check.Output.Summary, "network") {
			t.Errorf("got check %+v", check)
		}
	}
	checkFailed(conflict)
	logs, err := filepath.Glob(filepath.Join(e.results, "runs", "*-pr1", "private", "log.txt"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("got logs %v and error %v", logs, err)
	}
	if log, err := os.ReadFile(logs[0]); err != nil || !strings.Contains(string(log), "infrastructure/network/plan.json") {
		t.Errorf("the private log doesn't name the conflict: %q %v", log, err)
	}

	e.github.Checkout(t, "main")
	if err := os.Remove(filepath.Join(e.github.Work, "infrastructure/network/plan.json")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(e.github.Work, "infrastructure", "OTHER"), "")
	e.github.Push(t)
	e.github.Checkout(t, "no-units")
	commit := e.github.Push(t)
	e.github.SetPullRequest(2, commit)
	checkFailed(commit)
}

func TestForksAreNeverPlanned(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "fork")
	fork := e.github.Push(t)
	e.github.Checkout(t, "deleted-fork")
	deleted := e.github.Push(t)
	e.github.Checkout(t, "own")
	own := e.github.Push(t)
	e.github.SetForkPullRequest(1, fork, false)
	e.github.SetForkPullRequest(2, deleted, true)
	e.github.SetPullRequest(3, own)
	e.start(t)
	e.check(t, own)
	if runs := e.runs(t); len(runs) != 1 || runs[0]["head"] != own {
		t.Errorf("got runs %v, want only %s", runs, own)
	}
}

// GitHub lists at most 100 pull requests at a time.
func TestManyPullRequests(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "own")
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
	// How Kubernetes mounts a secret.
	write(t, filepath.Join(e.secrets, "terragrunt", "..data", "HIDDEN"), "not a variable")
	if err := os.Symlink(filepath.Join("..data", "HIDDEN"), filepath.Join(e.secrets, "terragrunt", "LINKED")); err != nil {
		t.Fatal(err)
	}
	e.github.Checkout(t, "feature")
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
	// Two versions, the plan, finding the units and showing one plan.
	if len(files) != 5 {
		t.Errorf("got %d calls, want 5: %v", len(files), files)
	}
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
}

func TestReplacedSecretsAreUsed(t *testing.T) {
	e := setUp(t)
	e.start(t)
	e.github.Checkout(t, "feature")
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
	e.github.SetDown(true)
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a failed post", func() bool { return strings.Contains(e.log.String(), "will be posted later") })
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

// open pushes an unchanged commit on a new branch and opens a pull request for it.
func (e *environment) open(t *testing.T, number int) (commit string) {
	t.Helper()
	e.github.Checkout(t, fmt.Sprintf("open-%d", number))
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
	e.github.LoseNextCheck()
	stop := e.start(t)
	eventually(t, "the check", posted)
	if checks := own(); len(checks) != 1 {
		t.Errorf("after a lost answer there are %d checks, want 1", len(checks))
	}

	// The server stops after posting the check, but before recording that.
	stop()
	files, err := filepath.Glob(filepath.Join(e.results, "runs", "*", "run.json"))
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

func TestPollingBacksOffWithoutGitRemote(t *testing.T) {
	e := setUp(t)
	t.Setenv("GRUNTLED_GIT_URL", "http://127.0.0.1:1/nothing-listens-here.git")
	e.open(t, 1)
	e.start(t)
	eventually(t, "polling to slow down", func() bool { return strings.Contains(e.log.String(), backingOff) })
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

// A problem on this machine says nothing about the pull request.
func TestLocalProblemsAreRetried(t *testing.T) {
	for _, test := range []struct {
		name string
		// fail makes checkouts of a pull request's commit fail until repair is called.
		fail func(t *testing.T, e *environment, commit string) (repair func())
	}{
		{"unwritable volume", func(t *testing.T, e *environment, _ string) func() {
			if err := os.MkdirAll(filepath.Join(e.work, "plan", "file"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(e.work, "repo.git"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(e.work, 0o500); err != nil {
				t.Fatal(err)
			}
			repair := func() { _ = os.Chmod(e.work, 0o700) }
			t.Cleanup(repair)
			return repair
		}},
		// The pull request doesn't fit, but main alone does.
		{"full disk", func(t *testing.T, e *environment, commit string) func() {
			real, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			full := filepath.Join(bin, "full")
			write(t, full, "")
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"worktree add"*)
    for merged; do :; done
    if [ -e %q ] && [ "$(%q -C %q show --no-patch --format=%%s "$merged")" = "Merge %s" ]; then
      echo "error: unable to write file infrastructure/network/plan.json" >&2
      exit 128
    fi
    ;;
esac
exec %q "$@"
`, full, real, filepath.Join(e.work, "repo.git"), commit, real)
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			return func() { _ = os.Remove(full) }
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := setUp(t)
			commit := e.open(t, 1)
			repair := test.fail(t, e, commit)
			e.start(t)
			eventually(t, "two attempts", func() bool { return strings.Count(e.log.String(), "could not update") > 1 })
			if runs := e.runs(t); len(runs) > 0 || strings.Contains(e.log.String(), backingOff) {
				t.Errorf("got runs %v and log\n%s", runs, e.log)
			}
			repair()
			if check := e.check(t, commit); check.Conclusion != "success" {
				t.Errorf("got check %+v", check)
			}
		})
	}
}

func TestOnlyPullRequestsIntoMainArePlanned(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "stacked")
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

func TestInvalidConfiguration(t *testing.T) {
	setUp(t)
	for name, value := range map[string]string{
		"GRUNTLED_REPO": "", "GRUNTLED_GITHUB_APP_ID": "", "GRUNTLED_PUBLIC_URL": "gruntled.example.invalid", "GRUNTLED_POLL_INTERVAL": "0s",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if err := server.Run(t.Context(), &syncBuffer{}); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("got error %v", err)
			}
		})
	}
}

func exists(file string) bool {
	_, err := os.Stat(file)
	return err == nil
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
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
