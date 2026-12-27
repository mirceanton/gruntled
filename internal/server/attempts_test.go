package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type attempt struct {
	Head    string `json:"head"`
	Count   int    `json:"count"`
	Running bool   `json:"running"`
	Crashed bool   `json:"crashed"`
}

func (e *environment) stateFile() string {
	return filepath.Join(filepath.Dir(e.work), "state", "pull-requests.json")
}

// attempts returns what is on disk about the attempts to plan a pull request.
func (e *environment) attempts(t *testing.T, pr int) attempt {
	t.Helper()
	var saved struct {
		PullRequests map[int]struct{ Attempts attempt } `json:"pull_requests"`
	}
	data, err := os.ReadFile(e.stateFile())
	if os.IsNotExist(err) {
		return attempt{}
	}
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil {
		t.Fatal(err)
	}
	return saved.PullRequests[pr].Attempts
}

// crash leaves behind what a server does that is killed during an attempt.
func (e *environment) crash(t *testing.T, pr int, commit string, count int) {
	t.Helper()
	write(t, e.stateFile(), fmt.Sprintf(`{"schema": 1, "pull_requests": {"%d": {"attempts": {"head": %q, "count": %d, "running": true}}}}`, pr, commit, count))
}

// shim runs commands before each git command that contains a text. exit ends the command.
func (e *environment) shim(t *testing.T, containing, commands string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in *%q*) %s ;; esac\nexec %q \"$@\"\n", containing, commands, real)
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.work), "bin", "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

// A commit can crash the server as soon as git reads it. Only a crash may count.
func TestAttemptIsSavedBeforeTheCommitIsFetched(t *testing.T) {
	e := setUp(t)
	commit := e.open(t, 1)
	e.github.StallGit(true)
	stop := e.start(t)
	eventually(t, "the attempt on disk", func() bool { return e.attempts(t, 1) == attempt{Head: commit, Count: 1, Running: true} })
	stop()
	if got := e.attempts(t, 1); got.Count != 0 || got.Running {
		t.Errorf("a shutdown left %+v", got)
	}
	e.github.StallGit(false)
	e.start(t)
	e.check(t, commit)
	e.waitForAnswers(t)
	if got := e.attempts(t, 1); got != (attempt{}) {
		t.Errorf("a plan left %+v", got)
	}
}

func TestNothingIsFetchedWithoutAnAttempt(t *testing.T) {
	e := setUp(t)
	commit := e.open(t, 1)
	stop := e.start(t)
	e.check(t, commit)
	stop()
	// Nothing can be renamed to a directory that isn't empty.
	if err := os.Remove(e.stateFile()); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(e.stateFile(), "x"), "")
	next := e.open(t, 2)
	e.start(t)
	eventually(t, "a report", func() bool { return strings.Contains(e.log.String(), "so no attempt to plan can start") })
	if strings.Contains(e.github.Received(), "want "+next) {
		t.Error("the commit was fetched")
	}
	if err := os.RemoveAll(e.stateFile()); err != nil {
		t.Fatal(err)
	}
	e.check(t, next)
}

func TestGivesUpAfterTheLastCrash(t *testing.T) {
	e := setUp(t)
	commit := e.open(t, 1)
	e.crash(t, 1, commit, 5)
	stop := e.start(t)
	const text = "gruntled gave up after 5 attempts, so nothing was planned. Push a new commit to try again."
	if check := e.check(t, commit); check.Conclusion != "failure" || check.Output.Title != "Gave up" || !strings.HasPrefix(check.Output.Summary, text) {
		t.Errorf("got check %+v", check)
	}
	if body := e.comment(t, 1, text); !strings.Contains(body, "gruntled plan: Gave up") {
		t.Errorf("got comment:\n%s", body)
	}
	e.checkPostsNothing(t, stop)
	if strings.Contains(e.github.Received(), "want "+commit) {
		t.Error("the commit was fetched once more")
	}
	if runs := e.runs(t); len(runs) != 1 || runs[0]["status"] != "failed" || runs[0]["not_planned"] != "gave_up" {
		t.Errorf("got runs %v", runs)
	}
	next := e.open(t, 1)
	if check := e.check(t, next); check.Conclusion != "success" {
		t.Errorf("got check %+v for a new commit", check)
	}
}

