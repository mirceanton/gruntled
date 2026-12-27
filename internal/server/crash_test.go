package server_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/server"
	"github.com/mirceanton/gruntled/internal/store"
)

// TestServerProcess isn't a test, but a server that another test can kill.
func TestServerProcess(t *testing.T) {
	if os.Getenv("SERVER_TO_KILL") == "" {
		t.Skip("only startKillable runs this")
	}
	if err := server.Run(t.Context(), os.Stdout); err != nil {
		t.Fatal(err)
	}
}

// startKillable starts a server in a process of its own. kill sends it SIGKILL, and leaves alone what it has started.
func (e *environment) startKillable(t *testing.T) (kill func()) {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestServerProcess$")
	command.Env = append(os.Environ(), "SERVER_TO_KILL=yes")
	command.Stdout, command.Stderr = e.log, e.log
	// What it started has the same output, and can outlive it.
	command.WaitDelay = time.Millisecond
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	kill = func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	}
	t.Cleanup(kill)
	return kill
}

type savedAttempts struct {
	Head                       string
	Count                      int
	Running, Applying, Blocked bool
	GaveUp                     bool `json:"gave_up"`
}

func (e *environment) applyAttempts(t *testing.T) savedAttempts {
	t.Helper()
	var saved struct{ Attempts savedAttempts }
	if text := e.lastApplied(t); text != "" {
		if err := json.Unmarshal([]byte(text), &saved); err != nil {
			t.Fatal(err)
		}
	}
	return saved.Attempts
}

func remove(t *testing.T, files ...string) {
	t.Helper()
	for _, file := range files {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
}

// killedWhile pushes a commit and kills the server while hold keeps Terragrunt from going on: "hold" during the plan of the apply
// and "hold-apply" once it applies. started is the file that says that it has come so far.
func (e *environment) killedWhile(t *testing.T, hold, started string) (commit string) {
	t.Helper()
	kill := e.startKillable(t)
	e.waitForDrift(t, 1)
	remove(t, filepath.Join(e.calls, "started"))
	hold = filepath.Join(e.calls, hold)
	write(t, hold, "")
	commit = e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, started)) })
	kill()
	// What it started goes on and ends.
	remove(t, hold)
	return commit
}

