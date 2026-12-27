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
	"strings"
	"syscall"
	"testing"
	"time"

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
	// The UI container mounts this directory, so it must exist before the server creates it.
	if err := os.Mkdir("/data/results", 0o700); err != nil {
		t.Fatal(err)
	}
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

	received := hub.Received()
	for _, private := range []string{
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
	read := serve(t, hub, "GRUNTLED_RUN_TIMEOUT=30s", "GRUNTLED_SCRATCH_DIR="+scratch)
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
			if err == nil && strings.Contains(string(data), `"running"`) {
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
	for n := range 40_000 {
		dir := filepath.Join(hub.Work, "infrastructure", "zz", fmt.Sprint(n))
		if err := errors.Join(os.MkdirAll(dir, 0o700), os.Symlink(target, filepath.Join(dir, "x"))); err != nil {
			t.Fatal(err)
		}
	}
	deep := hub.Push(t)
	hub.SetPullRequest(13, deep)
	if check := check("the deep links", deep); check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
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
}