func TestCommitThatCrashedTheServerWaits(t *testing.T) {
	e := setUp(t)
	suspect := e.open(t, 1)
	e.crash(t, 1, suspect, 4)
	others := []string{e.open(t, 2), e.open(t, 3)}
	e.start(t)
	for _, commit := range append(others, suspect) {
		if check := e.check(t, commit); check.Conclusion != "success" {
			t.Errorf("got check %+v", check)
		}
	}
	log := e.log.String()
	if first := strings.Index(log, "msg=planning pr=1 "); first < strings.Index(log, "msg=planning pr=2 ") || first < strings.Index(log, "msg=planning pr=3 ") {
		t.Error("the commit that crashed the server went first")
	}
	if !strings.Contains(log, "counts against it") {
		t.Error("the log doesn't mention the crash")
	}
}

// Its wait is over, so only the order can keep it from holding up the others.
func TestCommitThatCrashedTheServerIsLast(t *testing.T) {
	e := setUp(t)
	suspect := e.open(t, 1)
	write(t, e.stateFile(), fmt.Sprintf(`{"schema": 1, "pull_requests": {"1": {"attempts": {"head": %q, "count": 2, "crashed": true}}}}`, suspect))
	e.open(t, 2)
	release := e.hold(t)
	e.start(t)
	e.waitForPlan(t)
	e.open(t, 3)
	e.waitForPoll(t)
	release()
	e.check(t, suspect)
	// Two runs of the same second aren't in order.
	var order []string
	for _, line := range strings.Split(e.log.String(), "\n") {
		if _, about, found := strings.Cut(line, "msg=planning pr="); found {
			order = append(order, about[:1])
		}
	}
	if !slices.Equal(order, []string{"2", "3", "1"}) {
		t.Errorf("planned in the order %v, want 2, 3, 1", order)
	}
}

// The commit of the last plan leaves its files on the volume of the others.
func TestVolumeThatAPullRequestFills(t *testing.T) {
	e := setUp(t)
	junk := func() bool {
		left, _ := filepath.Glob(filepath.Join(e.work, "plan", "infrastructure", "*", "junk"))
		return len(left) > 0
	}
	// Whatever isn't junk needs no space here.
	fill(t, func(string) bool { return junk() })
	commit := e.open(t, 1)
	write(t, filepath.Join(e.calls, "broken"), "touch network/junk; exit 1")
	e.start(t)
	if check := e.check(t, commit); check.Output.Title != "Gave up" {
		t.Errorf("got check %+v", check)
	}
	if got := strings.Count(e.log.String(), "msg=planning pr=1 "); got != 5 {
		t.Errorf("got %d attempts, want 5", got)
	}
	// Nothing else is planned now, but answers and the state need the space too.
	eventually(t, "the space", func() bool { return !junk() })
	if err := os.Remove(filepath.Join(e.calls, "broken")); err != nil {
		t.Fatal(err)
	}
	if check := e.check(t, e.open(t, 2)); check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}
	if strings.Contains(e.log.String(), "is full") {
		t.Error("the server refused to plan because of what a pull request left")
	}
}

// A server that was killed can leave all of this, and too little space to start anything.
func TestLeftoversOnAFullVolume(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	e.check(t, e.open(t, 1))
	run := e.runs(t)[0]["run_id"].(string)
	stop()
	scratch := filepath.Join(filepath.Dir(e.work), "scratch")
	leftovers := []string{
		filepath.Join(e.work, "plan", "infrastructure", "junk"), filepath.Join(e.work, "repo.git", "objects", "pack", "tmp_pack_x"),
		filepath.Join(scratch, run, "json", "x"),
	}
	foreign := filepath.Join(scratch, "20200101T000000Z-plan-pr1", "x")
	for _, file := range append(leftovers, foreign) {
		write(t, file, "")
	}
	fill(t, func(string) bool { return slices.ContainsFunc(leftovers, exists) })
	e.start(t)
	if check := e.check(t, e.open(t, 2)); check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}
	if !exists(foreign) {
		t.Error("something was deleted that doesn't belong to a run of this server")
	}
}