// unblocked does what gruntled unblock does after someone has recovered every state.
func (e *environment) unblocked(t *testing.T) {
	t.Helper()
	blocks, err := block.List(e.state())
	if err != nil || len(blocks) == 0 {
		t.Fatalf("got blocks %v, %v", blocks, err)
	}
	for _, b := range blocks {
		if err := b.Remove(); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *environment) block(t *testing.T) {
	t.Helper()
	if err := block.Add(e.state(), block.Block{Dir: e.work, Checkout: block.AnyCheckout}); err != nil {
		t.Fatal(err)
	}
}

// Whenever the operator recovers the state and clears the block, the server must know that the commit had begun to be applied.
func TestKilledApplyIsNotRepeated(t *testing.T) {
	for _, when := range []string{"while the server is stopped", "while GitHub is down"} {
		t.Run(when, func(t *testing.T) {
			e := applying(t)
			lost := e.killedWhile(t, "hold-apply", "started-apply")
			// The stand-in for OpenTofu isn't used here, so its block is missing.
			e.block(t)
			if when == "while the server is stopped" {
				e.unblocked(t)
				e.start(t)
			} else {
				e.github.SetDown(true)
				e.start(t)
				eventually(t, "a poll", func() bool { return strings.Contains(e.log.String(), "GitHub is unavailable") })
				e.unblocked(t)
				e.github.SetDown(false)
			}
			e.waitForPoll(t)
			e.waitForPoll(t)
			if applies, attempts := e.of(t, "apply"), e.applyAttempts(t); len(applies) != 1 || attempts.Head != lost || !attempts.GaveUp {
				t.Errorf("got applies %v and attempts %+v", applies, attempts)
			}
			if !strings.Contains(e.log.String(), `next="it isn't applied again, only the next push"`) {
				t.Error("the log doesn't say that it isn't applied again")
			}
			// Even without a change of infrastructure files, the next one is.
			e.waitForApplied(t, e.push(t, "", ""))
		})
	}
}

// Before anything is applied, a crash can't lose a state, but it still counts.
func TestApplyThatIsKilledDuringItsPlanIsRepeated(t *testing.T) {
	e := applying(t)
	commit := e.killedWhile(t, "hold", "started")
	if attempts := e.applyAttempts(t); !attempts.Running || attempts.Applying {
		t.Errorf("got attempts %+v", attempts)
	}
	e.start(t)
	e.waitForApplied(t, commit)
	if applies := e.of(t, "apply"); len(applies) != 2 || applies[1]["attempt"] != 2.0 {
		t.Errorf("got applies %v", applies)
	}
}

// The plan JSON has secrets in plain text, and the log can have the only copy of a state.
func TestScratchOfAKilledApply(t *testing.T) {
	e := applying(t)
	e.killedWhile(t, "hold-apply", "started-apply")
	dir := filepath.Join(os.Getenv("GRUNTLED_SCRATCH_DIR"), e.of(t, "apply")[0]["run_id"].(string))
	secret, foreign := filepath.Join(dir, "json", "network", "tfplan.json"), filepath.Join(filepath.Dir(dir), "20260101T000000Z-apply", "json")
	write(t, secret, marker)
	write(t, foreign, "")
	e.start(t)
	// The fake Terragrunt that outlived the server can still write something after the first cleanup.
	eventually(t, "the cleanup", func() bool {
		e.push(t, "network", destroy)
		left, err := os.ReadDir(dir)
		return err == nil && len(left) == 1 && left[0].Name() == "log.txt"
	})
	if !exists(foreign) {
		t.Error("the scratch of someone else is gone")
	}
}

// A stop lets an apply finish, and starts nothing else.
func TestStopWaitsForAnApply(t *testing.T) {
	e := applying(t)
	stop := e.started(t)
	hold := filepath.Join(e.calls, "hold-apply")
	write(t, hold, "")
	commit := e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, "started-apply")) })
	pr := e.open(t, 1)
	e.waitForPoll(t)
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	eventually(t, "the stop", func() bool { return strings.Contains(e.log.String(), "the server finishes the apply that is running") })
	select {
	case <-stopped:
		t.Error("the server didn't wait")
	case <-time.After(300 * time.Millisecond):
	}
	remove(t, hold)
	<-stopped
	if applies := e.of(t, "apply"); len(applies) != 1 || applies[0]["status"] != "succeeded" || !strings.Contains(e.lastApplied(t), `"commit": "`+commit) {
		t.Errorf("got applies %v and\n%s", applies, e.lastApplied(t))
	}
	if len(e.of(t, "plan")) != 0 {
		t.Errorf("the stopping server planned something: %v", e.of(t, "plan"))
	}
	// The next server posts the result, and does what is left.
	e.start(t)
	if check := e.check(t, commit); check.Output.Title != "Applied to 1 unit" {
		t.Errorf("got check %+v", check)
	}
	e.check(t, pr)
	if applies := e.of(t, "apply"); len(applies) != 1 {
		t.Errorf("got applies %v", applies)
	}
}

// An apply that takes too long for that is interrupted while there is still time to save its state.
func TestStoppedApplyDoesNotCount(t *testing.T) {
	e := applying(t)
	t.Setenv("GRUNTLED_SHUTDOWN_TIMEOUT", "2s")
	stop := e.started(t)
	hold := filepath.Join(e.calls, "hold-apply")
	write(t, hold, "")
	commit := e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, "started-apply")) })
	stop()
	if attempts := e.applyAttempts(t); attempts.Count != 0 || attempts.Running || attempts.Applying || attempts.GaveUp {
		t.Errorf("got attempts %+v", attempts)
	}
	if left, err := filepath.Glob(filepath.Join(os.Getenv("GRUNTLED_SCRATCH_DIR"), "*")); err != nil || len(left) != 0 {
		t.Errorf("it left %v in scratch, %v", left, err)
	}
	remove(t, hold)
	e.start(t)
	e.waitForApplied(t, commit)
	if applies := e.of(t, "apply"); len(applies) != 2 || applies[0]["status"] != "interrupted" || applies[1]["attempt"] != 1.0 {
		t.Errorf("got applies %v", applies)
	}
}

// readOnly makes a directory read-only until the test ends or writable is called.
func readOnly(t *testing.T, dir string) (writable func()) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("root can write everywhere")
	}
	set := func(mode os.FileMode) {
		if err := os.Chmod(dir, mode); err != nil {
			t.Error(err)
		}
	}
	set(0o500)
	t.Cleanup(func() { set(0o700) })
	return func() { set(0o700) }
}

// What a crash means must be reported if it can't be saved, and saved as soon as that works, without a push.
func TestCrashThatCannotBeSaved(t *testing.T) {
	e := applying(t)
	lost := e.killedWhile(t, "hold-apply", "started-apply")
	writable := readOnly(t, e.state())
	e.start(t)
	e.waitForPoll(t)
	const problem = "what was applied may be forgotten after a restart"
	if n := strings.Count(e.log.String(), problem); n != 1 || !e.applyAttempts(t).Running {
		t.Errorf("reported %d times, with attempts %+v", n, e.applyAttempts(t))
	}
	writable()
	eventually(t, "the attempts on disk", func() bool { got := e.applyAttempts(t); return got.Head == lost && got.GaveUp && !got.Running })
}

