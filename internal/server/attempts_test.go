package server_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/run"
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
	const text = "gruntled gave up after 5 attempts, so nothing was planned. Push a new commit or comment `/gruntled-retry` to try again."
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

// unsaved returns the paths of the states that plans left, below the directory where they are kept.
func (e *environment) unsaved(t *testing.T) []string {
	t.Helper()
	root := filepath.Join(e.work, "unsaved-state")
	files, err := filepath.Glob(filepath.Join(root, "*", "*", "errored.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	for i, file := range files {
		files[i], _ = filepath.Rel(root, file)
	}
	return files
}

// blocks returns the blocks in the server's state directory. They must all be about the whole work directory.
func (e *environment) blocks(t *testing.T) []block.Block {
	t.Helper()
	blocks, err := block.List(filepath.Join(filepath.Dir(e.work), "state"))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if b.Dir != e.work || !b.IsHere(e.work) {
			t.Errorf("got block %+v", b)
		}
	}
	return blocks
}

func (e *environment) unblock() error {
	_, err := run.Unblock(run.Config{Repo: filepath.Join(e.work, "plan"), State: filepath.Join(filepath.Dir(e.work), "state")})
	return err
}

// A hook can apply something. Wherever OpenTofu leaves the state then, applies are blocked, and other pull requests get plans.
func TestUnsavedStateOfAHook(t *testing.T) {
	const findDownloads = "for word; do [ \"$last\" != --download-dir ] || downloads=$word; last=$word; done; mkdir -p \"$downloads/x\"; "
	for name, test := range map[string]struct {
		hook string
		file bool
	}{
		"downloads": {findDownloads + "echo lost >$downloads/x/errored.tfstate", true},
		"source":    {"echo lost >network/errored.tfstate", true},
		"root":      {"echo lost >../errored.tfstate", true},
		"printed":   {"echo '| Error: Failed to create local state file'", false},
		"no file":   {"echo '| Error: Failed to persist state to backend'", false},
		"failed":    {"echo lost >network/errored.tfstate; kill -9 $$", true},
	} {
		t.Run(name, func(t *testing.T) {
			e := setUp(t)
			write(t, filepath.Join(e.calls, "broken"), test.hook)
			e.start(t)
			first := e.open(t, 7)
			if check := e.check(t, first); check.Conclusion != "failure" {
				t.Errorf("got check %+v", check)
			} else if !strings.Contains(check.Output.Title, "A state may not be saved") || strings.Contains(e.log.String(), "unexpected problem") {
				t.Errorf("neither the check nor the log says why: %+v", check)
			}
			if test.file {
				eventually(t, "the state to be moved, also without another plan", func() bool { return len(e.unsaved(t)) == 1 })
			}
			if err := os.Remove(filepath.Join(e.calls, "broken")); err != nil {
				t.Fatal(err)
			}
			if check := e.check(t, e.open(t, 8)); check.Conclusion != "success" {
				t.Errorf("got check %+v for another pull request", check)
			}
			if got := strings.Count(e.log.String(), "msg=planning pr=7 "); got != 1 {
				t.Errorf("the commit was planned %d times", got)
			}
			if blocks := e.blocks(t); len(blocks) != 1 || !strings.Contains(blocks[0].RunID, "pr7") {
				t.Errorf("got blocks %+v, want one that names the run", blocks)
			}
			kept := e.unsaved(t)
			if !test.file {
				if err := e.unblock(); len(kept) != 0 || err != nil {
					t.Errorf("got %q and error %v", kept, err)
				}
				return
			}
			if len(kept) != 1 || !strings.HasPrefix(kept[0], "pr-7/") {
				t.Fatalf("got %q, want one state", kept)
			}
			file := filepath.Join(e.work, "unsaved-state", kept[0])
			if data, err := os.ReadFile(file); err != nil || string(data) != "lost\n" {
				t.Errorf("got %q, %v", data, err)
			}
			if about, err := os.ReadFile(filepath.Join(filepath.Dir(file), "about.txt")); err != nil || !strings.Contains(string(about), filepath.Join(e.work, "plan")) {
				t.Errorf("got %q, %v", about, err)
			}
			if err := e.unblock(); !errors.As(err, new(*run.StillUnsavedError)) {
				t.Errorf("got error %v although the state is still there", err)
			}
			if err := errors.Join(os.Remove(file), e.unblock()); err != nil || len(e.blocks(t)) != 0 {
				t.Errorf("got error %v", err)
			}
		})
	}
}

