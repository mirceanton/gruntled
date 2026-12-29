//go:build level1 && level2 && level3

package level1

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/test/github"
)

const keyFile = "/secrets/app/private-key.pem"

// secret sets one of the secrets of a server in another container.
func secret(t *testing.T, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join("/secrets/terragrunt", name), []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// serveSecrets starts a GitHub for a server in another container, and creates the secrets that the container waits for.
func serveSecrets(t *testing.T) *github.Server {
	t.Helper()
	// The UI container mounts this directory, so it must exist before the server creates it.
	if err := os.Mkdir("/data/results", 0o700); err != nil {
		t.Fatal(err)
	}
	return startGitHub(t)
}

// startGitHub is serveSecrets for a server whose volume the tests don't have.
func startGitHub(t *testing.T) *github.Server {
	t.Helper()
	for _, dir := range []string{"/secrets/app", "/secrets/terragrunt"} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "TF_ENCRYPTION"} {
		secret(t, name, os.Getenv(name))
	}
	hub := github.Start(t, ":8080")
	hub.NewKey(t, keyFile)
	if err := os.CopyFS(hub.Work, os.DirFS(appliedProject(t))); err != nil {
		t.Fatal(err)
	}
	hub.Push(t)
	if err := os.WriteFile("/secrets/ready", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return hub
}

// TestServe plays GitHub for a server that test/level3.sh runs from the real image in another container. They share the
// secrets and the server's volume.
func TestServe(t *testing.T) {
	hub := serveSecrets(t)
	push := func(number int) string {
		t.Helper()
		touch(t, hub)
		commit := hub.Push(t)
		hub.SetPullRequest(number, commit)
		return commit
	}
	expect := func(commit, conclusion string, rows ...string) {
		t.Helper()
		waitFor(t, "a check on "+commit, func() bool { return len(hub.Checks(commit)) > 0 })
		check := hub.Checks(commit)[0]
		if check.Conclusion != conclusion {
			t.Errorf("got %s, want %s", check.Conclusion, conclusion)
		}
		for _, row := range rows {
			if !strings.Contains(check.Output.Summary, row) {
				t.Errorf("%q is missing from:\n%s", row, check.Output.Summary)
			}
		}
	}

	t.Log("a new pull request, without destroys")
	hub.Checkout(t, "create")
	applyScenario(t, "create", hub.Work)
	first := push(1)
	expect(first, "success", "| `database` | changes | 1 | 0 | 0 | 0 |", "6 units have no changes.")
	comment := func(number int, commit string, texts ...string) {
		t.Helper()
		waitFor(t, "a comment about "+commit, func() bool {
			comments := hub.Comments(number)
			return len(comments) > 0 && strings.Contains(comments[0].Body, "(commit `"+commit[:7]+"`)")
		})
		comments := hub.Comments(number)
		if len(comments) != 1 {
			t.Errorf("pull request %d has %d comments, want 1", number, len(comments))
		}
		for _, text := range texts {
			if !strings.Contains(comments[0].Body, text) {
				t.Errorf("%q is missing from:\n%s", text, comments[0].Body)
			}
		}
	}
	comment(1, first, "gruntled plan: LOW risk", "| `database` | changes | 1 | 0 | 0 | 0 |", "Full plan: https://gruntled.example.invalid/runs/")

	t.Log("a new commit that replaces a resource, while main moves")
	hub.Checkout(t, "main")
	edit(t, filepath.Join(hub.Work, "infrastructure/standalone/main.tf"), "output ", "output \"added_to_main\" {\n  value = 1\n}\n\noutput ")
	hub.Push(t)
	hub.Checkout(t, "create")
	edit(t, filepath.Join(hub.Work, "infrastructure/database/main.tf"), "byte_length = 4", "byte_length = 8")
	replaced := push(1)
	expect(replaced, "neutral", "| `standalone` | changes | 0 | 0 | 0 | 0 | 1 output |")
	comment(1, replaced, "gruntled plan: HIGH risk", "| `standalone` | changes | 0 | 0 | 0 | 0 | 1 output |")

	t.Log("a failed unit, and a plan that shows the marker")
	hub.Checkout(t, "marker")
	applyScenario(t, "plan-failure", hub.Work)
	edit(t, filepath.Join(hub.Work, "infrastructure/secrets/main.tf"), `sensitive("`, `sensitive("NEW-`)
	failed := push(2)
	expect(failed, "failure", "| `database` | failed | - |", "| `dns` | blocked | - |", "| `secrets` | changes | 0 | 1 |")
	comment(2, failed, "HIGH risk, not every unit was planned", "| `database` | failed | - |", "| `dns` | blocked | - |")
	// Without this the search for the marker would prove nothing.
	for file, private := range map[string]string{
		"private/plans/secrets.txt": marker, "private/errors/database.txt": "fails to plan on purpose",
	} {
		if data, err := os.ReadFile(onlyRun(t, "pr2", file)); err != nil || !strings.Contains(string(data), private) {
			t.Errorf("%s doesn't contain %q: %v\n%s", file, private, err, data)
		}
	}

	t.Log("secrets that are replaced while the server runs")
	hub.Checkout(t, "secrets")
	secret(t, "AWS_SECRET_ACCESS_KEY", "wrong")
	expect(push(3), "failure", "| `network` | failed | - |")
	secret(t, "AWS_SECRET_ACCESS_KEY", os.Getenv("AWS_SECRET_ACCESS_KEY"))
	hub.NewKey(t, keyFile)
	expect(push(3), "success")

	t.Log("GitHub goes away during a plan")
	hub.Checkout(t, "outage")
	commit := push(4)
	waitFor(t, "the plan to start", func() bool {
		found := runs(t, "pr4")
		// The directory exists before the file does.
		return len(found) == 1 && exists(filepath.Join(found[0], "run.json"))
	})
	hub.SetDown(true)
	record := func() (run struct {
		Status   string
		PostedAt *time.Time `json:"posted_at"`
	}) {
		t.Helper()
		data, err := os.ReadFile(onlyRun(t, "pr4", "run.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &run); err != nil {
			t.Fatal(err)
		}
		return run
	}
	waitFor(t, "the plan to finish", func() bool { return record().Status == "succeeded" })
	time.Sleep(2 * time.Second)
	if record().PostedAt != nil || len(hub.Checks(commit)) > 0 {
		t.Error("the check was posted while GitHub was down")
	}
	hub.SetDown(false)
	expect(commit, "success")
	if found := runs(t, "pr4"); len(found) != 1 {
		t.Errorf("the commit was planned %d times", len(found))
	}
	if len(hub.Checks(first)) != 1 {
		t.Errorf("the first commit has %d checks, want 1", len(hub.Checks(first)))
	}

	checkUI(t, hub, first, commit)
	checkMetrics(t)
	checkOldRuns(t, hub)

	t.Log("a new commit while the last one is planned, and a pull request that is closed")
	hub.Checkout(t, "outdated")
	applyScenario(t, "slow-plan", hub.Work)
	outdated := push(5)
	hanging := func() bool {
		found, err := filepath.Glob("/data/work/plan/infrastructure/dns/slow-started")
		return err == nil && len(found) == 1
	}
	waitFor(t, "the plan to hang", hanging)
	hub.Checkout(t, "outdated-again")
	applyScenario(t, "slow-plan", hub.Work)
	closed := push(5)
	waitFor(t, "the next plan to hang", func() bool { return len(runs(t, "pr5")) == 2 && hanging() })
	hub.ClosePullRequest(5)
	hub.Checkout(t, "after")
	expect(push(6), "success")
	for _, commit := range []string{outdated, closed} {
		if checks := hub.Checks(commit); len(checks) > 0 {
			t.Errorf("a cancelled plan was posted: %+v", checks)
		}
	}
	for _, dir := range runs(t, "pr5") {
		if data, err := os.ReadFile(filepath.Join(dir, "run.json")); err != nil || !strings.Contains(string(data), `"interrupted"`) {
			t.Errorf("a cancelled plan is recorded as %s %v", data, err)
		}
	}

	t.Log("a removed unit")
	hub.Checkout(t, "removed")
	applyScenario(t, "remove-unit", hub.Work)
	removed := push(7)
	const note = "**1 unit removed, resources not destroyed:** `dns`"
	expect(removed, "success", note)
	comment(7, removed, note)

	t.Log("a pull request that only changes documentation, and one that only changes a shared module")
	hub.Checkout(t, "docs")
	if err := os.WriteFile(filepath.Join(hub.Work, "README.md"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	docs := hub.Push(t)
	hub.SetPullRequest(8, docs)
	expect(docs, "success", "changes none of the files in `GRUNTLED_INFRA_PATHS`")
	hub.Checkout(t, "module")
	applyScenario(t, "edit-module", hub.Work)
	module := hub.Push(t)
	hub.SetPullRequest(9, module)
	expect(module, "success", "| `app/api` | changes | 0 | 1 | 0 | 0 |")

	t.Log("a merge conflict")
	conflicting := func(value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(hub.Work, "infrastructure", "conflicting"), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hub.Checkout(t, "conflict")
	conflicting("theirs")
	conflict := hub.Push(t)
	hub.Checkout(t, "main")
	conflicting("ours")
	hub.Push(t)
	hub.SetPullRequest(10, conflict)
	expect(conflict, "failure", "conflicts with the branch it targets")
	comment(10, conflict, "gruntled plan: Merge conflict")

	t.Log("a fork")
	hub.Checkout(t, "fork")
	touch(t, hub)
	fork := hub.Push(t)
	hub.SetForkPullRequest(11, fork, false)
	expect(fork, "neutral", "forks are never planned")
	if err := exec.Command("git", "-C", "/data/work/repo.git", "-c", "safe.directory=*", "cat-file", "-e", conflict).Run(); err != nil {
		t.Errorf("a commit that was fetched can't be found: %v", err)
	}
	if exec.Command("git", "-C", "/data/work/repo.git", "-c", "safe.directory=*", "cat-file", "-e", fork).Run() == nil {
		t.Error("the fork's commit was fetched")
	}
	for _, pr := range []string{"pr8", "pr11"} {
		if found := runs(t, pr); len(found) > 0 {
			t.Errorf("got runs %v", found)
		}
	}
	for _, number := range []int{8, 11} {
		if comments := hub.Comments(number); len(comments) > 0 {
			t.Errorf("pull request %d has comments %+v", number, comments)
		}
	}

	t.Log("the private UI, for pull requests that aren't planned")
	expectUI(t, hub.Checks(removed)[0].DetailsURL, "1 unit removed", "Resources not destroyed", "dns")
	expectUI(t, hub.Checks(conflict)[0].DetailsURL, "Merge conflict:")
	waitFor(t, "the fork in the private UI", func() bool {
		_, page := openUI(t, http.MethodGet, public+"/")
		return strings.Contains(page, github.Title(11))
	})
	expectUI(t, public+"/", "#10 has a merge conflict", "Its newest commit changes no infrastructure files", "From a fork")

	// test/level3.sh runs gruntled unblock after this.
	t.Log("a hook that leaves unsaved states, and then a commit that contains one")
	hub.Checkout(t, "hook")
	// OpenTofu runs in the downloads.
	for unit, file := range map[string]string{"api": "errored.tfstate", "web": "'${get_terragrunt_dir()}/errored.tfstate'"} {
		edit(t, filepath.Join(hub.Work, "infrastructure/app", unit, "terragrunt.hcl"), `//app"`, fmt.Sprintf(`//app"
  before_hook "test" {
    commands = ["plan"]
    execute  = ["sh", "-c", "echo lost-%s >%s"]
  }`, unit, file))
	}
	expect(push(12), "failure")
	unsaved := func() string {
		found, err := filepath.Glob("/data/work/unsaved-state/pr-12/*/errored.tfstate")
		if err != nil {
			t.Fatal(err)
		}
		var states []string
		for _, file := range found {
			text, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			states = append(states, strings.TrimSpace(string(text)))
		}
		slices.Sort(states)
		return strings.Join(states, " ")
	}
	waitFor(t, "the states to be moved", func() bool { return unsaved() == "lost-api lost-web" })
	hub.Checkout(t, "state")
	if err := os.WriteFile(filepath.Join(hub.Work, "infrastructure", "app", "errored.tfstate"), []byte("lost-3"), 0o600); err != nil {
		t.Fatal(err)
	}
	expect(push(13), "failure", "contains an `errored.tfstate`")
	hub.Checkout(t, "while-blocked")
	expect(push(14), "success")
	if records, err := filepath.Glob("/data/state/blocked/*.json"); err != nil || len(records) != 1 || unsaved() != "lost-api lost-web" {
		t.Errorf("got blocks %q, error %v and states %q", records, err, unsaved())
	}
	if found := runs(t, "pr12"); len(found) != 1 {
		t.Errorf("the commit was planned %d times", len(found))
	}

	received := hub.Received()
	for _, private := range []string{
		"lost-", "unsaved-state",
		marker, "fails to plan on purpose", "terraform_data", "random_", "database_password", "mock-", "PRIVATE KEY", "conflicting",
		os.Getenv("AWS_SECRET_ACCESS_KEY"), "fake-passphrase-for-tests",
	} {
		if strings.Contains(received, private) {
			t.Errorf("GitHub received %q", private)
		}
	}
	// The downloads are on the volume too, so they must not build up.
	if left, err := filepath.Glob("/data/work/plan/infrastructure/.terragrunt-cache/gruntled-*"); err != nil || len(left) > 0 {
		t.Errorf("downloads were left behind: %v %v", left, err)
	}
	// The cache is on the volume, or every plan would download the providers again.
	if cached, err := os.ReadDir("/data/cache/providers"); err != nil || len(cached) == 0 {
		t.Errorf("no providers were cached: %v", err)
	}
}

// touch changes a file that plans read, without changing any plan.
func touch(t *testing.T, hub *github.Server) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(hub.Work, "infrastructure", "touched"), []byte(rand.Text()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// public is where GitHub's links lead.
const public = "https://gruntled.example.invalid"

// openUI opens a link in the private UI.
func openUI(t *testing.T, method, link string) (code int, page string) {
	t.Helper()
	path, found := strings.CutPrefix(link, public)
	if !found {
		t.Fatalf("%s doesn't lead to the UI", link)
	}
	request, err := http.NewRequest(method, "http://ui:8080"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	// This is what a reverse proxy passes on.
	request.Host = strings.TrimPrefix(public, "https://")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, html.UnescapeString(string(body))
}

func expectUI(t *testing.T, link string, parts ...string) {
	t.Helper()
	code, page := openUI(t, http.MethodGet, link)
	if code != http.StatusOK {
		t.Errorf("%s: got %d", link, code)
	}
	for _, part := range parts {
		if !strings.Contains(page, part) {
			t.Errorf("%s: %q is missing from:\n%s", link, part, page)
		}
	}
}

// checkUI opens the links that GitHub got in the private UI, which test/level3.sh runs in another container.
func checkUI(t *testing.T, hub *github.Server, commits ...string) {
	t.Helper()
	expect := func(link string, parts ...string) { t.Helper(); expectUI(t, link, parts...) }
	t.Log("the private UI")
	for _, commit := range commits {
		expect(hub.Checks(commit)[0].DetailsURL, "units with no changes")
	}
	expect(hub.Checks(commits[0])[0].DetailsURL, github.Title(1), "Low risk:", "terraform_data", "will be created", "To create")
	failed := public + "/runs/" + filepath.Base(runs(t, "pr2")[0])
	expect(failed, "The plan failed:", "fails to plan on purpose", marker, "What Terragrunt and OpenTofu printed")
	expect(public+"/", github.Repo[strings.Index(github.Repo, "/")+1:], "#2 has no complete plan", "Open pull requests", github.Title(4), "Recent runs")
	expect(public+"/runs?kind=PR+plan&result=Failed", "Showing 2 of ")
	if code, _ := openUI(t, http.MethodPost, failed); code != http.StatusMethodNotAllowed {
		t.Errorf("got %d for a POST", code)
	}
}

// metrics returns what a server's port has for Prometheus.
func metrics(t *testing.T, host string) string {
	t.Helper()
	code, body := get(t, "http://"+host+":8081/metrics")
	if code != http.StatusOK {
		t.Fatalf("got %d %s", code, body)
	}
	return body
}

func get(t *testing.T, url string) (code int, body string) {
	t.Helper()
	response, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(data)
}

// checkMetrics looks at the metrics of the server in the other container, after plans that worked and plans that failed.
func checkMetrics(t *testing.T) {
	t.Helper()
	t.Log("the metrics")
	text := metrics(t, "runner")
	series := regexp.MustCompile(`^gruntled_[a-z_]+(\{[a-z]+="[a-z_]+"(,[a-z]+="[a-z_]+")*\})? [0-9.e+]+$`)
	values := make(map[string]string)
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "# HELP gruntled_") || strings.HasPrefix(line, "# TYPE gruntled_") {
			continue
		}
		if !series.MatchString(line) {
			t.Errorf("this can't be a metric: %q", line)
		}
		name, value, _ := strings.Cut(line, " ")
		values[name] = value
	}
	for name, zero := range map[string]bool{
		"gruntled_last_successful_poll_timestamp_seconds":                   false,
		`gruntled_last_run_timestamp_seconds{kind="plan",result="planned"}`: false,
		`gruntled_last_run_timestamp_seconds{kind="plan",result="failed"}`:  false,
		`gruntled_last_run_timestamp_seconds{kind="plan",result="unknown"}`: true,
		`gruntled_run_duration_seconds{kind="plan"}`:                        false,
		`gruntled_units{kind="plan",status="no_changes"}`:                   false,
		`gruntled_units{kind="plan",status="failed"}`:                       true,
		`gruntled_volume_full{volume="results"}`:                            true,
		"gruntled_queue_length":                                             true,
	} {
		if value, found := values[name]; !found || (value == "0") != zero {
			t.Errorf("%s is %q in:\n%s", name, value, text)
		}
	}
	for _, private := range []string{marker, "purpose", "network", "database", "terraform", github.Title(1), github.Repo} {
		if strings.Contains(text, private) {
			t.Errorf("the metrics contain %q", private)
		}
	}
	for _, path := range []string{"/", "/runs", "/status.json", "/runs/" + filepath.Base(runs(t, "pr2")[0])} {
		if code, body := get(t, "http://runner:8081"+path); code != http.StatusNotFound {
			t.Errorf("%s: got %d %s", path, code, body)
		}
	}
}

// saveRun saves a run that ended some days ago as section 6 of docs/design.md describes it, and returns its directory.
func saveRun(t *testing.T, results, kind string, days, pr int, head string) string {
	t.Helper()
	at := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, -days)
	id := at.Format("20060102T150405Z") + "-" + kind
	run := map[string]any{"kind": kind, "attempt": 1, "status": "failed", "started_at": at, "ended_at": at}
	if pr != 0 {
		id += fmt.Sprintf("-pr%d", pr)
		run["pr"], run["head"], run["commit"], run["posted_at"] = pr, head, head[:7], at
	}
	run["run_id"] = id
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	// The server may look at any time, so the run must appear whole.
	dir, temporary := filepath.Join(results, "runs", id), filepath.Join(results, "runs", ".tmp-"+id)
	if err := errors.Join(os.MkdirAll(temporary, 0o700), os.WriteFile(filepath.Join(temporary, "run.json"), data, 0o600),
		os.Rename(temporary, dir)); err != nil {
		t.Fatal(err)
	}
	return dir
}

// checkOldRuns saves old runs on the server's volume, with GitHub unavailable at first.
func checkOldRuns(t *testing.T, hub *github.Server) {
	t.Helper()
	t.Log("old runs")
	const results = "/data/results"
	hub.SetDown(true)
	hub.Checkout(t, "old")
	commit := hub.Push(t)
	kept := []string{
		// The last ones, and one whose period isn't over.
		saveRun(t, results, "apply", 80, 0, ""), saveRun(t, results, "drift", 40, 0, ""), saveRun(t, results, "plan", 29, 98, commit),
		// The only plan of a pull request that is open again.
		saveRun(t, results, "plan", 50, 77, commit),
	}
	closed := saveRun(t, results, "plan", 60, 99, commit)
	apply, drift := saveRun(t, results, "apply", 91, 0, ""), saveRun(t, results, "drift", 41, 0, "")
	hub.SetPullRequest(77, commit)
	waitFor(t, "the old apply and drift check to go", func() bool { return !exists(apply) && !exists(drift) })
	if !exists(closed) {
		t.Error("a pull request's run was deleted although nobody knew which ones are open")
	}
	hub.SetDown(false)
	waitFor(t, "the closed pull request's run to go", func() bool { return !exists(closed) })
	for _, dir := range kept {
		if !exists(dir) {
			t.Errorf("%s was deleted", filepath.Base(dir))
		}
	}
	for dir, want := range map[string]int{closed: http.StatusNotFound, kept[3]: http.StatusOK} {
		request, err := http.NewRequest(http.MethodGet, "http://ui:8080/runs/"+filepath.Base(dir), nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = "localhost"
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		if _ = response.Body.Close(); response.StatusCode != want {
			t.Errorf("the UI answers %d for %s, want %d", response.StatusCode, filepath.Base(dir), want)
		}
	}
	if len(runs(t, "pr77")) != 1 || len(hub.Checks(commit)) > 0 {
		t.Error("the commit with an old plan was planned again")
	}
	hub.ClosePullRequest(77)
}

// TestFullResults runs a server of its own, whose results are on a volume without any space.
func TestFullResults(t *testing.T) {
	hub := github.Start(t, "127.0.0.1:0")
	if err := os.CopyFS(hub.Work, os.DirFS(appliedProject(t))); err != nil {
		t.Fatal(err)
	}
	hub.Push(t)
	hub.Checkout(t, "change")
	touch(t, hub)
	commit := hub.Push(t)
	hub.SetPullRequest(1, commit)
	// What TestFullVolume left.
	if err := os.RemoveAll("/small/work"); err != nil {
		t.Fatal(err)
	}
	const results, filler = "/small/results", "/small/filler"
	expired := saveRun(t, results, "drift", 40, 0, "")
	saveRun(t, results, "drift", 31, 0, "")
	if err := os.WriteFile(filepath.Join(expired, "log.txt"), make([]byte, 500<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filler, make([]byte, 30<<20), 0o600); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("the volume isn't full: %v", err)
	}

	read := serve(t, hub, "GRUNTLED_RESULTS_DIR="+results)
	waitFor(t, "a refused plan", func() bool { return strings.Contains(read(), "GRUNTLED_RESULTS_DIR is full") })
	waitFor(t, "the old run to go", func() bool { return !exists(expired) })
	if text := metrics(t, "127.0.0.1"); !strings.Contains(text, `gruntled_volume_full{volume="results"} 1`) ||
		!strings.Contains(text, `gruntled_volume_full{volume="work"} 0`) || !strings.Contains(text, "gruntled_queue_length 1\n") {
		t.Errorf("got metrics\n%s", text)
	}
	// A restart wouldn't make any room.
	if out, err := exec.Command("gruntled", "health", "serve").CombinedOutput(); err != nil {
		t.Errorf("not healthy: %v %s", err, out)
	}
	if found, err := filepath.Glob(results + "/runs/*-pr1"); err != nil || len(found) > 0 || len(hub.Checks(commit)) > 0 {
		t.Errorf("a run started: %v %v", found, err)
	}
	if err := os.Remove(filler); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a check", func() bool { return len(hub.Checks(commit)) > 0 })
	if check := hub.Checks(commit)[0]; check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}
	if text := metrics(t, "127.0.0.1"); !strings.Contains(text, `gruntled_volume_full{volume="results"} 0`) ||
		!strings.Contains(text, "gruntled_queue_length 0\n") {
		t.Errorf("got metrics\n%s", text)
	}
}

// TestFullVolume runs a server of its own, whose work directory is on a volume of 20 MB. main always fits.
func TestFullVolume(t *testing.T) {
	hub := github.Start(t, "127.0.0.1:0")
	if err := os.CopyFS(hub.Work, os.DirFS(appliedProject(t))); err != nil {
		t.Fatal(err)
	}
	hub.Push(t)
	hub.Checkout(t, "big")
	big := make([]byte, 6<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hub.Work, "infrastructure", "big"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	commit := hub.Push(t)
	hub.SetPullRequest(1, commit)
	// This leaves enough for the download, but not for the checkout as well.
	const filler = "/small/filler"
	if err := os.WriteFile(filler, make([]byte, 10<<20), 0o600); err != nil {
		t.Fatal(err)
	}

	read := serve(t, hub, "GRUNTLED_WORK_DIR=/small/work")
	waitFor(t, "a failed checkout", func() bool { return strings.Contains(read(), "could not update") })
	if len(hub.Checks(commit)) > 0 {
		t.Error("the pull request was blamed for a full volume")
	}
	if err := os.Remove(filler); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a check", func() bool { return len(hub.Checks(commit)) > 0 })
	if check := hub.Checks(commit)[0]; check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}
}

// TestTimeLimit runs a server of its own, with a unit whose plan never ends.
func TestTimeLimit(t *testing.T) {
	hub := github.Start(t, "127.0.0.1:0")
	if err := os.CopyFS(hub.Work, os.DirFS(appliedProject(t))); err != nil {
		t.Fatal(err)
	}
	hub.Push(t)
	hub.Checkout(t, "hang")
	applyScenario(t, "slow-plan", hub.Work)
	commit := hub.Push(t)
	hub.SetPullRequest(1, commit)
	scratch := t.TempDir()
	read := serve(t, hub, "GRUNTLED_RUN_TIMEOUT=90s", "GRUNTLED_SCRATCH_DIR="+scratch)
	waitFor(t, "the run to start", func() bool {
		found, err := os.ReadDir(scratch)
		return err == nil && len(found) > 0
	})
	// After a minute, a run that says it is running although this server doesn't run it counts as killed.
	for range 13 {
		if text := metrics(t, "127.0.0.1"); !strings.Contains(text, `result="not_finished"} 0`+"\n") || !strings.Contains(text, "gruntled_queue_length 0\n") {
			t.Fatalf("the metrics don't know that the plan is running:\n%s", text)
		}
		time.Sleep(5 * time.Second)
	}
	waitFor(t, "a check", func() bool { return len(hub.Checks(commit)) > 0 })
	if check := hub.Checks(commit)[0]; check.Conclusion != "failure" || check.Output.Title != "The run failed" {
		t.Errorf("got check %+v", check)
	}
	if !strings.Contains(read(), "GRUNTLED_RUN_TIMEOUT") {
		t.Error("the log doesn't say why")
	}
	if left, err := os.ReadDir(scratch); err != nil || len(left) > 0 {
		t.Errorf("scratch files were left behind: %v %v", left, err)
	}
	if left, err := exec.Command("pgrep", "-f", "sleep 600|terragrunt|tofu").Output(); err == nil {
		t.Errorf("processes were left behind: %s", left)
	}
}

// serve runs a server of its own in this container until the test ends. read returns its log.
func serve(t *testing.T, hub *github.Server, env ...string) (read func() string) {
	t.Helper()
	secrets := t.TempDir()
	for _, dir := range []string{"app", "terragrunt"} {
		if err := os.Mkdir(filepath.Join(secrets, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	hub.NewKey(t, filepath.Join(secrets, "app", "private-key.pem"))
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "TF_ENCRYPTION"} {
		if err := os.WriteFile(filepath.Join(secrets, "terragrunt", name), []byte(os.Getenv(name)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	log, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	server := exec.Command("gruntled", "serve")
	server.Stdout, server.Stderr = log, log
	server.Env = append(os.Environ(),
		"GRUNTLED_REPO="+github.Repo, "GRUNTLED_GITHUB_APP_ID="+github.AppID, "GRUNTLED_GITHUB_API_URL="+hub.URL,
		"GRUNTLED_GIT_URL="+hub.GitURL, "GRUNTLED_PUBLIC_URL=https://gruntled.example.invalid", "GRUNTLED_POLL_INTERVAL=1s",
		"GRUNTLED_SECRETS_DIR="+secrets, "GRUNTLED_RESULTS_DIR="+t.TempDir(), "GRUNTLED_SCRATCH_DIR="+t.TempDir(),
		"GRUNTLED_WORK_DIR="+filepath.Join(t.TempDir(), "work"), "GRUNTLED_CACHE_DIR=/data/cache",
		"GRUNTLED_STATE_DIR="+t.TempDir())
	server.Env = append(server.Env, env...)
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	read = func() string {
		data, err := os.ReadFile(log.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	t.Cleanup(func() {
		_ = server.Process.Signal(syscall.SIGTERM)
		if err := server.Wait(); err != nil {
			t.Errorf("the server failed: %v", err)
		}
		if t.Failed() {
			t.Logf("server log:\n%s", read())
		}
	})
	return read
}

// waitFor waits less than patience, so that these tests can still print why they fail within the time that CI gives them. Even the
// slowest of them needs only 3 minutes as a whole.
func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Minute); !done(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func exists(file string) bool {
	_, err := os.Stat(file)
	return err == nil
}

// runs returns the directories of a pull request's runs.
func runs(t *testing.T, pr string) []string {
	t.Helper()
	found, err := filepath.Glob("/data/results/runs/*-" + pr + "*")
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// onlyRun returns a file of a pull request's only run.
func onlyRun(t *testing.T, pr, file string) string {
	t.Helper()
	found := runs(t, pr)
	if len(found) != 1 {
		t.Fatalf("got runs %v, want one", found)
	}
	return filepath.Join(found[0], file)
}

// unreliableStorage serves the storage of the states at http://github:9100 as well, but not while down is true.
func unreliableStorage(t *testing.T) (down *atomic.Bool) {
	t.Helper()
	target, err := url.Parse(s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	down = new(atomic.Bool)
	proxy := httputil.NewSingleHostReverseProxy(target)
	storage := &http.Server{Addr: ":9100", ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = storage.ListenAndServe() }()
	t.Cleanup(func() { _ = storage.Close() })
	return down
}

// TestApplies plays GitHub for a server that applies main. test/level3.sh runs gruntled unblock in its container.
func TestApplies(t *testing.T) {
	hub := serveSecrets(t)
	down := unreliableStorage(t)
	signal := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join("/data", name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(commit, conclusion, title string, texts ...string) {
		t.Helper()
		waitFor(t, title+" on "+commit, func() bool { checks := hub.Checks(commit); return len(checks) == 1 && checks[0].Output.Title == title })
		check := hub.Checks(commit)[0]
		if check.Name != "gruntled apply" || check.Conclusion != conclusion {
			t.Errorf("got %+v", check)
		}
		for _, text := range texts {
			if !strings.Contains(check.Output.Summary, text) {
				t.Errorf("%q is missing from:\n%s", text, check.Output.Summary)
			}
		}
	}

	t.Log("a first start")
	waitFor(t, "the server", func() bool {
		response, err := http.Get("http://runner:8081/metrics")
		if err == nil {
			_ = response.Body.Close()
		}
		return err == nil
	})
	waitFor(t, "a clean drift check", func() bool {
		return strings.Contains(metrics(t, "runner"), `gruntled_units{kind="drift",status="no_changes"} 7`)
	})
	if found := runs(t, "apply"); len(found) > 0 {
		t.Errorf("the first start applied something: %v", found)
	}
	hub.Checkout(t, "waiting")
	touch(t, hub)
	open := hub.Push(t)
	hub.SetPullRequest(1, open)
	waitFor(t, "a plan", func() bool { return len(hub.Checks(open)) == 1 })

	t.Log("a push to main")
	hub.Checkout(t, "main")
	applyScenario(t, "create", hub.Work)
	created := hub.Push(t)
	expect(created, "success", "Applied to 7 units", "| `database` | applied | 1 | 0 | 0 | 0 |", "6 units had no changes.")
	if state := pullState(t, hub.Work, "database"); !strings.Contains(state, `"replica"`) {
		t.Errorf("nothing was applied:\n%s", state)
	}
	waitFor(t, "a new plan of the open pull request", func() bool { return len(hub.Checks(open)) == 2 })
	expectUI(t, public+"/", "The last apply succeeded")

	t.Log("a push that changes no infrastructure")
	if err := os.WriteFile(filepath.Join(hub.Work, "NOTES.md"), []byte("notes"), 0o600); err != nil {
		t.Fatal(err)
	}
	hub.Push(t)

	t.Log("a state that can't be saved")
	edit(t, filepath.Join(hub.Work, "backend.hcl"), s3Endpoint, "http://github:9100")
	const checkout = "/data/work/apply"
	edit(t, filepath.Join(hub.Work, "infrastructure/database/main.tf"), `resource "terraform_data" "replica" {`, `resource "terraform_data" "slow" {
  provisioner "local-exec" {
    command = "touch `+checkout+`/infrastructure/database/slow-started && while ! [ -e /data/finish ]; do sleep 0.1; done"
  }
}

resource "terraform_data" "replica" {`)
	lost := hub.Push(t)
	waitFor(t, "the slow apply", func() bool { return exists(checkout + "/infrastructure/database/slow-started") })
	if found := runs(t, "apply"); len(found) != 2 {
		t.Errorf("got applies %v, want two", found)
	}
	down.Store(true)
	signal("finish")
	expect(lost, "failure", "Not every unit was applied", "| `database` | failed | 1 | 0 | 0 | 0 |")
	down.Store(false)
	files := recoveryFiles(t, checkout)
	if len(files) != 1 {
		t.Fatalf("got recovery files %q, want one", files)
	}
	waitFor(t, "the metric", func() bool { return strings.Contains(metrics(t, "runner"), "gruntled_apply_blocked 1\n") })
	waitFor(t, "the card", func() bool {
		_, page := openUI(t, http.MethodGet, public+"/")
		return strings.Contains(page, "Applies are blocked")
	})
	expectUI(t, public+"/", "Applies are blocked: state wasn’t saved", "database", "How to recover")

	t.Log("while applies are blocked")
	touch(t, hub)
	next := hub.Push(t)
	expect(next, "failure", "Applies are blocked")
	hub.Checkout(t, "another")
	touch(t, hub)
	another := hub.Push(t)
	hub.SetPullRequest(2, another)
	waitFor(t, "a plan", func() bool { return len(hub.Checks(another)) == 1 })
	if !exists(files[0]) {
		t.Fatal("the unsaved state is gone")
	}

	t.Log("the recovery, which test/level3.sh does in the server's container with the commands of the README")
	signal("unrecovered")
	waitFor(t, "the recovery", func() bool { return exists("/data/recovered") })
	before := pullState(t, checkout, "database")
	signal("compared")
	expect(next, "success", "Applied to 7 units", "7 units had no changes.")
	// The checkout of an apply that is resolved is deleted. Terragrunt has used this one with another address of the storage.
	hub.Checkout(t, "main")
	shell(t, hub.Work, "find . -name .terragrunt-cache -prune -exec rm -r {} + ; find . -name .terraform -prune -exec rm -r {} +")
	if after := pullState(t, hub.Work, "database"); !strings.Contains(before, `"slow"`) || after != before {
		t.Errorf("the next apply changed the recovered state, before:\n%s\nafter:\n%s", before, after)
	}
	waitFor(t, "the end of the block", func() bool { return strings.Contains(metrics(t, "runner"), "gruntled_apply_blocked 0\n") })
	// One for each of the two commits that were applied, one that lost its state and one that was blocked.
	if found := runs(t, "apply"); len(found) != 4 {
		t.Errorf("got applies %v, want 4", found)
	}

	t.Log("a volume that is full when an apply ends")
	// The clone is one of the things that the server can delete.
	edit(t, filepath.Join(hub.Work, "infrastructure/database/main.tf"), "touch "+checkout+"/infrastructure/database/slow-started && while ! [ -e /data/finish ]; do sleep 0.1; done",
		"cat /dev/zero >/data/work/repo.git/junk; true")
	edit(t, filepath.Join(hub.Work, "infrastructure/database/main.tf"), `resource "terraform_data" "slow" {`, `resource "terraform_data" "slow" {
  triggers_replace = "full"`)
	full := hub.Push(t)
	// Nothing else can be applied without space for its records.
	expect(full, "failure", "Not every unit was applied", "| `database` |")
	// Whether the volume is still full when OpenTofu has ended depends on the space that it had reserved. In any case, the next apply
	// must have enough. If the server didn't make space, the next part would time out.

	t.Log("a server that is killed during an apply, and a block that is cleared before GitHub is back")
	edit(t, filepath.Join(hub.Work, "infrastructure/database/main.tf"), "cat /dev/zero >/data/work/repo.git/junk; true",
		"touch /data/killable && while ! [ -e /data/never ]; do sleep 0.1; done")
	edit(t, filepath.Join(hub.Work, "infrastructure/database/main.tf"), `triggers_replace = "full"`, `triggers_replace = "killed"`)
	killed := hub.Push(t)
	waitFor(t, "the kill", func() bool { return exists("/data/killed") })
	hub.SetDown(true)
	signal("down")
	waitFor(t, "the end of the block", func() bool { return exists("/data/unblocked") })
	hub.SetDown(false)
	applies := len(runs(t, "apply"))
	touch(t, hub)
	edit(t, filepath.Join(hub.Work, "infrastructure/database/main.tf"), "touch /data/killable && while ! [ -e /data/never ]; do sleep 0.1; done", "true")
	hub.Checkout(t, "yet-another")
	last := hub.Push(t)
	hub.SetPullRequest(3, last)
	waitFor(t, "a plan", func() bool { return len(hub.Checks(last)) == 1 })
	if found := runs(t, "apply"); len(found) != applies {
		t.Errorf("got applies %v, want %d", found, applies)
	}
	expect(killed, "failure", "Interrupted, and a state may not be saved")
	if strings.Contains(hub.Received(), marker) || strings.Contains(hub.Received(), "terraform_data") {
		t.Error("GitHub got something private")
	}
}

// TestCompose plays GitHub for the Docker Compose example, which test/compose.sh runs. They share neither a volume nor secrets, so the
// commands of the test's units ask this for what they need.
func TestCompose(t *testing.T) {
	down := unreliableStorage(t)
	var applying, killStorage atomic.Bool
	units := &http.Server{Addr: ":9300", ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		applying.Store(true)
		if killStorage.Load() {
			down.Store(true)
			return
		}
		// Docker kills a container after 10 seconds, unless it is told to wait longer.
		time.Sleep(25 * time.Second)
	})}
	go func() { _ = units.ListenAndServe() }()
	t.Cleanup(func() { _ = units.Close() })
	hub := startGitHub(t)

	// turn lets test/compose.sh do something, and waits until it has.
	turn := func(name string) {
		t.Helper()
		if err := os.WriteFile("/turns/"+name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(t, name, func() bool { return exists("/turns/" + name + "-done") })
	}
	expect := func(commit, conclusion, title string) {
		t.Helper()
		waitFor(t, title+" on "+commit, func() bool { checks := hub.Checks(commit); return len(checks) == 1 && checks[0].Output.Title == title })
		if check := hub.Checks(commit)[0]; check.Name != "gruntled apply" || check.Conclusion != conclusion {
			t.Errorf("got %+v", check)
		}
	}
	plan := func(number int, scenario, row string) {
		t.Helper()
		hub.Checkout(t, "change-"+scenario)
		applyScenario(t, scenario, hub.Work)
		commit := hub.Push(t)
		hub.SetPullRequest(number, commit)
		waitFor(t, "a plan", func() bool { return len(hub.Checks(commit)) == 1 })
		check := hub.Checks(commit)[0]
		if check.Name != "gruntled plan" || check.Conclusion != "success" || !strings.Contains(check.Output.Summary, row) {
			t.Errorf("got %+v", check)
		}
		if !strings.HasPrefix(check.DetailsURL, "http://localhost:8080/runs/") {
			t.Errorf("the check links to %s", check.DetailsURL)
		}
	}
	mainFile := filepath.Join(hub.Work, "infrastructure/database/main.tf")

	t.Log("the example as it is")
	plan(1, "create", "| `database` | changes | 1 | 0 | 0 | 0 |")
	// This is only planned because GRUNTLED_INFRA_PATHS has the modules.
	plan(2, "edit-module", "| `app/api` | changes | 0 | 1 | 0 | 0 |")
	hub.Checkout(t, "main")
	touch(t, hub)
	merged := hub.Push(t)
	time.Sleep(5 * time.Second)
	if checks := hub.Checks(merged); len(checks) > 0 {
		t.Errorf("the example applied something: %+v", checks)
	}
	turn("turn-on")

	t.Log("a stop during an apply")
	edit(t, mainFile, `resource "random_id"`, `resource "terraform_data" "slow" {
  triggers_replace = "first"
  provisioner "local-exec" {
    command = "wget -q -T 60 -O /dev/null http://github:9300"
  }
}

resource "random_id"`)
	stopped := hub.Push(t)
	waitFor(t, "the slow apply", applying.Load)
	turn("stop")
	expect(stopped, "success", "Applied to 7 units")

	t.Log("a state that can't be saved")
	killStorage.Store(true)
	edit(t, filepath.Join(hub.Work, "backend.hcl"), s3Endpoint, "http://github:9100")
	edit(t, mainFile, `"first"`, `"second"`)
	lost := hub.Push(t)
	expect(lost, "failure", "Not every unit was applied")
	down.Store(false)
	turn("recover")

	t.Log("the next commit")
	touch(t, hub)
	next := hub.Push(t)
	expect(next, "success", "Applied to 7 units")
	if summary := hub.Checks(next)[0].Output.Summary; !strings.Contains(summary, "7 units had no changes.") {
		t.Errorf("the state wasn't recovered, so the next apply changed something:\n%s", summary)
	}
	if state := pullState(t, hub.Work, "database"); !strings.Contains(state, `"second"`) {
		t.Errorf("the recovered state isn't there:\n%s", state)
	}
	if received := hub.Received(); strings.Contains(received, marker) || strings.Contains(received, "terraform_data") {
		t.Error("GitHub got something private")
	}
}

// TestStops plays GitHub for a server that test/level3.sh stops and kills while it applies.
func TestStops(t *testing.T) {
	hub := serveSecrets(t)
	project := hub.Work
	const lock = "infrastructure/database/terraform.tfstate.tflock"
	// Nothing depends on this unit, and it depends on nothing.
	const otherLock = "infrastructure/standalone/terraform.tfstate.tflock"
	target, err := url.Parse(s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	// While hold is set, OpenTofu gets the lock of a state but not the state. So it can't have asked for approval. holdOther is the same for
	// the other unit. If take is set, someone else gets the lock just before.
	var hold, locked, holdOther, otherLocked atomic.Bool
	var take atomic.Pointer[func()]
	// If holdAnswer is set, the next one who asks who has the lock never gets an answer. OpenTofu itself asks too, to release it.
	var holdAnswer, asked atomic.Bool
	proxy := httputil.NewSingleHostReverseProxy(target)
	storage := &http.Server{Addr: ":9100", ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		held := func() bool {
			return hold.Load() && locked.Load() && strings.HasSuffix(r.URL.Path, strings.TrimSuffix(lock, ".tflock")) ||
				holdOther.Load() && otherLocked.Load() && strings.HasSuffix(r.URL.Path, strings.TrimSuffix(otherLock, ".tflock"))
		}
		for held() && r.Context().Err() == nil {
			time.Sleep(50 * time.Millisecond)
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, lock) && holdAnswer.CompareAndSwap(true, false) {
			asked.Store(true)
			<-r.Context().Done()
			return
		}
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, lock) {
			if take := take.Swap(nil); take != nil {
				(*take)()
			}
		}
		proxy.ServeHTTP(w, r)
		if hold.Load() && r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, lock) {
			locked.Store(true)
		}
		if holdOther.Load() && r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, otherLock) {
			otherLocked.Store(true)
		}
	})}
	go func() { _ = storage.ListenAndServe() }()
	t.Cleanup(func() { _ = storage.Close() })
	name := regexp.MustCompile(`s3_bucket += "(.*)"`)
	backend, err := os.ReadFile(filepath.Join(project, "backend.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	bucket := name.FindStringSubmatch(string(backend))[1]
	object, otherObject := bucket+"/"+lock, bucket+"/"+otherLock

	signal := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join("/data", name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	signalled := func(name string) func() bool { return func() bool { return exists(filepath.Join("/data", name)) } }
	latest := func(commit string) github.Check {
		if checks := hub.Checks(commit); len(checks) > 0 {
			return checks[len(checks)-1]
		}
		return github.Check{}
	}
	applied := func(commit string) {
		t.Helper()
		waitFor(t, "the apply of "+commit, func() bool { return latest(commit).Output.Title == "Applied to 7 units" })
	}
	// killed returns the reasons of the applies that a server didn't finish.
	killed := func() (why []string) {
		t.Helper()
		for _, dir := range runs(t, "apply") {
			var run struct {
				Why string `json:"not_planned"`
			}
			if data, err := os.ReadFile(filepath.Join(dir, "run.json")); err != nil {
				t.Fatal(err)
			} else if err := json.Unmarshal(data, &run); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(run.Why, "killed_") {
				why = append(why, run.Why)
			}
		}
		return why
	}
	const main = "infrastructure/database/main.tf"
	slow := func(step string) string {
		return fmt.Sprintf("touch /data/%[1]s-started && while ! [ -e /data/%[1]s-finish ]; do sleep 0.1; done", step)
	}

	waitFor(t, "a clean drift check", func() bool {
		response, err := http.Get("http://runner:8081/metrics")
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return strings.Contains(metrics(t, "runner"), `gruntled_units{kind="drift",status="no_changes"} 7`)
	})

	t.Log("a stop during an apply, which finishes")
	edit(t, filepath.Join(project, "backend.hcl"), s3Endpoint, "http://github:9100")
	edit(t, filepath.Join(project, main), `resource "terraform_data" "database" {`, `resource "terraform_data" "slow" {
  triggers_replace = "stop"
  provisioner "local-exec" {
    command = "`+slow("stop")+`"
  }
}

resource "terraform_data" "database" {`)
	// test/level3.sh waits for the file, stops the server and lets the apply go on.
	applied(hub.Push(t))

	t.Log("a stop that can't wait for the apply")
	edit(t, filepath.Join(project, main), slow("stop"), slow("hurry"))
	edit(t, filepath.Join(project, main), `"stop"`, `"hurry"`)
	hurried := hub.Push(t)
	waitFor(t, "the end of the server", signalled("hurried"))
	if state := pullState(t, project, "database"); !strings.Contains(state, `"tainted"`) {
		t.Errorf("the state wasn't saved:\n%s", state)
	}
	if _, err := s3("HEAD", object, "--head"); err == nil {
		t.Error("the state is still locked")
	}
	shell(t, project, "find . -name .terragrunt-cache -prune -exec rm -r {} + ; find . -name .terraform -prune -exec rm -r {} +")
	signal("hurry-finish")
	signal("state-checked")
	applied(hurried)

	t.Log("a server that is killed before it approves anything")
	journal := func() string {
		t.Helper()
		text, err := os.ReadFile("/data/state/apply-journal")
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	hold.Store(true)
	edit(t, filepath.Join(project, main), `"hurry"`, `"kill"`)
	repeated := hub.Push(t)
	waitFor(t, "the lock", locked.Load)
	// The stand-in waits for the end of this apply of the same unit before it approves its own.
	other, err := block.Prepare("/data/state", block.Block{RunID: "other", Unit: "database", Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	hold.Store(false)
	left, err := s3("GET", object)
	if err != nil {
		t.Fatal(err)
	}
	var held struct{ ID, Who string }
	if err := json.Unmarshal(left, &held); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the lock in the journal", func() bool { return strings.Contains(journal(), ` "database" `+held.ID+"\n") })
	signal("locked")
	waitFor(t, "the kill", signalled("killed"))
	if now, err := s3("GET", object); err != nil || string(now) != string(left) {
		t.Errorf("got lock %s, %v, want %s", now, err, left)
	}
	if err := other.Finish(true, false); err != nil {
		t.Fatal(err)
	}
	signal("restart")
	applied(repeated)
	if why := killed(); !slices.Equal(why, []string{"killed_safely"}) {
		t.Errorf("got %q", why)
	}
	last := runs(t, "apply")
	log, err := os.ReadFile(filepath.Join(last[len(last)-1], "private", "log.txt"))
	if err != nil || strings.Count(string(log), "gruntled cleared the lock ") != 1 || !strings.Contains(string(log), "gruntled cleared the lock "+held.ID) {
		t.Errorf("the log doesn't say that only the lock %s was cleared: %v\n%s", held.ID, err, log)
	}

	// Each hook runs a plain tofu and is killed while that applies something.
	const network = "infrastructure/network/terragrunt.hcl"
	unhooked, err := os.ReadFile(filepath.Join(project, network))
	if err != nil {
		t.Fatal(err)
	}
	// hook pushes a hook that runs a script. The script applies something whose provisioner runs a command.
	hook := func(name, kind, during, tofu, provisioner string) (commit string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(project, "infrastructure", "side.sh"), fmt.Appendf(nil, `set -e
mkdir /data/%[1]s-files
cd /data/%[1]s-files
cat >main.tf <<'EOF'
resource "terraform_data" "side" {
  provisioner "local-exec" {
    command = "%[2]s"
  }
}
EOF
%[3]s init
%[3]s apply -auto-approve || true
`, name, provisioner, tofu), 0o600); err != nil {
			t.Fatal(err)
		}
		hooked := fmt.Appendf(slices.Clone(unhooked), `
terraform {
  %s "side" {
    commands = ["%s"]
    execute  = ["sh", "${get_repo_root()}/infrastructure/side.sh"]
  }
}
`, kind, during)
		if err := os.WriteFile(filepath.Join(project, network), hooked, 0o600); err != nil {
			t.Fatal(err)
		}
		return hub.Push(t)
	}
	withoutHook := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(project, network), unhooked, 0o600); err != nil {
			t.Fatal(err)
		}
		applied(hub.Push(t))
	}
	const unsafeTitle = "Interrupted, and a state may not be saved"
	for n, test := range []struct{ kind, command string }{{"before_hook", "plan"}, {"after_hook", "apply"}} {
		t.Logf("a server that is killed during a hook of the %s", test.command)
		name := "hook-" + test.command
		lost := hook(name, test.kind, test.command, "tofu", slow(name))
		waitFor(t, "the hook", signalled(name+"-started"))
		// The word in the repo already makes the server careful, so this is what shows that the command was recorded.
		saved := strings.Count(journal(), "\nsaved ")
		if began := strings.Count(journal(), "\napplies "); began <= saved || !strings.Contains(journal(), "\nhidden\n") {
			t.Errorf("got journal\n%s", journal())
		}
		signal(name)
		// test/level3.sh kills the server, starts it again and runs gruntled unblock.
		waitFor(t, "the check", func() bool { return latest(lost).Conclusion != "" })
		if check := latest(lost); check.Conclusion != "failure" || check.Output.Title != unsafeTitle {
			t.Errorf("got check %+v", check)
		}
		waitFor(t, "the end of the block", signalled(name+"-unblocked"))
		if why := killed(); len(why) != n+2 || why[n+1] != "killed_unsafely" {
			t.Errorf("got %q", why)
		}
	}
	withoutHook()

	t.Log("a hook of the plan whose OpenTofu is killed, although the hook goes on")
	before := pullState(t, project, "database")
	edit(t, filepath.Join(project, main), `"kill"`, `"after the hook"`)
	broken := hook("hook-killed", "before_hook", "plan", "tofu", "kill -9 $PPID")
	waitFor(t, "the check", func() bool { return latest(broken).Conclusion != "" })
	if check := latest(broken); check.Conclusion != "failure" || strings.Contains(check.Output.Title, "Applied") {
		t.Errorf("got check %+v", check)
	}
	if now := pullState(t, project, "database"); now != before {
		t.Errorf("a unit was applied after that:\n%s", now)
	}
	signal("hook-killed")
	waitFor(t, "the end of the block", signalled("hook-killed-unblocked"))
	shell(t, project, "find . -name .terragrunt-cache -prune -exec rm -r {} + ; find . -name .terraform -prune -exec rm -r {} +")
	withoutHook()

	t.Log("a stop while the stand-in asks for the ID of its lock")
	signal("swap")
	waitFor(t, "the server that has little time", signalled("swapped"))
	before = pullState(t, project, "database")
	shell(t, project, "find . -name .terragrunt-cache -prune -exec rm -r {} + ; find . -name .terraform -prune -exec rm -r {} +")
	holdAnswer.Store(true)
	edit(t, filepath.Join(project, main), `"after the hook"`, `"asked"`)
	late := hub.Push(t)
	waitFor(t, "the question", asked.Load)
	signal("asking")
	waitFor(t, "the end of the server", signalled("asked"))
	if now := pullState(t, project, "database"); now != before {
		t.Errorf("it was approved after the stop:\n%s", now)
	}
	shell(t, project, "find . -name .terragrunt-cache -prune -exec rm -r {} + ; find . -name .terraform -prune -exec rm -r {} +")
	signal("ask-again")
	applied(late)

	t.Log("a stop during a hook that nothing records")
	hidden := hook("hook-hidden", "after_hook", "apply", "/usr/local/bin/tofu", slow("hook-hidden"))
	waitFor(t, "the hook", signalled("hook-hidden-started"))
	if began, saved := strings.Count(journal(), "\napplies "), strings.Count(journal(), "\nsaved "); began != saved {
		t.Errorf("got journal\n%s", journal())
	}
	signal("hook-hidden")
	waitFor(t, "the check", func() bool { return latest(hidden).Conclusion != "" })
	if check := latest(hidden); check.Conclusion != "failure" || check.Output.Title != unsafeTitle {
		t.Errorf("got check %+v", check)
	}
	// The next attempt would come after a second.
	count := len(runs(t, "apply"))
	time.Sleep(5 * time.Second)
	if now := len(runs(t, "apply")); now != count {
		t.Errorf("the commit was applied again: got %d applies, want %d", now, count)
	}
	withoutHook()

	t.Log("a server that is killed while OpenTofu holds a lock whose ID nobody knows, and someone in the same container holds another")
	// That one has the same owner and operation, and it is from after the start of the run.
	var theirs string
	const id = "11111111-2222-3333-4444-555555555555"
	operator := func() {
		created := regexp.MustCompile(`"Created":"[^"]*"`)
		theirs = created.ReplaceAllString(strings.Replace(string(left), held.ID, id, 1), `"Created":"`+time.Now().UTC().Format(time.RFC3339Nano)+`"`)
		if _, err := s3("PUT", object, "--data-binary", theirs); err != nil {
			t.Error(err)
		}
		locked.Store(true)
	}
	locked.Store(false)
	take.Store(&operator)
	holdOther.Store(true)
	edit(t, filepath.Join(project, main), `"asked"`, `"foreign"`)
	foreign := hub.Push(t)
	waitFor(t, "the locks", func() bool { return locked.Load() && otherLocked.Load() })
	ours, err := s3("GET", otherObject)
	if err != nil {
		t.Fatal(err)
	}
	signal("locked-again")
	waitFor(t, "the kill", signalled("killed-again"))
	holdOther.Store(false)
	if !strings.Contains(theirs, id) || !strings.Contains(theirs, held.Who) {
		t.Fatalf("got lock %s", theirs)
	}
	signal("restart-again")
	// OpenTofu waits for the lock for 5 minutes, and so does waitFor.
	time.Sleep(4 * time.Minute)
	waitFor(t, "the end of the apply", func() bool { return latest(foreign).Output.Title == "Not every unit was applied" })
	if now, err := s3("GET", object); err != nil || string(now) != theirs {
		t.Errorf("got lock %s, %v, want %s", now, err, theirs)
	}
	if now, err := s3("GET", otherObject); err != nil || string(now) != string(ours) {
		t.Errorf("got lock %s, %v, want %s", now, err, ours)
	}

	t.Log("the end of these locks, which test/level3.sh removes in the server's container with the commands of the README")
	// This is all that an operator has.
	last = runs(t, "apply")
	private, err := exec.Command("grep", "-rhE", "(ID|Who):", filepath.Join(last[len(last)-1], "private")).Output()
	if err != nil {
		t.Fatal(err)
	}
	var stuck struct{ ID string }
	if err := json.Unmarshal(ours, &stuck); err != nil {
		t.Fatal(err)
	}
	var locks strings.Builder
	for unit, id := range map[string]string{"standalone": stuck.ID, "database": id} {
		if !strings.Contains(string(private), id) || !strings.Contains(string(private), held.Who) {
			t.Errorf("the private errors don't say who holds the lock %s:\n%s", id, private)
		}
		fmt.Fprintf(&locks, "%s %s %s %s\n", unit, id, foreign, project)
	}
	// The server isn't waiting for anything now, and the checkout of the apply is gone.
	waitFor(t, "the end of the checkout", func() bool { return !exists("/data/work/apply") })
	if err := os.WriteFile("/data/locks", []byte(locks.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	signal("locks-left")
	// The script does this once the tests that run meanwhile are over.
	for deadline := time.Now().Add(15 * time.Minute); !signalled("unlocked")() && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
	}
	for _, object := range []string{object, otherObject} {
		if _, err := s3("HEAD", object, "--head"); err == nil {
			t.Errorf("%s is still there", object)
		}
	}
	for _, pattern := range []string{"tmp.*", "sent"} {
		if left, err := filepath.Glob("/data/work/" + pattern); err != nil || len(left) > 0 {
			t.Errorf("got checkouts %q, %v", left, err)
		}
	}
	touch(t, hub)
	applied(hub.Push(t))
	if strings.Contains(hub.Received(), held.Who) {
		t.Error("GitHub got who holds the lock")
	}
}

// TestLimitStops plays GitHub for a server that test/level3.sh stops while an apply that has reached the time limit is still ending.
func TestLimitStops(t *testing.T) {
	// This is GRUNTLED_RUN_TIMEOUT of the server. The last apply must end within it, also on a slow runner in CI next to the other tests.
	const limit = 2 * time.Minute
	hub := serveSecrets(t)
	project := hub.Work
	target, err := url.Parse(s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	// While hold is set, the state of a unit can't be saved.
	var hold, held atomic.Bool
	proxy := httputil.NewSingleHostReverseProxy(target)
	storage := &http.Server{Addr: ":9100", ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/database/terraform.tfstate") && hold.Load() && r.Context().Err() == nil {
			held.Store(true)
			time.Sleep(50 * time.Millisecond)
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = storage.ListenAndServe() }()
	t.Cleanup(func() { _ = storage.Close() })
	waitFor(t, "a clean drift check", func() bool {
		response, err := http.Get("http://runner:8081/metrics")
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return strings.Contains(metrics(t, "runner"), `gruntled_units{kind="drift",status="no_changes"} 7`)
	})

	edit(t, filepath.Join(project, "backend.hcl"), s3Endpoint, "http://github:9100")
	const main, network = "infrastructure/database/main.tf", "infrastructure/network/terragrunt.hcl"
	fast, err := os.ReadFile(filepath.Join(project, main))
	if err != nil {
		t.Fatal(err)
	}
	unhooked, err := os.ReadFile(filepath.Join(project, network))
	if err != nil {
		t.Fatal(err)
	}
	for n, test := range []struct {
		name, hook, why string
		unsafe          bool
	}{
		{"plain", "", "time_limit", false},
		// It does nothing, but gruntled can't know that.
		{"hooked", `terraform {
  before_hook "side" {
    commands = ["apply"]
    execute  = ["true"]
  }
}
`, "lost_state", true},
	} {
		file := func(what string) string { return "/data/" + test.name + "-" + what }
		slow := fmt.Appendf(slices.Clone(fast), `
resource "terraform_data" "slow" {
  triggers_replace = "%s"
  provisioner "local-exec" {
    command = "touch %s && while :; do sleep 0.1; done"
  }
}
`, test.name, file("started"))
		if err := os.WriteFile(filepath.Join(project, main), slow, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, network), append(slices.Clone(unhooked), "\n"+test.hook...), 0o600); err != nil {
			t.Fatal(err)
		}
		held.Store(false)
		hold.Store(true)
		commit := hub.Push(t)
		waitFor(t, "the apply", func() bool { return exists(file("started")) })
		// OpenTofu can save the state during an apply too. After this, the limit is over in any case.
		time.Sleep(limit)
		waitFor(t, "the state", held.Load)
		if err := os.WriteFile(file("held"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// The script stops the server now. Only once that has interrupted the apply can the state be saved.
		waitFor(t, "the interrupt", func() bool { return exists(file("release")) })
		hold.Store(false)
		waitFor(t, "the next server", func() bool { return exists(file("restarted")) })
		waitFor(t, "the check", func() bool { return len(hub.Checks(commit)) > 0 && hub.Checks(commit)[0].Conclusion != "" })
		// Another attempt would begin at once.
		time.Sleep(10 * time.Second)
		if found := runs(t, "apply"); len(found) != n+1 {
			t.Errorf("%s: the commit was applied again: got %q", test.name, found)
		}
		check := hub.Checks(commit)[0]
		if check.Conclusion != "failure" || (check.Output.Title == "Interrupted, and a state may not be saved") != test.unsafe {
			t.Errorf("%s: got check %+v", test.name, check)
		}
		if saved, err := os.ReadFile("/data/state/last-applied.json"); err != nil || !strings.Contains(string(saved), `"gave_up_for": "`+test.why+`"`) {
			t.Errorf("%s: got %s, %v", test.name, saved, err)
		}
	}
	if err := errors.Join(os.WriteFile(filepath.Join(project, main), fast, 0o600), os.WriteFile(filepath.Join(project, network), unhooked, 0o600)); err != nil {
		t.Fatal(err)
	}
	last := hub.Push(t)
	waitFor(t, "the next commit", func() bool {
		return len(hub.Checks(last)) > 0 && hub.Checks(last)[0].Output.Title == "Applied to 7 units"
	})
}

// TestSchedules plays GitHub for servers that check for drift every minute. test/level3.sh starts them one after another, and only the
// second one applies.
func TestSchedules(t *testing.T) {
	var beats, storageDown atomic.Int64
	target, err := url.Parse(s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	for address, handler := range map[string]http.HandlerFunc{
		// The path is what test/level3.sh gave the server.
		":9200": func(_ http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ping/fake-heartbeat-token" {
				beats.Add(1)
			}
		},
		":9100": func(w http.ResponseWriter, r *http.Request) {
			if storageDown.Load() > 0 {
				panic(http.ErrAbortHandler)
			}
			proxy.ServeHTTP(w, r)
		},
	} {
		other := &http.Server{Addr: address, ReadHeaderTimeout: time.Minute, Handler: handler}
		go func() { _ = other.ListenAndServe() }()
		t.Cleanup(func() { _ = other.Close() })
	}
	hub := serveSecrets(t)
	hub.AllowIssues()
	theirs := hub.AddIssue(0, "Drift", "<!-- gruntled drift -->")
	state := func(state string) {
		t.Helper()
		waitFor(t, "the state "+state, func() bool {
			return strings.Contains(metrics(t, "runner"), `gruntled_drift_state{state="`+state+`"} 1`+"\n")
		})
	}
	issue := func(state, title string) {
		t.Helper()
		waitFor(t, "an issue that is "+state+": "+title, func() bool {
			issues := hub.OwnIssues()
			return len(issues) == 1 && issues[0].State == state && strings.Contains(issues[0].Title, title)
		})
	}

	t.Log("a commit that isn't applied yet")
	waitFor(t, "the server", func() bool {
		response, err := http.Get("http://runner:8081/metrics")
		if err == nil {
			_ = response.Body.Close()
		}
		return err == nil
	})
	state("clean")
	before := len(runs(t, "drift"))
	applyScenario(t, "create", hub.Work)
	edit(t, filepath.Join(hub.Work, "backend.hcl"), s3Endpoint, "http://github:9100")
	created := hub.Push(t)
	waitFor(t, "a scheduled check", func() bool { return len(runs(t, "drift")) > before })
	state("clean")
	replaced := func(done, next string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join("/data", done), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the next server", func() bool { return exists(filepath.Join("/data", next)) })
	}
	replaced("unapplied", "often")

	t.Log("the scheduled apply")
	waitFor(t, "the apply", func() bool { return len(hub.Checks(created)) == 1 })
	if check := hub.Checks(created)[0]; check.Conclusion != "success" || check.Output.Title != "Applied to 7 units" {
		t.Errorf("got %+v", check)
	}
	replaced("applied", "again")
	applies := len(runs(t, "apply"))
	state("clean")
	if issues := hub.OwnIssues(); len(issues) > 0 {
		t.Errorf("got issues %+v although nothing has drifted", issues)
	}

	t.Log("drift")
	applyScenario(t, "drift", hub.Work)
	issue("open", "Drift in 1 unit")
	state("drifted")
	expectUI(t, public+"/", "1 unit has drifted", "dns")

	t.Log("a failed check while the issue is open")
	storageDown.Store(1)
	issue("open", "Not every unit could be checked for drift")
	state("incomplete")
	storageDown.Store(0)
	issue("open", "Drift in 1 unit")

	t.Log("somebody undoes the drift")
	shell(t, filepath.Join(hub.Work, "infrastructure/dns"), "terragrunt apply -auto-approve --non-interactive")
	issue("closed", "")
	state("clean")
	expectUI(t, public+"/", "match the code", "The next drift check is at")
	if found := runs(t, "apply"); len(found) != applies {
		t.Errorf("got applies %v, want %d", found, applies)
	}
	for _, issue := range hub.Issues() {
		if issue.Number == theirs && (issue.State != "open" || issue.Title != "Drift") {
			t.Errorf("somebody else's issue was changed: %+v", issue)
		}
	}
	if beats.Load() == 0 {
		t.Error("the heartbeat address was never called")
	}
	for _, private := range []string{marker, "terraform_data", "apex", "fake-heartbeat-token"} {
		if strings.Contains(hub.Received()+metrics(t, "runner"), private) {
			t.Errorf("GitHub or the metrics got %q", private)
		}
	}
}

// TestScheduleStops plays GitHub for two servers that share a volume and only apply on a schedule: one whose time comes each minute, and one whose
// time never comes. test/level3.sh swaps, stops and kills them when this test asks for it.
func TestScheduleStops(t *testing.T) {
	const state = "infrastructure/database/terraform.tfstate"
	target, err := url.Parse(s3Endpoint)
	if err != nil {
		t.Fatal(err)
	}
	// While hold is set, OpenTofu doesn't get the state of a unit, so no plan ends.
	var hold, held atomic.Bool
	proxy := httputil.NewSingleHostReverseProxy(target)
	storage := &http.Server{Addr: ":9100", ReadHeaderTimeout: time.Minute, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, state) && hold.Load() && r.Context().Err() == nil {
			held.Store(true)
			time.Sleep(50 * time.Millisecond)
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = storage.ListenAndServe() }()
	t.Cleanup(func() { _ = storage.Close() })
	hub := serveSecrets(t)
	backend, main := filepath.Join(hub.Work, "backend.hcl"), filepath.Join(hub.Work, "infrastructure/database/main.tf")
	settings, err := os.ReadFile(backend)
	if err != nil {
		t.Fatal(err)
	}
	object := regexp.MustCompile(`s3_bucket += "(.*)"`).FindStringSubmatch(string(settings))[1] + "/" + state
	edit(t, backend, s3Endpoint, "http://github:9100")
	hub.Push(t)

	// turn makes the script do something, and waits until that is done.
	turn := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join("/data", name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(t, name, func() bool { return exists(filepath.Join("/data", name+"-done")) })
	}
	heldUp := func() {
		t.Helper()
		waitFor(t, "a plan that can't end", held.Load)
	}
	ends := func(kind string) (statuses []string) {
		t.Helper()
		for _, dir := range runs(t, kind) {
			var run struct {
				Status string
				Why    string `json:"not_planned"`
			}
			if data, err := os.ReadFile(filepath.Join(dir, "run.json")); err != nil {
				t.Fatal(err)
			} else if err := json.Unmarshal(data, &run); err != nil {
				t.Fatal(err)
			}
			statuses = append(statuses, strings.TrimSpace(run.Status+" "+run.Why))
		}
		return statuses
	}
	expectEnds := func(kind string, want ...string) {
		t.Helper()
		if got := ends(kind); !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	metric := func(line string) bool {
		response, err := http.Get("http://runner:8081/metrics")
		if err != nil {
			return false
		}
		_ = response.Body.Close()
		return strings.Contains(metrics(t, "runner"), line+"\n")
	}
	notBlocked := func() {
		t.Helper()
		if blocks, err := filepath.Glob("/data/state/blocked/*.json"); err != nil || len(blocks) > 0 {
			t.Errorf("got blocks %q, %v", blocks, err)
		}
	}
	applied := func(commit string) {
		t.Helper()
		waitFor(t, "the apply of "+commit, func() bool {
			checks := hub.Checks(commit)
			return len(checks) > 0 && checks[len(checks)-1].Output.Title == "Applied to 7 units"
		})
	}
	trigger := func(value string) (commit string) {
		t.Helper()
		data, err := os.ReadFile(main)
		if err != nil {
			t.Fatal(err)
		}
		before, _, _ := strings.Cut(string(data), "\n# slow\n")
		text := fmt.Sprintf(`%s
# slow
resource "terraform_data" "slow" {
  triggers_replace = "%[2]s"
  provisioner "local-exec" {
    command = "touch /data/%[2]s-started && while ! [ -e /data/%[2]s-finish ]; do sleep 0.1; done"
  }
}
`, before, value)
		if err := os.WriteFile(main, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return hub.Push(t)
	}
	started := func(value string) func() bool {
		return func() bool { return exists("/data/" + value + "-started") }
	}
	finish := func(value string) {
		t.Helper()
		if err := os.WriteFile("/data/"+value+"-finish", nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Log("a kill and a stop during a drift check")
	hold.Store(true)
	turn("begin")
	heldUp()
	turn("drift-kill")
	held.Store(false)
	turn("drift-killed")
	heldUp()
	turn("drift-stop")
	expectEnds("drift", "interrupted", "interrupted")
	notBlocked()
	hold.Store(false)
	turn("drift-stopped")
	waitFor(t, "a clean drift check", func() bool { return metric(`gruntled_drift_state{state="clean"} 1`) })
	expectEnds("drift", "interrupted", "interrupted", "succeeded")
	if !metric("gruntled_apply_blocked 0") || !metric("gruntled_apply_gave_up 0") {
		t.Errorf("got metrics\n%s", metrics(t, "runner"))
	}

	t.Log("a kill during a scheduled apply that has changed nothing yet")
	finish("early")
	early := trigger("early")
	held.Store(false)
	hold.Store(true)
	turn("plan")
	heldUp()
	turn("plan-kill")
	hold.Store(false)
	turn("plan-killed")
	applied(early)
	expectEnds("apply", "interrupted killed_early", "succeeded")

	t.Log("a stop during a scheduled apply")
	late := trigger("late")
	turn("apply")
	waitFor(t, "the apply", started("late"))
	turn("apply-stop")
	notBlocked()
	finish("late")
	turn("apply-stopped")
	applied(late)
	if got := ends("apply"); len(got) != 4 || got[2] != "interrupted" || got[3] != "succeeded" {
		t.Errorf("got applies %q", got)
	}

	t.Log("a kill during a scheduled apply that loses a state")
	lost := trigger("lost")
	turn("lose")
	waitFor(t, "the apply", started("lost"))
	turn("lose-kill")
	turn("lose-killed")
	waitFor(t, "the metrics", func() bool { return metric("gruntled_apply_blocked 1") && metric("gruntled_apply_gave_up 1") })
	waitFor(t, "the check", func() bool { return len(hub.Checks(lost)) > 0 && hub.Checks(lost)[0].Conclusion != "" })
	if check := hub.Checks(lost)[0]; check.Conclusion != "failure" || check.Output.Title != "Interrupted, and a state may not be saved" {
		t.Errorf("got check %+v", check)
	}
	if metric(`gruntled_drift_state{state="clean"} 1`) {
		t.Error("drift is clean although not every unit was applied")
	}
	if _, err := s3("DELETE", object+".tflock"); err != nil {
		t.Fatal(err)
	}
	finish("lost")
	applies := len(ends("apply"))
	turn("unblock")
	// The time of the schedule comes in between.
	time.Sleep(70 * time.Second)
	if got := ends("apply"); len(got) != applies || !metric("gruntled_apply_gave_up 1") || !metric("gruntled_apply_blocked 0") {
		t.Errorf("got applies %q and metrics\n%s", got, metrics(t, "runner"))
	}
	finish("next")
	applied(trigger("next"))
	waitFor(t, "the metrics", func() bool { return metric("gruntled_apply_gave_up 0") })
}

// TestAttempts plays GitHub for a server that test/level3.sh kills during each attempt to plan the first pull request. The
// server has 2 GB of memory, and a volume and secrets of its own.
func TestAttempts(t *testing.T) {
	hub := serveSecrets(t)
	push := func(number int, scenario string) string {
		t.Helper()
		hub.Checkout(t, rand.Text())
		if scenario != "" {
			applyScenario(t, scenario, hub.Work)
		}
		touch(t, hub)
		commit := hub.Push(t)
		hub.SetPullRequest(number, commit)
		return commit
	}
	check := func(what, commit string) github.Check {
		t.Helper()
		waitFor(t, "a check on "+what, func() bool { return len(hub.Checks(commit)) > 0 })
		return hub.Checks(commit)[0]
	}

	crashing := push(1, "slow-plan")
	started := func() (hanging, attempts int) {
		for _, dir := range runs(t, "pr1") {
			data, err := os.ReadFile(filepath.Join(dir, "run.json"))
			if err == nil && (strings.Contains(string(data), `"running"`) || strings.Contains(string(data), `"interrupted"`)) {
				attempts++
			}
		}
		if exists("/data/work/plan/infrastructure/dns/slow-started") {
			hanging = 1
		}
		return hanging, attempts
	}
	for attempt := 1; attempt <= 5; attempt++ {
		t.Logf("attempt %d", attempt)
		waitFor(t, "the plan to hang", func() bool {
			hanging, attempts := started()
			return hanging == 1 && attempts == attempt
		})
		// This one has to be planned before the next attempt.
		other := push(attempt+1, "")
		if len(hub.Checks(crashing)) > 0 {
			t.Fatal("the server gave up too early")
		}
		// test/level3.sh waits for this, kills the server and starts it again.
		if err := os.WriteFile(fmt.Sprintf("/data/kill-%d", attempt), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if check := check("another pull request", other); check.Conclusion != "success" {
			t.Errorf("got check %+v", check)
		}
	}

	const text = "gruntled gave up after 5 attempts, so nothing was planned."
	if check := check("the commit that crashes the server", crashing); check.Conclusion != "failure" || !strings.HasPrefix(check.Output.Summary, text) {
		t.Errorf("got check %+v", check)
	}
	waitFor(t, "a comment", func() bool { return len(hub.Comments(1)) > 0 })
	if body := hub.Comments(1)[0].Body; !strings.Contains(body, text) || strings.Contains(body, "dns") {
		t.Errorf("got comment:\n%s", body)
	}
	if _, attempts := started(); attempts != 5 {
		t.Errorf("got %d attempts, want 5", attempts)
	}

	t.Log("many links to a large file")
	hub.Checkout(t, "large-links")
	var names []string
	for n := range 100 {
		names = append(names, fmt.Sprintf("docs/link-%d", n))
	}
	large := hub.PushLinks(t, make([]byte, 40<<20), names...)
	hub.SetPullRequest(10, large)
	if check := check("the large links", large); check.Output.Title != "No infrastructure changes" {
		t.Errorf("got check %+v", check)
	}

	t.Log("a link with a long target")
	hub.Checkout(t, "long-link")
	long := hub.PushLinks(t, []byte(strings.Repeat("a/", 500_000)), "infrastructure/x")
	hub.SetPullRequest(11, long)
	// No file system can hold it, so there is nothing to plan either.
	if check := check("the long link", long); check.Conclusion != "failure" || check.Output.Title != "The run failed" {
		t.Errorf("got check %+v", check)
	}
	t.Log("many links through many directories")
	hub.Checkout(t, "deep-links")
	target := strings.Repeat("a/", 2000) + "b"
	// No unit uses this directory, but test/level3.sh names it in GRUNTLED_INFRA_PATHS.
	for n := range 40_000 {
		dir := filepath.Join(hub.Work, "shared", fmt.Sprint(n))
		if err := errors.Join(os.MkdirAll(dir, 0o700), os.Symlink(target, filepath.Join(dir, "x"))); err != nil {
			t.Fatal(err)
		}
	}
	deep := hub.Push(t)
	hub.SetPullRequest(13, deep)
	if check := check("the deep links", deep); check.Conclusion != "success" {
		t.Errorf("got check %q", check.Output.Title)
	}
	if found := runs(t, "pr13"); len(found) != 1 {
		t.Errorf("got runs %v", found)
	}
	if check := check("a pull request after them", push(12, "")); check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}
}

// oneUnit leaves only one unit in the project, so that a plan needs little memory and space.
func oneUnit(t *testing.T, hub *github.Server) {
	t.Helper()
	for _, dir := range []string{"app", "database", "dns", "secrets", "standalone"} {
		if err := os.RemoveAll(filepath.Join(hub.Work, "infrastructure", dir)); err != nil {
			t.Fatal(err)
		}
	}
	hub.Push(t)
}

// attemptsOf returns how many attempts of a pull request count, and how long the next one has to wait.
func attemptsOf(t *testing.T, pr string) (count int, wait time.Duration) {
	t.Helper()
	data, err := os.ReadFile("/data/state/pull-requests.json")
	if os.IsNotExist(err) {
		return 0, 0
	}
	var saved struct {
		PullRequests map[string]struct {
			Attempts struct {
				Count int           `json:"count"`
				Wait  time.Duration `json:"wait"`
			} `json:"attempts"`
		} `json:"pull_requests"`
	}
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil {
		t.Fatal(err)
	}
	attempts := saved.PullRequests[pr].Attempts
	return attempts.Count, attempts.Wait
}

// expectCheck waits for the check of a commit and compares its title, unless the commit should be planned.
func expectCheck(t *testing.T, hub *github.Server, commit, title string) {
	t.Helper()
	waitFor(t, "a check", func() bool { return len(hub.Checks(commit)) > 0 })
	check := hub.Checks(commit)[0]
	if title == "" && check.Conclusion != "success" || title != "" && check.Output.Title != title {
		t.Errorf("got check %+v", check)
	}
}

// TestDownloads needs a server with too little memory for the file. The kernel then kills a part of git, which git reports like
// a broken connection.
func TestDownloads(t *testing.T) {
	// Without this, the fake GitHub would need the memory too.
	if output, err := exec.Command("git", "config", "--system", "core.bigFileThreshold", "1m").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	hub := serveSecrets(t)
	oneUnit(t, hub)

	t.Log("a commit that needs too much memory")
	hub.Checkout(t, "large")
	large := filepath.Join(hub.Work, "large")
	if err := os.WriteFile(large, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// git reads a file above 512 MiB piece by piece.
	if err := os.Truncate(large, 500<<20); err != nil {
		t.Fatal(err)
	}
	commit := hub.Push(t)
	hub.SetPullRequest(1, commit)
	waitFor(t, "an attempt that counts", func() bool { count, _ := attemptsOf(t, "1"); return count > 0 })
	hub.Checkout(t, "other")
	touch(t, hub)
	other := hub.Push(t)
	hub.SetPullRequest(2, other)
	expectCheck(t, hub, other, "")
	expectCheck(t, hub, commit, "Gave up")

	t.Log("an outage")
	hub.RefusePacks(http.StatusInternalServerError)
	hub.Checkout(t, "outage")
	touch(t, hub)
	waiting := hub.Push(t)
	hub.SetPullRequest(3, waiting)
	// The waits start at the poll interval of 200 ms and double each time, so this is after 6 attempts.
	waitFor(t, "6 attempts", func() bool { _, wait := attemptsOf(t, "3"); return wait >= 32*200*time.Millisecond })
	if count, _ := attemptsOf(t, "3"); count > 1 || len(hub.Checks(waiting)) > 0 {
		t.Errorf("the pull request was blamed for the outage: %d attempts count", count)
	}
	hub.RefusePacks(0)
	expectCheck(t, hub, waiting, "")

	// test/level3.sh looks at the server's processes now.
	if err := os.WriteFile("/data/downloaded", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the look at the processes", func() bool { return exists("/data/checked") })
}

// TestFilledVolume needs a small volume for all of the server's data.
func TestFilledVolume(t *testing.T) {
	hub := serveSecrets(t)
	oneUnit(t, hub)
	hub.Checkout(t, "filling")
	file, err := os.OpenFile(filepath.Join(hub.Work, "infrastructure", "network", "terragrunt.hcl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`
terraform {
  before_hook "fill" {
    commands = ["plan"]
    execute  = ["sh", "-c", "cat /dev/zero >'${get_terragrunt_dir()}/junk'"]
  }
}
`)
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	commit := hub.Push(t)
	hub.SetPullRequest(1, commit)
	waitFor(t, "an attempt that counts", func() bool { count, _ := attemptsOf(t, "1"); return count > 0 })
	hub.Checkout(t, "other")
	touch(t, hub)
	other := hub.Push(t)
	hub.SetPullRequest(2, other)
	expectCheck(t, hub, other, "")
	expectCheck(t, hub, commit, "Gave up")
	hub.Checkout(t, "last")
	touch(t, hub)
	last := hub.Push(t)
	hub.SetPullRequest(3, last)
	expectCheck(t, hub, last, "")

	// A hook applies something, and then the volume is full and the directory gone. So OpenTofu can create no errored.tfstate, but
	// says that it did. With a file in the downloads, those stay, and then there is no space for the run either.
	for i, before := range []string{"", ": >errored.tfstate"} {
		number := 4 + 2*i
		hub.Checkout(t, "main")
		hub.Checkout(t, fmt.Sprintf("applying-%d", number))
		network := filepath.Join(hub.Work, "infrastructure", "network")
		edit(t, filepath.Join(network, "terragrunt.hcl"), "root.hcl\")\n}\n", `root.hcl")
}

terraform {
  before_hook "apply" {
    commands = ["plan"]
    execute  = ["sh", "${get_terragrunt_dir()}/hook.sh"]
  }
}
`)
		if err := os.WriteFile(filepath.Join(network, "hook.sh"), []byte(before+fmt.Sprintf(`
echo x >>/data/cache/applied-%d
mkdir /data/work/plan/hook && cd /data/work/plan/hook
cat >main.tf <<'END'
resource "terraform_data" "test" {
  provisioner "local-exec" {
    command = "cd .. && rm -r hook; cat /dev/zero >junk"
  }
}
END
unset TF_CLI_ARGS TF_CLI_ARGS_plan TF_DATA_DIR
tofu init && tofu apply -auto-approve
exit 0
`, number)), 0o600); err != nil {
			t.Fatal(err)
		}
		applying := hub.Push(t)
		hub.SetPullRequest(number, applying)
		expectCheck(t, hub, applying, "A state may not be saved")
		log, err := os.ReadFile(onlyRun(t, fmt.Sprintf("pr%d", number), "private/log.txt"))
		if err != nil || !strings.Contains(string(log), "Failed to save state") && !strings.Contains(string(log), "Failed to persist state") ||
			strings.Contains(string(log), "Failed to create local state file") {
			t.Errorf("OpenTofu didn't lose the state as it should: %v\n%s", err, log)
		}
		hub.Checkout(t, "main")
		hub.Checkout(t, fmt.Sprintf("after-%d", number))
		touch(t, hub)
		after := hub.Push(t)
		hub.SetPullRequest(number+1, after)
		expectCheck(t, hub, after, "")
		if applied, err := os.ReadFile(fmt.Sprintf("/data/cache/applied-%d", number)); err != nil || string(applied) != "x\n" {
			t.Errorf("the hook applied %q, %v", applied, err)
		}
		if records, err := filepath.Glob(fmt.Sprintf("/data/state/blocked/*-pr%d*.json", number)); err != nil || len(records) != 1 {
			t.Errorf("got blocks %q, %v", records, err)
		}
	}
}

// TestSmallVolume needs a volume of 64 MiB for all of the server's data.
func TestSmallVolume(t *testing.T) {
	hub := serveSecrets(t)
	// Without a provider, a plan needs hardly any space.
	for _, dir := range []string{"app", "database", "dns", "network", "secrets"} {
		if err := os.RemoveAll(filepath.Join(hub.Work, "infrastructure", dir)); err != nil {
			t.Fatal(err)
		}
	}
	random := func(name string, size int) {
		data := make([]byte, size)
		_, _ = rand.Read(data)
		if err := os.WriteFile(filepath.Join(hub.Work, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	random("large", 8<<20)
	hub.Push(t)

	// Its objects fit, but then main can't be checked out next to them.
	hub.Checkout(t, "objects")
	random("infrastructure/larger", 50<<20)
	objects := hub.Push(t)
	hub.SetPullRequest(1, objects)
	waitFor(t, "an attempt that counts", func() bool { count, _ := attemptsOf(t, "1"); return count > 0 })

	// This one prints more than the volume can hold.
	hub.Checkout(t, "printing")
	file, err := os.OpenFile(filepath.Join(hub.Work, "infrastructure", "standalone", "terragrunt.hcl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`
terraform {
  before_hook "print" {
    commands = ["plan"]
    execute  = ["sh", "-c", "yes $(printf %01000d 0) | head -c 80000000"]
  }
}
`)
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	printing := hub.Push(t)
	hub.SetPullRequest(2, printing)
	expectCheck(t, hub, printing, "")
	var saved struct {
		LogCut int64 `json:"log_cut"`
	}
	record, err := os.ReadFile(onlyRun(t, "pr2", "run.json"))
	if err := errors.Join(err, json.Unmarshal(record, &saved)); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(onlyRun(t, "pr2", "private/log.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(log) > 17<<20 || saved.LogCut < 40<<20 || !strings.Contains(string(log), fmt.Sprintf("gruntled cut %d bytes here", saved.LogCut)) {
		t.Errorf("the log has %d bytes, and %d were cut", len(log), saved.LogCut)
	}

	expectCheck(t, hub, objects, "Gave up")
	hub.Checkout(t, "after")
	touch(t, hub)
	after := hub.Push(t)
	hub.SetPullRequest(3, after)
	expectCheck(t, hub, after, "")
}