// The same goes for an apply that lost a state, here because the volume is full when it ends.
func TestLostStateThatCannotBeSaved(t *testing.T) {
	e := applying(t)
	stop := e.started(t)
	e.block(t)
	e.unblocked(t)
	broken := filepath.Join(e.calls, "broken-apply")
	write(t, broken, fmt.Sprintf("echo 'Failed to save state' >&2; touch network/apply-fails; chmod 500 %q", e.state()))
	t.Cleanup(func() { _ = os.Chmod(e.state(), 0o700) })
	lost := e.push(t, "network", create)
	e.check(t, lost)
	if err := os.Chmod(e.state(), 0o700); err != nil {
		t.Fatal(err)
	}
	remove(t, broken)
	eventually(t, "the attempts on disk", func() bool { got := e.applyAttempts(t); return got.GaveUp && !got.Running })
	e.unblocked(t)
	stop()
	e.start(t)
	e.waitForPoll(t)
	e.waitForPoll(t)
	if applies := e.of(t, "apply"); len(applies) != 1 {
		t.Errorf("got applies %v", applies)
	}
}

// The result must reach GitHub, although nothing of the run could be saved when it ended.
func TestResultThatCannotBeSaved(t *testing.T) {
	e := applying(t)
	e.started(t)
	hold := filepath.Join(e.calls, "hold-apply")
	write(t, hold, "")
	commit := e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, "started-apply")) })
	dir := filepath.Join(e.results, "runs", e.of(t, "apply")[0]["run_id"].(string))
	writable := readOnly(t, dir)
	remove(t, hold)
	eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), "the result of an apply can't be saved yet") })
	if checks := e.github.Checks(commit); len(checks) != 0 {
		t.Errorf("got checks %+v", checks)
	}
	writable()
	if check := e.check(t, commit); check.Output.Title != "Applied to 1 unit" {
		t.Errorf("got check %+v", check)
	}
	if log, err := os.ReadFile(filepath.Join(dir, "private", "log.txt")); err != nil || !strings.Contains(string(log), marker) {
		t.Errorf("the log wasn't saved: %v", err)
	}
}

// Plans, clones and their files have to make space, but not the checkout of the apply.
func TestVolumeThatAnApplyFills(t *testing.T) {
	e := applying(t)
	e.started(t)
	clone := filepath.Join(e.work, "repo.git")
	hold := filepath.Join(e.calls, "hold-apply")
	fill(t, func(string) bool { return exists(filepath.Join(e.calls, "started-apply")) && exists(clone) })
	write(t, hold, "")
	write(t, filepath.Join(e.calls, "broken-apply"), "echo '{}' >network/errored.tfstate; touch network/apply-fails")
	commit := e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, "started-apply")) })
	remove(t, hold)
	if check := e.check(t, commit); check.Output.Title != "Not every unit was applied" {
		t.Errorf("got check %+v", check)
	}
	if !exists(filepath.Join(e.work, "apply", "infrastructure", "network", "errored.tfstate")) {
		t.Error("the state is gone")
	}
}

// leave makes volumes look as if they had only so many bytes left while isLow says so.
func leave(t *testing.T, bytes uint64, isLow func() bool) {
	t.Helper()
	real := disk.Free
	disk.Free = func(dir string) (uint64, error) {
		if isLow() {
			return bytes, nil
		}
		return real(dir)
	}
	// This comes after the server has stopped.
	t.Cleanup(func() { disk.Free = real })
}

// OpenTofu gives back what it had reserved, so a volume that an apply has filled isn't full any more when it ends. But no unit
// can be applied with so little space, and that would never change by itself.
func TestApplyMakesTheSpaceItNeeds(t *testing.T) {
	e := setUp(t)
	junk, applied := filepath.Join(e.work, "repo.git", "junk"), filepath.Join(e.calls, "applied")
	leave(t, 9<<20, func() bool { return exists(junk) })
	e = applyingIn(t, e)
	e.started(t)
	write(t, junk, "")
	write(t, filepath.Join(e.calls, "broken-apply"), fmt.Sprintf("if [ -e %q ]; then touch network/apply-fails; fi", junk))
	e.waitForApplied(t, e.push(t, "network", create))
	if applies := e.of(t, "apply"); len(applies) != 1 || applies[0]["status"] != "succeeded" || !exists(applied) {
		t.Errorf("got applies %v", applies)
	}
}