// Whenever the server is killed, the next one keeps a state that a plan left, and doesn't block because of anything else.
func TestKilledAroundAnUnsavedState(t *testing.T) {
	for name, test := range map[string]struct {
		file string
		want string
	}{
		"before the checkout":                 {"", ""},
		"before Terragrunt starts":            {"plan/infrastructure/network/terragrunt.hcl", ""},
		"during the plan":                     {"plan/infrastructure/.terragrunt-cache/x/errored.tfstate", "pr-1/"},
		"between the move and the block":      {"unsaved-state/pr-3/hash/errored.tfstate", "pr-3/hash/"},
		"after a move that failed, like this": {".gruntled-unsaved-pr-4/errored.tfstate", "pr-4/"},
	} {
		t.Run(name, func(t *testing.T) {
			e := setUp(t)
			stop := e.start(t)
			e.check(t, e.open(t, 1))
			stop()
			if test.file != "" {
				write(t, filepath.Join(e.work, test.file), marker)
			}
			e.start(t)
			if check := e.check(t, e.open(t, 2)); check.Conclusion != "success" {
				t.Errorf("got check %+v", check)
			}
			kept, blocks := e.unsaved(t), e.blocks(t)
			if test.want == "" {
				if len(kept) != 0 || len(blocks) != 0 {
					t.Errorf("got states %q and blocks %+v", kept, blocks)
				}
				return
			}
			if len(kept) != 1 || !strings.HasPrefix(kept[0], test.want) || len(blocks) != 1 {
				t.Fatalf("got states %q and blocks %+v", kept, blocks)
			}
			if data, err := os.ReadFile(filepath.Join(e.work, "unsaved-state", kept[0])); err != nil || string(data) != marker {
				t.Errorf("got %q, %v", data, err)
			}
		})
	}
}

// Each attempt would create the hook's resources once more. So there is only one, also if its run can't be saved, or if the
// server is killed or stopped.
func TestPlanThatLeftAStateIsNotRepeated(t *testing.T) {
	const hook = "echo x >>$calls/applied; echo THE-STATE; echo 'Failed to save state'; "
	applied := func(t *testing.T, e *environment) {
		t.Helper()
		if text, err := os.ReadFile(filepath.Join(e.calls, "applied")); err != nil || string(text) != "x\n" {
			t.Errorf("the hook applied %q, %v", text, err)
		}
	}
	expect := func(t *testing.T, e *environment, commit string) {
		t.Helper()
		if check := e.check(t, commit); check.Output.Title != "A state may not be saved" || strings.Contains(fmt.Sprint(check), "THE-STATE") {
			t.Errorf("got check %+v", check)
		}
		applied(t, e)
		if len(e.blocks(t)) == 0 {
			t.Error("nothing is blocked")
		}
	}
	t.Run("full volume", func(t *testing.T) {
		e := setUp(t)
		junk := filepath.Join(e.work, "plan", "infrastructure", "network", "junk")
		fill(t, func(string) bool { return exists(junk) })
		// The results are really unusable for as long as the volume looks full.
		write(t, filepath.Join(e.calls, "broken"), hook+"touch network/junk")
		e.start(t)
		commit := e.open(t, 1)
		expect(t, e, commit)
		logs, err := filepath.Glob(filepath.Join(e.results, "runs", "*", "private", "log.txt"))
		if err != nil || len(logs) != 1 {
			t.Fatalf("got logs %q, %v", logs, err)
		}
		if text, err := os.ReadFile(logs[0]); err != nil || !strings.Contains(string(text), "THE-STATE") {
			t.Errorf("the log lacks the state: %v", err)
		}
		if exists(junk) {
			t.Error("the checkout is still there")
		}
	})
	t.Run("results that can't be written to", func(t *testing.T) {
		e := setUp(t)
		runs := filepath.Join(e.results, "runs")
		write(t, filepath.Join(e.calls, "broken"), hook+"mv '"+runs+"' '"+runs+".gone'; touch '"+runs+"'")
		stop := e.start(t)
		commit := e.open(t, 1)
		eventually(t, "a report", func() bool { return strings.Contains(e.log.String(), "could not update the pull request") })
		time.Sleep(time.Second)
		applied(t, e)
		// It must survive a restart too.
		stop()
		e.start(t)
		time.Sleep(500 * time.Millisecond)
		applied(t, e)
		if err := errors.Join(os.Remove(runs), os.Rename(runs+".gone", runs)); err != nil {
			t.Fatal(err)
		}
		expect(t, e, commit)
	})
	t.Run("stopped during the plan", func(t *testing.T) {
		e := setUp(t)
		write(t, filepath.Join(e.calls, "broken"), hook+"sleep 60")
		stop := e.start(t)
		commit := e.open(t, 1)
		eventually(t, "the hook", func() bool { return exists(filepath.Join(e.calls, "applied")) })
		time.Sleep(100 * time.Millisecond)
		stop()
		e.start(t)
		expect(t, e, commit)
	})
	t.Run("crash", func(t *testing.T) {
		e := setUp(t)
		commit := e.open(t, 1)
		e.crash(t, 1, commit, 1)
		write(t, filepath.Join(e.work, ".gruntled"), "")
		write(t, filepath.Join(e.work, ".gruntled-plan"), "1")
		write(t, filepath.Join(e.work, "plan", "errored.tfstate"), "")
		write(t, filepath.Join(e.calls, "applied"), "x\n")
		write(t, filepath.Join(e.calls, "broken"), hook)
		e.start(t)
		expect(t, e, commit)
	})
}