// The clone has the commits of every pull request.
func TestCloneThatFillsTheVolume(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	e.check(t, e.open(t, 1))
	stop()
	junk := filepath.Join(e.work, "repo.git", "objects", "junk")
	write(t, junk, "")
	fill(t, func(string) bool { return exists(junk) })
	e.start(t)
	if check := e.check(t, e.open(t, 2)); check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}
}

func TestUnsavedStateIsKept(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "committed")
	write(t, filepath.Join(e.github.Work, "infrastructure", "errored.tfstate"), "committed")
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	stop := e.start(t)
	e.check(t, commit)
	stop()
	write(t, filepath.Join(e.work, "plan", "infrastructure", ".terragrunt-cache", "x", "errored.tfstate"), marker)
	e.start(t)
	e.check(t, e.open(t, 2))
	kept, err := filepath.Glob(filepath.Join(e.work, "unsaved-state", "*"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("got %v, %v, want one state", kept, err)
	}
	if data, err := os.ReadFile(kept[0]); err != nil || string(data) != marker {
		t.Errorf("got %q, %v", data, err)
	}
	if !strings.Contains(e.log.String(), "a plan left a state that OpenTofu couldn't save") {
		t.Error("the log doesn't mention it")
	}
}

// Otherwise a pull request could fill the volume for good with files that nobody deletes.
func TestKeptStateIsLimited(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	e.check(t, e.open(t, 1))
	stop()
	for n, size := range []int64{40 << 20, 30 << 20, 1 << 40} {
		file := filepath.Join(e.work, "plan", fmt.Sprint("left-", n), "errored.tfstate")
		write(t, file, fmt.Sprint(n))
		// The files are sparse.
		if err := os.Truncate(file, size); err != nil {
			t.Fatal(err)
		}
	}
	e.start(t)
	if check := e.check(t, e.open(t, 2)); check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}
	kept, err := filepath.Glob(filepath.Join(e.work, "unsaved-state", "*"))
	if err != nil || len(kept) != 1 {
		t.Errorf("got %v, %v, want one state", kept, err)
	}
	if got := strings.Count(e.log.String(), "a state that OpenTofu couldn't save was deleted"); got != 2 {
		t.Errorf("the log mentions %d deleted states, want 2", got)
	}
}

// Everything that deletes something goes on at once here: runs expire right away, and each plan leaves something.
func TestCleanupsDoNotDisturbPlans(t *testing.T) {
	e := setUp(t)
	t.Setenv("GRUNTLED_RETAIN_RUNS", "1ns")
	t.Setenv("GRUNTLED_POLL_INTERVAL", "5ms")
	write(t, filepath.Join(e.calls, "broken"), "mkdir -p network/junk/a; touch network/junk/a/b; sleep 0.2")
	e.start(t)
	for round := range 4 {
		var commits []string
		for number := range 3 {
			commits = append(commits, e.open(t, number+1))
		}
		for _, commit := range commits {
			if check := e.check(t, commit); check.Conclusion != "success" {
				t.Errorf("round %d: got check %+v", round, check)
			}
		}
	}
	// Only the last plan of each pull request is left.
	eventually(t, "the old runs to go", func() bool {
		runs, err := filepath.Glob(filepath.Join(e.results, "runs", "*"))
		return err == nil && len(runs) == 3
	})
	if text := e.log.String(); strings.Contains(text, "level=ERROR") {
		t.Error("something failed")
	}
}