// If something else takes the space, no commit is to blame.
func TestApplyWaitsForSpace(t *testing.T) {
	e := setUp(t)
	junk := filepath.Join(e.calls, "junk")
	leave(t, 9<<20, func() bool { return exists(junk) })
	e = applyingIn(t, e)
	e.started(t)
	write(t, junk, "")
	commit := e.push(t, "network", create)
	eventually(t, "a few attempts", func() bool { return strings.Count(e.log.String(), "has too little space for an apply") >= 2 })
	if attempts := e.applyAttempts(t); attempts.Count > 1 || attempts.GaveUp || len(e.of(t, "apply")) != 0 {
		t.Errorf("got attempts %+v and applies %v", attempts, e.of(t, "apply"))
	}
	remove(t, junk)
	e.waitForApplied(t, commit)
}

func TestBlockIsShownWithoutGitHub(t *testing.T) {
	e := applying(t)
	e.started(t)
	e.open(t, 1)
	status := func() *store.ServerStatus {
		status, err := store.ReadServerStatus(e.results)
		if err != nil || status == nil {
			t.Fatalf("got status %v, %v", status, err)
		}
		return status
	}
	eventually(t, "the pull request", func() bool { return len(status().PullRequests) == 1 })
	e.github.SetDown(true)
	eventually(t, "a poll", func() bool { return strings.Contains(e.log.String(), "GitHub is unavailable") })
	polled := status().PolledAt
	e.block(t)
	eventually(t, "the block", func() bool { return status().Blocked != nil })
	if got := status(); !got.PolledAt.Equal(polled) || len(got.PullRequests) != 1 {
		t.Errorf("got %+v", got)
	}
	e.unblocked(t)
	eventually(t, "the end of the block", func() bool { return status().Blocked == nil })
}

// Nothing would ever replace a check that says that applies are blocked, because this commit is never applied.
func TestPushWithoutInfrastructureDuringABlock(t *testing.T) {
	e := applying(t)
	e.started(t)
	e.block(t)
	commit := e.push(t, "", "")
	eventually(t, "the comparison", func() bool { return strings.Contains(e.log.String(), `nothing is applied" commit=`+commit) })
	e.waitForPoll(t)
	if checks := e.github.Checks(commit); len(checks) != 0 || len(e.of(t, "apply")) != 0 {
		t.Errorf("got checks %+v and applies %v", checks, e.of(t, "apply"))
	}
}

// Another attempt would only take as long again, and create again whatever this one was stopped at.
func TestApplyThatTakesTooLongIsNotRepeated(t *testing.T) {
	e := applying(t)
	stop := e.started(t)
	stop()
	t.Setenv("GRUNTLED_RUN_TIMEOUT", "3s")
	write(t, filepath.Join(e.calls, "hold-apply"), "")
	commit := e.push(t, "network", create)
	e.start(t)
	e.check(t, commit)
	e.waitForPoll(t)
	eventually(t, "the end", func() bool { return e.applyAttempts(t).GaveUp })
	if applies := e.of(t, "apply"); len(applies) != 1 || applies[0]["status"] != "failed" {
		t.Errorf("got applies %v", applies)
	}
	if !strings.Contains(e.log.String(), "it took longer than GRUNTLED_RUN_TIMEOUT. It isn't tried again until the branch changes") {
		t.Error("the log doesn't say why")
	}
}

// Nobody can tell what has changed since a commit that is gone, so everything is applied.
func TestReplacedHistoryIsApplied(t *testing.T) {
	e := applying(t)
	stop := e.started(t)
	stop()
	run := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	work := e.github.Work
	remote := run("-C", work, "remote", "get-url", "origin")
	run("-C", work, "checkout", "--quiet", "--orphan", "new")
	run("-C", work, "commit", "--quiet", "--message", "new history")
	run("-C", work, "push", "--quiet", "--force", "origin", "new:main")
	run("-C", remote, "reflog", "expire", "--expire=now", "--all")
	run("-C", remote, "gc", "--quiet", "--prune=now")
	if err := os.RemoveAll(filepath.Join(e.work, "repo.git")); err != nil {
		t.Fatal(err)
	}
	commit := run("-C", work, "rev-parse", "HEAD")
	e.start(t)
	if check := e.check(t, commit); check.Output.Title != "Applied to 1 unit" {
		t.Errorf("got check %+v", check)
	}
	e.waitForApplied(t, commit)
}

func TestReasonIfTheCloneCannotBeRead(t *testing.T) {
	e := applying(t)
	e.started(t)
	e.shim(t, "--no-optional-locks rev-parse --verify --quiet refs/heads/main", "exit 1")
	e.push(t, "network", create)
	eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), "could not apply") })
	if log := e.log.String(); !strings.Contains(log, "git can't read GRUNTLED_BRANCH in the server's clone") || strings.Contains(log, "there is a newer commit already") {
		t.Error("the log has the wrong reason")
	}
}