// After a checkout that failed, the server tries main alone. A state in there wasn't left by a plan.
func TestCheckoutThatFailsWhileMainHasAState(t *testing.T) {
	e := setUp(t)
	file := filepath.Join(e.github.Work, "infrastructure", "errored.tfstate")
	write(t, file, "old")
	e.github.Push(t)
	e.github.Checkout(t, "feature")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	commit := e.github.Push(t)
	e.github.SetPullRequest(1, commit)
	// Only the first checkout fails.
	once := filepath.Join(e.calls, "once")
	e.shim(t, "worktree add", fmt.Sprintf("[ -e '%s' ] || { touch '%s'; exit 1; }", once, once))
	e.start(t)
	if check := e.check(t, commit); check.Conclusion != "failure" {
		t.Errorf("got check %+v", check)
	}
	e.check(t, e.open(t, 2))
	if kept, blocks := e.unsaved(t), e.blocks(t); len(kept) != 0 || len(blocks) != 0 {
		t.Errorf("got states %q and blocks %+v", kept, blocks)
	}
}

// Nothing is lost with a file that is committed, so it only fails the pull request.
func TestCommittedState(t *testing.T) {
	for name, commit := range map[string]func(dir string) error{
		"file": func(dir string) error { return os.WriteFile(filepath.Join(dir, "errored.tfstate"), nil, 0o600) },
		"link": func(dir string) error { return os.Symlink("elsewhere", filepath.Join(dir, "errored.tfstate")) },
	} {
		t.Run(name, func(t *testing.T) {
			e := setUp(t)
			e.github.Checkout(t, "feature")
			dir := filepath.Join(e.github.Work, "infrastructure", "secret-name", ".terragrunt-cache", "a", "b")
			if err := errors.Join(os.MkdirAll(dir, 0o700), commit(dir)); err != nil {
				t.Fatal(err)
			}
			head := e.github.Push(t)
			e.github.SetPullRequest(1, head)
			e.start(t)
			check := e.check(t, head)
			if check.Conclusion != "failure" || !strings.Contains(check.Output.Summary, "contains an `errored.tfstate`") ||
				strings.Contains(fmt.Sprint(check), "secret-name") {
				t.Errorf("got check %+v", check)
			}
			if kept, blocks := e.unsaved(t), e.blocks(t); len(kept) != 0 || len(blocks) != 0 || exists(filepath.Join(e.work, "plan")) {
				t.Errorf("got states %q and blocks %+v", kept, blocks)
			}
		})
	}
}

