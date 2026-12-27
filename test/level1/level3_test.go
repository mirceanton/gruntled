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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/test/github"
)

// TestServe plays GitHub for a server that test/level3.sh runs from the real image in another container. They share the
// secrets and the server's volume.
func TestServe(t *testing.T) {
	const keyFile = "/secrets/app/private-key.pem"
	secret := func(name, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join("/secrets/terragrunt", name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"/secrets/app", "/secrets/terragrunt"} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "TF_ENCRYPTION"} {
		secret(name, os.Getenv(name))
	}
	hub := github.Start(t, ":8080")
	hub.NewKey(t, keyFile)
	if err := os.CopyFS(hub.Work, os.DirFS(appliedProject(t))); err != nil {
		t.Fatal(err)
	}
	hub.Push(t)
	// The UI container mounts this directory, so it must exist before the server creates it.
	if err := os.Mkdir("/data/results", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/secrets/ready", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	push := func(number int) string {
		t.Helper()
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

	t.Log("a new commit that replaces a resource, while main moves")
	hub.Checkout(t, "main")
	edit(t, filepath.Join(hub.Work, "infrastructure/standalone/main.tf"), "output ", "output \"added_to_main\" {\n  value = 1\n}\n\noutput ")
	hub.Push(t)
	hub.Checkout(t, "create")
	edit(t, filepath.Join(hub.Work, "infrastructure/database/main.tf"), "byte_length = 4", "byte_length = 8")
	expect(push(1), "neutral", "| `standalone` | changes | 0 | 0 | 0 | 0 | 1 output |")

	t.Log("a failed unit, and a plan that shows the marker")
	hub.Checkout(t, "marker")
	applyScenario(t, "plan-failure", hub.Work)
	edit(t, filepath.Join(hub.Work, "infrastructure/secrets/main.tf"), `sensitive("`, `sensitive("NEW-`)
	expect(push(2), "failure", "| `database` | failed | - |", "| `dns` | blocked | - |", "| `secrets` | changes | 0 | 1 |")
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
	secret("AWS_SECRET_ACCESS_KEY", "wrong")
	expect(push(3), "failure", "| `network` | failed | - |")
	secret("AWS_SECRET_ACCESS_KEY", os.Getenv("AWS_SECRET_ACCESS_KEY"))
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

	received := hub.Received()
	for _, private := range []string{
		marker, "fails to plan on purpose", "terraform_data", "random_", "database_password", "mock-", "PRIVATE KEY",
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

// checkUI opens the links that GitHub got in the private UI, which test/level3.sh runs in another container.
func checkUI(t *testing.T, hub *github.Server, commits ...string) {
	t.Helper()
	const public = "https://gruntled.example.invalid"
	open := func(method, link string) (int, string) {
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
	expect := func(link string, parts ...string) {
		t.Helper()
		code, page := open(http.MethodGet, link)
		if code != http.StatusOK {
			t.Errorf("%s: got %d", link, code)
		}
		for _, part := range parts {
			if !strings.Contains(page, part) {
				t.Errorf("%s: %q is missing from:\n%s", link, part, page)
			}
		}
	}
	t.Log("the private UI")
	for _, commit := range commits {
		expect(hub.Checks(commit)[0].DetailsURL, "units with no changes")
	}
	expect(hub.Checks(commits[0])[0].DetailsURL, github.Title(1), "Low risk:", "terraform_data", "will be created", "To create")
	failed := public + "/runs/" + filepath.Base(runs(t, "pr2")[0])
	expect(failed, "The plan failed:", "fails to plan on purpose", marker, "What Terragrunt and OpenTofu printed")
	expect(public+"/", github.Repo[strings.Index(github.Repo, "/")+1:], "#2 has no complete plan", "Open pull requests", github.Title(4), "Recent runs")
	expect(public+"/runs?kind=PR+plan&result=Failed", "Showing 2 of ")
	if code, _ := open(http.MethodPost, failed); code != http.StatusMethodNotAllowed {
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
		saveRun(t, results, "plan", 50, 8, commit),
	}
	closed := saveRun(t, results, "plan", 60, 99, commit)
	apply, drift := saveRun(t, results, "apply", 91, 0, ""), saveRun(t, results, "drift", 41, 0, "")
	hub.SetPullRequest(8, commit)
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
	if len(runs(t, "pr8")) != 1 || len(hub.Checks(commit)) > 0 {
		t.Error("the commit with an old plan was planned again")
	}
	hub.ClosePullRequest(8)
}

// TestFullResults runs a server of its own, whose results are on a volume without any space.
func TestFullResults(t *testing.T) {
	hub := github.Start(t, "127.0.0.1:0")
	if err := os.CopyFS(hub.Work, os.DirFS(appliedProject(t))); err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(filepath.Join(hub.Work, "big"), big, 0o600); err != nil {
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

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); !done(); time.Sleep(100 * time.Millisecond) {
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