// A commit whose objects fit leaves too little space to check out the branch next to them. But if the branch never fits, that
// isn't the commit's fault.
func TestCommitThatLeavesNoSpaceForTheBranch(t *testing.T) {
	for _, always := range []bool{false, true} {
		t.Run(fmt.Sprintf("the branch never fits: %t", always), func(t *testing.T) {
			e := setUp(t)
			full := filepath.Join(e.calls, "full")
			fill(t, func(string) bool { return exists(full) })
			commit := e.open(t, 1)
			condition := fmt.Sprintf("GIT_DIR=%q git cat-file -e %s 2>/dev/null", filepath.Join(e.work, "repo.git"), commit)
			if always {
				condition = fmt.Sprintf("[ -e %q ]", filepath.Join(e.calls, "always"))
				write(t, filepath.Join(e.calls, "always"), "")
			}
			e.shim(t, "worktree add", fmt.Sprintf("if %s; then touch %q; sleep 0.1; rm %q; exit 128; fi", condition, full, full))
			e.start(t)
			if !always {
				if check := e.check(t, commit); check.Output.Title != "Gave up" {
					t.Errorf("got check %+v", check)
				}
				if got := strings.Count(e.log.String(), "msg=planning pr=1 "); got != 5 {
					t.Errorf("got %d attempts, want 5", got)
				}
				return
			}
			eventually(t, "many attempts", func() bool { return strings.Count(e.log.String(), "could not update") > 6 })
			if got := e.attempts(t, 1); got.Count > 1 || len(e.github.Checks(commit)) > 0 {
				t.Errorf("the pull request was blamed: %+v", got)
			}
			if err := os.Remove(filepath.Join(e.calls, "always")); err != nil {
				t.Fatal(err)
			}
			if check := e.check(t, commit); check.Conclusion != "success" {
				t.Errorf("got check %+v", check)
			}
		})
	}
}

// The checkout leaves so little space on a volume that not even the run can be created.
func TestCommitThatLeavesNoSpaceForARun(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "big")
	write(t, filepath.Join(e.github.Work, "infrastructure", "big"), "")
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	big, runs := filepath.Join(e.work, "plan", "infrastructure", "big"), filepath.Join(e.results, "runs")
	fill(t, func(string) bool { return exists(big) })
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	e.shim(t, "worktree add", fmt.Sprintf(`%q "$@"; code=$?; if [ -e %q ]; then chmod 500 %q; else chmod 700 %q; fi; exit $code`, real, big, runs, runs))
	t.Cleanup(func() { _ = os.Chmod(runs, 0o700) })
	e.start(t)
	if check := e.check(t, commit); check.Output.Title != "Gave up" {
		t.Errorf("got check %+v", check)
	}
	if got := strings.Count(e.log.String(), "msg=planning pr=1 "); got != 5 {
		t.Errorf("got %d attempts, want 5", got)
	}
}

// A damaged clone is rarely the commit's fault, but if it happens every time, it can be.
func TestDamagedCloneIsForgivenOnce(t *testing.T) {
	for _, step := range []string{"fetch", "checkout"} {
		t.Run(step, func(t *testing.T) {
			e := setUp(t)
			commit := e.open(t, 1)
			containing := map[string]string{"fetch": "refs/heads/main " + commit, "checkout": "worktree add"}[step]
			e.shim(t, containing, fmt.Sprintf("echo garbage >%q; exit 128", filepath.Join(e.work, "repo.git", "refs", "heads", "garbage")))
			e.start(t)
			if check := e.check(t, commit); check.Output.Title != "Gave up" {
				t.Errorf("got check %+v", check)
			}
			if got := strings.Count(e.log.String(), "msg=planning pr=1 "); got != 6 {
				t.Errorf("got %d attempts, want one that doesn't count and 5 that do", got)
			}
			if !strings.Contains(e.log.String(), "the clone was damaged") {
				t.Error("the clone wasn't damaged")
			}
		})
	}
}

// A server that can't plan still fetches each commit once, and that can fill the volume too.
func TestVolumeThatFillsWithoutAPlan(t *testing.T) {
	e := setUp(t)
	e.secret(t, "TG_CONFIG", "other.hcl")
	t.Setenv("GRUNTLED_POLL_INTERVAL", "10s")
	full, junk := filepath.Join(e.calls, "full"), filepath.Join(e.work, "repo.git", "objects", "junk")
	fill(t, func(string) bool { return exists(full) })
	commit := e.open(t, 1)
	e.shim(t, "refs/heads/main "+commit, fmt.Sprintf("touch %q %q; sleep 0.2; rm %q; exit 128", junk, full, full))
	e.start(t)
	eventually(t, "the attempt", func() bool { return strings.Contains(e.log.String(), "could not update") })
	if exists(junk) {
		t.Error("the volume stays full until the next plan")
	}
}