// Otherwise a pull request could fill the volume for good with files that nobody deletes.
func TestKeptStatesAreLimited(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	e.check(t, e.open(t, 1))
	stop()
	for owner := range 4 {
		sparse(t, filepath.Join(e.work, "unsaved-state", fmt.Sprint("pr-", owner+10), "hash", "errored.tfstate"), 13<<20)
	}
	// The server was killed before it could empty this one.
	left := filepath.Join(e.work, "unsaved-state", "pr-20", "not-kept", "errored.tfstate")
	sparse(t, left, 1<<40)
	for n, size := range []int64{8 << 20, 8 << 20, 5 << 20, 17 << 20, 1 << 40} {
		sparse(t, filepath.Join(e.work, "plan", fmt.Sprint("left-", n), "errored.tfstate"), size)
	}
	if err := os.Symlink("nowhere", filepath.Join(e.work, "plan", "errored.tfstate")); err != nil {
		t.Fatal(err)
	}
	e.start(t)
	if check := e.check(t, e.open(t, 2)); check.Conclusion != "success" {
		t.Errorf("got check %+v", check)
	}
	// The order in which files are found isn't defined, so either size of the ones that fit can be kept.
	var own []string
	size := int64(0)
	for _, file := range e.unsaved(t) {
		if strings.HasPrefix(file, "pr-1/") {
			own = append(own, file)
			info, err := os.Lstat(filepath.Join(e.work, "unsaved-state", file))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(file, "not-kept") && info.Mode().IsRegular() && info.Size() != 0 {
				t.Errorf("got %d bytes in place of the files that don't fit", info.Size())
			} else if info.Mode().IsRegular() {
				size += info.Size()
			}
		}
	}
	if len(own) != 2 || size != 8<<20 && size != 5<<20 {
		t.Errorf("got %q with %d bytes, want one of the states and an empty file", own, size)
	}
	if info, err := os.Lstat(left); err != nil || info.Size() != 0 {
		t.Errorf("an old placeholder wasn't emptied: %v", err)
	}
	about, err := os.ReadFile(filepath.Join(e.work, "unsaved-state", "pr-1", "not-kept", "about.txt"))
	if err != nil || strings.Count(string(about), "\n") != 1 || !strings.Contains(string(about), "files with this name weren't kept") {
		t.Errorf("got %q, %v", about, err)
	}
	if blocks := e.blocks(t); len(blocks) != 1 {
		t.Errorf("got blocks %+v", blocks)
	}
	if got := strings.Count(e.log.String(), "a state that OpenTofu couldn't save was deleted"); got != 1 {
		t.Errorf("the log mentions deleted states %d times", got)
	}
}

func sparse(t *testing.T, file string, size int64) {
	t.Helper()
	write(t, file, "")
	if err := os.Truncate(file, size); err != nil {
		t.Fatal(err)
	}
}

// Then the whole checkout stays, and doesn't keep others from being planned. It is dealt with once that works again.
func TestStateThatCannotBeMoved(t *testing.T) {
	e := setUp(t)
	stop := e.start(t)
	e.check(t, e.open(t, 1))
	stop()
	unsaved := filepath.Join(e.work, "unsaved-state")
	if err := os.RemoveAll(unsaved); err != nil {
		t.Fatal(err)
	}
	write(t, unsaved, "in the way")
	write(t, filepath.Join(e.work, "plan", "infrastructure", "errored.tfstate"), marker)
	// There is one already, with another state.
	write(t, filepath.Join(e.work, ".gruntled-unsaved-pr-1", "errored.tfstate"), "another")
	stop = e.start(t)
	for number := 2; number < 4; number++ {
		if check := e.check(t, e.open(t, number)); check.Conclusion != "success" {
			t.Errorf("got check %+v", check)
		}
	}
	stop()
	aside := filepath.Join(e.work, ".gruntled-unsaved-pr-1.2")
	if data, err := os.ReadFile(filepath.Join(aside, "infrastructure", "errored.tfstate")); err != nil || string(data) != marker {
		t.Errorf("got %q, %v", data, err)
	}
	if blocks := e.blocks(t); len(blocks) != 1 {
		t.Errorf("got blocks %+v", blocks)
	}
	if err := e.unblock(); !errors.As(err, new(*run.StillUnsavedError)) {
		t.Errorf("got error %v although the state is still there", err)
	}
	if err := os.Remove(unsaved); err != nil {
		t.Fatal(err)
	}
	e.start(t)
	e.check(t, e.open(t, 4))
	if kept := e.unsaved(t); len(kept) != 2 || !strings.HasPrefix(kept[0], "pr-1/") || !strings.HasPrefix(kept[1], "pr-1/") || exists(aside) {
		t.Errorf("got %q", kept)
	}
	if blocks := e.blocks(t); len(blocks) != 1 {
		t.Errorf("got blocks %+v", blocks)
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