// Deleting what one pull request left can take longer than any limit. That isn't the next one's fault.
func TestSlowCleanupIsNobodysFault(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	e.check(t, e.open(t, 1))
	stop()
	const count = 20_000
	for n := range count {
		if err := os.MkdirAll(filepath.Join(e.work, "plan", "many", fmt.Sprint(n)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GRUNTLED_RUN_TIMEOUT", "300ms")
	e.start(t)
	commit := e.open(t, 2)
	eventually(t, "the limit", func() bool { return strings.Contains(e.log.String(), "deleting what earlier plans left takes longer") })
	if got := e.attempts(t, 2); got.Count > 0 || len(e.github.Checks(commit)) > 0 {
		t.Errorf("the pull request pays for it: %+v", got)
	}
	eventually(t, "the rest to be deleted", func() bool { return !exists(filepath.Join(e.work, "plan", "many")) })
}

// The fifth plan failed, but the server stopped before it knew whose fault that was.
func TestLastAttemptThatIsCancelled(t *testing.T) {
	e := setUp(t)
	commit := e.open(t, 1)
	e.crash(t, 1, commit, 4)
	checking := filepath.Join(e.calls, "checking")
	// Only the check after the plan hangs.
	write(t, filepath.Join(e.calls, "version"), fmt.Sprintf("if [ -e %q ]; then touch %q; sleep 60; fi", filepath.Join(e.calls, "started"), checking))
	write(t, filepath.Join(e.calls, "broken"), "exit 1")
	stop := e.start(t)
	eventually(t, "the check after the plan", func() bool { return exists(checking) })
	stop()
	for _, run := range e.runs(t) {
		if run["not_planned"] == "gave_up" {
			t.Errorf("got run %v", run)
		}
	}
	if got := e.attempts(t, 1); got.Count != 4 {
		t.Errorf("got %+v, want 4 attempts", got)
	}
}

// The comment has changed, but the server doesn't know. The pull request then goes back to the commit that it was about.
func TestCommentThatMayHaveChanged(t *testing.T) {
	e := setUp(t)
	first := e.open(t, 1)
	e.start(t)
	e.comment(t, 1, first[:7])
	e.waitForAnswers(t)
	e.unit(t, "network", destroy)
	second := e.github.Push(t)
	e.github.OnComment(func(r *http.Request) int {
		if r.Method == http.MethodPatch {
			e.github.SetPullRequest(1, first)
			e.github.OnComment(nil)
			e.github.LoseNextAnswer()
		}
		return 0
	})
	e.github.SetPullRequest(1, second)
	eventually(t, "the comment to change", func() bool { return strings.Contains(e.log.String(), "could not post the comment") })
	e.comment(t, 1, first[:7])
}

// Merging it no longer changes anything that is applied, so the comment must not say what would change.
func TestCommentAfterTheTargetChanged(t *testing.T) {
	e := setUp(t)
	e.github.Checkout(t, "own")
	e.unit(t, "network", destroy)
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	e.github.SetPullRequestInto("develop", 2, commit)
	stop := e.start(t)
	e.comment(t, 1, "HIGH risk")
	e.github.SetPullRequestInto("develop", 1, commit)
	if body := e.comment(t, 1, "targets a branch that gruntled doesn't apply"); strings.Contains(body, "HIGH") {
		t.Errorf("got comment:\n%s", body)
	}
	e.checkPostsNothing(t, stop)
	if comments := e.github.Comments(2); len(comments) > 0 {
		t.Errorf("got comments %+v", comments)
	}
	if checks := e.github.Checks(commit); len(checks) != 1 || checks[0].Conclusion != "neutral" || checks[0].Output.Title != "High risk" {
		t.Errorf("got checks %+v", checks)
	}
	e.github.SetPullRequest(1, commit)
	e.comment(t, 1, "HIGH risk")
	if runs := e.runs(t); len(runs) != 1 {
		t.Errorf("got runs %v", runs)
	}
}

func TestServerThatCannotPlanComparesOnce(t *testing.T) {
	e := setUp(t)
	if err := os.RemoveAll(filepath.Join(e.secrets, "terragrunt")); err != nil {
		t.Fatal(err)
	}
	compared := filepath.Join(e.calls, "compared")
	e.shim(t, " merge-tree", fmt.Sprintf("echo x >>%q", compared))
	attempts := func() int { return strings.Count(e.log.String(), "could not update") }
	commit := e.open(t, 1)
	e.start(t)
	eventually(t, "many attempts", func() bool { return attempts() > 7 })
	if data, err := os.ReadFile(compared); err != nil || string(data) != "x\n" {
		t.Errorf("compared more or less than once: %q, %v", data, err)
	}

	// Without a comparison, there are more and more seconds between the attempts, and the details say why.
	e.github.RefusePacks(http.StatusInternalServerError)
	e.open(t, 1)
	time.Sleep(1500 * time.Millisecond)
	// The waits are 20 ms and double each time.
	if n := strings.Count(e.github.Received(), "command=fetch"); n < 3 || n > 9 {
		t.Errorf("fetched %d times in all, want fewer and fewer", n)
	}
	e.github.RefusePacks(0)
	e.secret(t, "AWS_SECRET_ACCESS_KEY", "first")
	e.github.SetPullRequest(1, commit)
	e.check(t, commit)
}

func TestAnswerAfterTheSelfCheckTookTooLong(t *testing.T) {
	e := setUp(t)
	t.Setenv("GRUNTLED_RUN_TIMEOUT", "2s")
	write(t, filepath.Join(e.calls, "version"), "sleep 60")
	e.github.Checkout(t, "docs")
	write(t, filepath.Join(e.github.Work, "README.md"), "new")
	docs := e.github.Push(t)
	e.github.SetPullRequest(1, docs)
	e.start(t)
	if check := e.check(t, docs); check.Output.Title != "No infrastructure changes" {
		t.Errorf("got check %+v", check)
	}
}

func TestComparisonThatFails(t *testing.T) {
	e := setUp(t)
	commit := e.open(t, 1)
	e.shim(t, " diff-tree", "exit 1")
	e.start(t)
	if check := e.check(t, commit); check.Output.Title != "Gave up" {
		t.Errorf("got check %+v", check)
	}
	if log := e.log.String(); !strings.Contains(log, "what the pull request changes could not be worked out") || strings.Contains(log, "checked out") {
		t.Error("the log gives the wrong reason")
	}
}

// Whatever a comparison is doing must end with the pull request, with the server and at the time limit.
func TestComparisonThatHangs(t *testing.T) {
	for _, command := range []string{"ls-tree", "merge-tree", "cat-file", "diff-tree"} {
		t.Run(command, func(t *testing.T) {
			e := setUp(t)
			t.Setenv("GRUNTLED_RUN_TIMEOUT", "3s")
			hanging := filepath.Join(e.calls, "hanging")
			hangs := func() bool { return os.Remove(hanging) == nil }
			e.github.Checkout(t, "links")
			commit := e.github.PushLinks(t, []byte("x"), "docs/x")
			e.shim(t, " "+command, fmt.Sprintf("touch %q; sleep 60; exit 1", hanging))
			e.github.SetPullRequest(1, commit)
			stop := e.start(t)
			eventually(t, "the comparison", hangs)
			e.github.ClosePullRequest(1)
			eventually(t, "the attempt to be cancelled", func() bool { return strings.Contains(e.log.String(), "the plan was cancelled") })
			e.github.SetPullRequest(1, commit)
			eventually(t, "the time limit", func() bool { return strings.Contains(e.log.String(), "longer than GRUNTLED_RUN_TIMEOUT") })
			_ = hangs()
			eventually(t, "the comparison", hangs)
			began := time.Now()
			stop()
			if took := time.Since(began); took > 5*time.Second {
				t.Errorf("stopping took %v", took)
			}
		})
	}
}
