package server_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/server"
	"github.com/mirceanton/gruntled/internal/store"
)

// TestServerProcess isn't a test, but a server that another test can kill.
func TestServerProcess(t *testing.T) {
	if os.Getenv("SERVER_TO_KILL") == "" {
		t.Skip("only startKillable runs this")
	}
	if os.Getenv("SERVER_CLOCK") == "fixed" {
		server.AdvanceClock(t)
	}
	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	if err := server.Run(ctx, os.Stdout); err != nil {
		t.Fatal(err)
	}
}

// startKillable starts a server in a process of its own. kill sends it SIGKILL, and leaves alone what it has started.
func (e *environment) startKillable(t *testing.T) (kill func()) {
	t.Helper()
	_, kill = e.startStoppable(t)
	return kill
}

// startStoppable is startKillable, but the server can be told to stop too.
func (e *environment) startStoppable(t *testing.T) (stop, kill func()) {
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
	return func() {
		t.Helper()
		if err := command.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}, kill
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
// and "hold-apply" once it applies. started is the file that says that it has come so far. What the server started goes on and ends.
func (e *environment) killedWhile(t *testing.T, hold, started string) (commit string) {
	t.Helper()
	commit, release := e.heldWhileKilled(t, hold, started, nil)
	// Terragrunt outlives the server, and must not write to the test's directory while that is deleted.
	t.Cleanup(func() { e.waitForTerragrunt(t) })
	release()
	return commit
}

// waitForTerragrunt waits until every Terragrunt that was started has ended.
func (e *environment) waitForTerragrunt(t *testing.T) {
	t.Helper()
	calls, err := filepath.Glob(filepath.Join(e.calls, "*-terragrunt"))
	if err != nil || len(calls) == 0 {
		t.Errorf("got calls %q, %v", calls, err)
	}
	for _, call := range calls {
		pid, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(call), "-terragrunt"))
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, "the end of Terragrunt", func() bool { return syscall.Kill(pid, 0) != nil })
	}
}

// heldWhileKilled is killedWhile, but what the server started goes on only after a call of release. before is called before the kill.
func (e *environment) heldWhileKilled(t *testing.T, hold, started string, before func()) (commit string, release func()) {
	t.Helper()
	kill := e.startKillable(t)
	e.waitForDrift(t, 1)
	remove(t, filepath.Join(e.calls, "started"))
	hold = filepath.Join(e.calls, hold)
	write(t, hold, "")
	commit = e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, started)) })
	if before != nil {
		before()
	}
	kill()
	return commit, func() { t.Helper(); remove(t, hold) }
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
	for _, when := range []string{"while the server is stopped", "while GitHub is down", "and the journal is gone too"} {
		t.Run(when, func(t *testing.T) {
			e := applying(t)
			write(t, filepath.Join(e.calls, "stand-in"), "")
			lost := e.killedWhile(t, "hold-change", "started-change")
			e.waitForSaved(t)
			// What outlived the server has saved the state after all. In a container, it would have been killed too.
			e.block(t)
			e.notSaved(t)
			switch when {
			case "while GitHub is down":
				e.github.SetDown(true)
				e.start(t)
				eventually(t, "a poll", func() bool { return strings.Contains(e.log.String(), "GitHub is unavailable") })
				e.unblocked(t)
				e.github.SetDown(false)
			case "and the journal is gone too":
				remove(t, filepath.Join(e.state(), "apply-journal"))
				fallthrough
			default:
				e.unblocked(t)
				e.start(t)
			}
			check := e.check(t, lost)
			if check.Conclusion != "failure" || check.Output.Title != "Interrupted, and a state may not be saved" {
				t.Errorf("got check %+v", check)
			}
			e.waitForPoll(t)
			e.waitForPoll(t)
			applies, attempts := e.of(t, "apply"), e.applyAttempts(t)
			if len(applies) != 1 || applies[0]["status"] != "interrupted" || applies[0]["state_unsaved"] != true || attempts.Head != lost || !attempts.GaveUp {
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

// A server that doesn't apply reads nothing about attempts, but it must not say less about the run than the journal does.
func TestKilledApplyWithoutAnotherOne(t *testing.T) {
	for _, test := range []struct{ what, want string }{{"saved", "result_lost"}, {"lost", "killed_unsafely"}} {
		t.Run(test.what, func(t *testing.T) {
			e := applying(t)
			write(t, filepath.Join(e.calls, "stand-in"), "")
			e.killedWhile(t, "hold-change", "started-change")
			e.waitForSaved(t)
			if test.what == "lost" {
				e.notSaved(t)
			}
			t.Setenv("GRUNTLED_APPLY_ON_PUSH", "false")
			e.start(t)
			eventually(t, "the end of the run", func() bool { return e.of(t, "apply")[0]["status"] == "interrupted" })
			if apply := e.of(t, "apply")[0]; apply["not_planned"] != test.want {
				t.Errorf("got %v, want %s", apply, test.want)
			}
		})
	}
}

// expectLost fails unless no schedule and no push applies this commit again before another one was applied, and drift isn't clean until then.
func (e *environment) expectLost(t *testing.T, commit string) {
	t.Helper()
	if saved := e.lastApplied(t); !strings.Contains(saved, `"lost_state": "`+commit+`"`) || !strings.Contains(saved, `"partial": true`) {
		t.Errorf("got %s", saved)
	}
}

// waitForSaved waits until what outlived the server has recorded that its state is saved.
func (e *environment) waitForSaved(t *testing.T) {
	t.Helper()
	eventually(t, "the end of what outlived the server", func() bool { return strings.Contains(e.journal(t), "\nsaved ") })
}

func (e *environment) journal(t *testing.T) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(e.state(), "apply-journal"))
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// notSaved makes the journal look as if the state of the last unit had never been saved.
func (e *environment) notSaved(t *testing.T) {
	t.Helper()
	file := filepath.Join(e.state(), "apply-journal")
	text := e.journal(t)
	before, _, found := strings.Cut(text, "saved ")
	if !found {
		t.Fatalf("got journal %q", text)
	}
	write(t, file, before)
}

// If every apply that began has saved its state, the same commit is applied again. A lock that the killed apply left doesn't stop that, but
// only if it is certain that it had that lock.
func TestKilledApplyThatLostNothingIsRepeated(t *testing.T) {
	const held = "2507a5a7-b038-38a1-d98d-451f58508d03"
	for _, known := range []bool{true, false} {
		t.Run(fmt.Sprintf("its lock is known: %t", known), func(t *testing.T) {
			e := applying(t)
			write(t, filepath.Join(e.calls, "stand-in"), "")
			lock := func() {
				write(t, filepath.Join(e.calls, "lock"), fmt.Sprintf(`
Error: Failed to unlock state: lock id "gruntled-asks" from s3 does not match existing lock
Lock Info:
  ID:        %s
  Operation: OperationTypeApply
  Who:       %s
  Created:   %s
`, held, e.of(t, "apply")[0]["lock_identity"], time.Now().UTC().Format("2006-01-02 15:04:05.999999999 -0700 MST")))
			}
			var commit, unlocked string
			if known {
				// The stand-in waits for the end of this before it answers OpenTofu.
				other, err := block.Prepare(e.state(), block.Block{RunID: "other", Unit: "network", Dir: t.TempDir()})
				if err != nil {
					t.Fatal(err)
				}
				commit, _ = e.heldWhileKilled(t, "hold-tofu", "started-tofu", func() {
					lock()
					if err := other.Start(); err != nil {
						t.Fatal(err)
					}
					remove(t, filepath.Join(e.calls, "hold-tofu"))
					eventually(t, "the lock in the journal", func() bool { return strings.Contains(e.journal(t), held+"\n") })
				})
				// In a container, this would have been killed too.
				text, err := os.ReadFile(filepath.Join(e.calls, "started-tofu"))
				if err != nil {
					t.Fatal(err)
				}
				standIn, err := strconv.Atoi(strings.TrimSpace(string(text)))
				if err != nil {
					t.Fatal(err)
				}
				if err := syscall.Kill(standIn, syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
				if err := other.Finish(true, false); err != nil {
					t.Fatal(err)
				}
				e.start(t)
				unlocked = "gruntled-asks\n" + held + "\ngruntled-asks\n"
			} else {
				var release func()
				commit, release = e.heldWhileKilled(t, "hold-tofu", "started-tofu", nil)
				// Someone else in the same container has it since, and OpenTofu was still waiting for it.
				lock()
				e.start(t)
				// The stand-in that outlived the server isn't allowed to start the change any more.
				eventually(t, "the end of the journal", func() bool { return strings.Contains(e.journal(t), "\nclosed\n") })
				release()
			}
			e.waitForApplied(t, commit)
			eventually(t, "the check of the last attempt", func() bool {
				checks := e.github.Checks(commit)
				return len(checks) == 1 && checks[0].Output.Title == "Applied to 1 unit"
			})
			applies := e.of(t, "apply")
			if len(applies) != 2 || applies[0]["status"] != "interrupted" || applies[0]["not_planned"] != "killed_safely" || applies[1]["attempt"] != 1.0 {
				t.Errorf("got applies %v", applies)
			}
			got, err := os.ReadFile(filepath.Join(e.calls, "unlocked"))
			if err != nil || known && string(got) != unlocked || !known && strings.Contains(string(got), held) {
				t.Errorf("unlocked %q, %v", got, err)
			}
			if !strings.Contains(e.log.String(), `found="every state is saved" next="it is tried again"`) {
				t.Error("the log doesn't say what the server found")
			}
			// The locks are forgotten once an apply has succeeded.
			if strings.Contains(e.lastApplied(t), "left_locks") {
				t.Errorf("got\n%s", e.lastApplied(t))
			}
		})
	}
}

// A lock must be cleared even if the server that found the crash couldn't save that, or applied nothing.
func TestLeftLockIsNotForgotten(t *testing.T) {
	e := applying(t)
	e.started(t)()
	saved := `{"schema": 1, "commit": "` + strings.Repeat("a", 40) + `", "attempts": {"head": "` + strings.Repeat("b", 40) +
		`", "count": 1, "running": true, "applying": true, "run": "gone"}}`
	write(t, filepath.Join(e.state(), "last-applied.json"), saved)
	if err := block.StartJournal(e.state(), "gone", false); err != nil {
		t.Fatal(err)
	}
	if err := block.OpenJournal(e.state(), "gone").Locked(block.Lock{Unit: "dns", ID: "2507a5a7-b038-38a1-d98d-451f58508d03"}); err != nil {
		t.Fatal(err)
	}
	e.github.SetDown(true)
	t.Setenv("GRUNTLED_APPLY_ON_PUSH", "false")
	stop := e.start(t)
	eventually(t, "a poll", func() bool { return strings.Contains(e.log.String(), "GitHub is unavailable") })
	stop()
	writable := readOnly(t, e.state())
	t.Setenv("GRUNTLED_APPLY_ON_PUSH", "true")
	stop = e.start(t)
	eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), "what was applied may be forgotten") })
	stop()
	writable()
	// There is no record of that run, so nothing but the journal knows about it.
	e.start(t)
	eventually(t, "the lock", func() bool { return strings.Contains(e.lastApplied(t), "2507a5a7-b038-38a1-d98d-451f58508d03") })
}

// Before anything is applied, a crash can't lose a state, and it doesn't count as an attempt.
func TestApplyThatIsKilledDuringItsPlanIsRepeated(t *testing.T) {
	e := applying(t)
	commit := e.killedWhile(t, "hold", "started")
	if attempts := e.applyAttempts(t); !attempts.Running || attempts.Applying {
		t.Errorf("got attempts %+v", attempts)
	}
	e.start(t)
	e.waitForApplied(t, commit)
	if applies := e.of(t, "apply"); len(applies) != 2 || applies[1]["attempt"] != 1.0 || applies[0]["not_planned"] != "killed_early" {
		t.Errorf("got applies %v", applies)
	}
}

// These are the moments between the first record of an apply and the first thing that it could change.
func TestApplyThatIsKilledBeforeItsPlan(t *testing.T) {
	for _, moment := range []string{"before the journal", "after the journal", "after its run is known", "by an older version"} {
		t.Run(moment, func(t *testing.T) {
			e := applying(t)
			e.started(t)()
			head := e.push(t, "network", create)
			killed, err := store.Start(e.results, result.KindApply, head[:7], &store.PullRequest{Head: head}, time.Now().Add(-time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			run := `, "journaled": true`
			switch moment {
			case "by an older version":
				run = ""
			case "after its run is known":
				run += `, "run": "` + killed.ID + `"`
				fallthrough
			case "after the journal":
				if err := block.StartJournal(e.state(), killed.ID, false); err != nil {
					t.Fatal(err)
				}
			}
			saved := strings.Replace(e.lastApplied(t), `"schema": 1`, `"schema": 1, "attempts": {"head": "`+head+`", "count": 1, "running": true`+run+`}`, 1)
			write(t, filepath.Join(e.state(), "last-applied.json"), saved)
			e.start(t)
			if moment == "by an older version" {
				// That one planned without saying which run it was, and a hook could have applied something.
				if check := e.check(t, head); check.Output.Title != "Interrupted, and a state may not be saved" {
					t.Errorf("got check %+v", check)
				}
				e.waitForPoll(t)
				e.expectLost(t, head)
				return
			}
			e.waitForApplied(t, head)
			if applies := e.of(t, "apply"); len(applies) != 2 || applies[0]["not_planned"] != "killed_early" || applies[1]["attempt"] != 1.0 {
				t.Errorf("got applies %v", applies)
			}
		})
	}
}

// A hook can apply something with the tofu on the PATH, or hide that. So being killed during the plan isn't always harmless.
func TestApplyThatIsKilledDuringAHook(t *testing.T) {
	for _, hook := range []string{"that is recorded", "that isn't"} {
		t.Run(hook, func(t *testing.T) {
			e := applying(t)
			hold, started := "hold", "started"
			if hook == "that is recorded" {
				write(t, filepath.Join(e.calls, "broken"), "if [ -e plan-hook ]; then tofu apply -hook; fi")
				write(t, filepath.Join(e.github.Work, "infrastructure", "plan-hook"), "")
				hold, started = "hold-hook", "started-hook"
			} else {
				write(t, filepath.Join(e.github.Work, "infrastructure", "root.hcl"), `terraform { before_hook "x" { execute = ["./apply.sh"] } }`)
			}
			lost, release := e.heldWhileKilled(t, hold, started, nil)
			e.start(t)
			if check := e.check(t, lost); check.Conclusion != "failure" || check.Output.Title != "Interrupted, and a state may not be saved" {
				t.Errorf("got check %+v", check)
			}
			release()
			e.waitForPoll(t)
			e.waitForPoll(t)
			if applies, attempts := e.of(t, "apply"), e.applyAttempts(t); len(applies) != 1 || !attempts.GaveUp {
				t.Errorf("got applies %v and attempts %+v", applies, attempts)
			}
			e.waitForApplied(t, e.push(t, "", ""))
		})
	}
}

// The same goes if the server stops in time but the hook can't end.
func TestStopDuringAHookThatApplies(t *testing.T) {
	e := applying(t)
	stop := e.started(t)
	write(t, filepath.Join(e.calls, "broken"), "if [ -e plan-hook ]; then tofu apply -hook; fi")
	write(t, filepath.Join(e.github.Work, "infrastructure", "plan-hook"), "")
	hold := filepath.Join(e.calls, "hold-hook")
	write(t, hold, "")
	t.Setenv("GRUNTLED_SHUTDOWN_TIMEOUT", "2s")
	stop()
	stop = e.start(t)
	lost := e.push(t, "network", create)
	eventually(t, "the hook", func() bool { return exists(filepath.Join(e.calls, "started-hook")) })
	stop()
	e.expectLost(t, lost)
	if blocks, err := block.List(e.state()); err != nil || len(blocks) == 0 {
		t.Errorf("got blocks %v, %v", blocks, err)
	}
	if applies := e.of(t, "apply"); len(applies) != 1 || applies[0]["state_unsaved"] != true || applies[0]["not_planned"] != "killed_unsafely" || !e.applyAttempts(t).GaveUp {
		t.Errorf("got applies %v and attempts %+v", applies, e.applyAttempts(t))
	}
	if strings.Contains(e.log.String(), "the apply was cancelled") {
		t.Error("the log says that it was only cancelled")
	}
	remove(t, hold)
}

// The hook goes on as if nothing had happened, but its OpenTofu can't have saved anything.
func TestHookWhoseOpenTofuIsKilled(t *testing.T) {
	for _, during := range []string{"broken", "broken-apply"} {
		t.Run(during, func(t *testing.T) {
			e := applying(t)
			e.started(t)
			write(t, filepath.Join(e.calls, "stand-in"), "")
			write(t, filepath.Join(e.calls, "kill-hook"), "")
			write(t, filepath.Join(e.github.Work, "infrastructure", "with-hook"), "")
			write(t, filepath.Join(e.calls, during), "if [ -e with-hook ]; then tofu apply -hook || true; fi")
			commit := e.push(t, "network", create)
			if check := e.check(t, commit); check.Conclusion != "failure" {
				t.Errorf("got check %+v", check)
			}
			if blocks, err := block.List(e.state()); err != nil || len(blocks) == 0 {
				t.Errorf("got blocks %v, %v", blocks, err)
			}
			eventually(t, "the end", func() bool { return e.applyAttempts(t).GaveUp })
			if exists(filepath.Join(e.calls, "started-change")) || exists(filepath.Join(e.calls, "started-apply")) != (during == "broken-apply") {
				t.Error("a unit was applied after that")
			}
			if applies := e.of(t, "apply"); len(applies) != 1 || applies[0]["state_unsaved"] != true {
				t.Errorf("got applies %v", applies)
			}
		})
	}
}

// Nothing tells whether such a hook was changing something when the server had to stop it.
func TestStopDuringAHookThatIsHidden(t *testing.T) {
	for _, test := range []struct{ hold, started string }{{"hold", "started"}, {"hold-apply", "started-apply"}} {
		t.Run(test.hold, func(t *testing.T) {
			e := applying(t)
			e.started(t)()
			t.Setenv("GRUNTLED_SHUTDOWN_TIMEOUT", "2s")
			stop := e.start(t)
			remove(t, filepath.Join(e.calls, "started"))
			hold := filepath.Join(e.calls, test.hold)
			write(t, hold, "")
			write(t, filepath.Join(e.github.Work, "infrastructure", "root.hcl"), `terraform { before_hook "x" { execute = ["./apply.sh"] } }`)
			lost := e.push(t, "network", create)
			eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, test.started)) })
			stop()
			remove(t, hold)
			if blocks, err := block.List(e.state()); err != nil || len(blocks) != 0 {
				t.Errorf("got blocks %v, %v", blocks, err)
			}
			e.expectLost(t, lost)
			if strings.Contains(e.log.String(), "the apply was cancelled") || !strings.Contains(e.log.String(), "It isn't applied again") {
				t.Error("the log doesn't say that it isn't applied again")
			}
			e.start(t)
			if check := e.check(t, lost); check.Conclusion != "failure" || check.Output.Title != "Interrupted, and a state may not be saved" {
				t.Errorf("got check %+v", check)
			}
			e.waitForPoll(t)
			e.waitForPoll(t)
			if applies, attempts := e.of(t, "apply"), e.applyAttempts(t); len(applies) != 1 || !attempts.GaveUp {
				t.Errorf("got applies %v and attempts %+v", applies, attempts)
			}
			e.waitForApplied(t, e.push(t, "", ""))
		})
	}
}

// The check mustn't sound as if something may have changed.
func TestStopDuringThePlanOfAnApply(t *testing.T) {
	e := applying(t)
	stop := e.started(t)
	remove(t, filepath.Join(e.calls, "started"))
	hold := filepath.Join(e.calls, "hold")
	write(t, hold, "")
	t.Setenv("GRUNTLED_SHUTDOWN_TIMEOUT", "2s")
	stop()
	stop = e.start(t)
	commit := e.push(t, "network", create)
	eventually(t, "the plan", func() bool { return exists(filepath.Join(e.calls, "started")) })
	stop()
	if applies := e.of(t, "apply"); len(applies) != 1 || applies[0]["status"] != "interrupted" || applies[0]["not_planned"] != "killed_early" {
		t.Errorf("got applies %v", applies)
	}
	remove(t, hold)
	e.start(t)
	e.waitForApplied(t, commit)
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

// An apply can still succeed after the interrupt, and then nothing was cancelled.
func TestInterruptedApplyThatSucceeds(t *testing.T) {
	e := applying(t)
	e.started(t)()
	t.Setenv("GRUNTLED_SHUTDOWN_TIMEOUT", "2s")
	interrupted := filepath.Join(e.calls, "interrupted")
	write(t, filepath.Join(e.calls, "broken-apply"), fmt.Sprintf("trap 'touch %q' INT TERM; while ! [ -e %q ]; do sleep 0.05; done", interrupted, interrupted))
	stop := e.start(t)
	commit := e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, "started-apply")) })
	stop()
	e.waitForApplied(t, commit)
	if log := e.log.String(); !strings.Contains(log, "msg=applied commit="+commit) || strings.Contains(log, "the apply was cancelled") {
		t.Errorf("got log\n%s", log)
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
	write(t, filepath.Join(e.calls, "stand-in"), "")
	lost := e.killedWhile(t, "hold-change", "started-change")
	e.waitForSaved(t)
	e.notSaved(t)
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

// The result counts although nothing of it could be saved, so pull requests are planned again at once. If the server is killed before the
// rest is saved, the next one still knows that everything was applied.
func TestAppliedAlthoughNothingCanBeSaved(t *testing.T) {
	e := applying(t)
	pr := e.open(t, 1)
	kill := e.startKillable(t)
	e.waitForDrift(t, 1)
	e.check(t, pr)
	hold := filepath.Join(e.calls, "hold-apply")
	write(t, hold, "")
	commit := e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, "started-apply")) })
	writable := readOnly(t, filepath.Join(e.results, "runs", e.of(t, "apply")[0]["run_id"].(string)))
	remove(t, hold)
	e.waitForApplied(t, commit)
	eventually(t, "a new plan", func() bool { return len(e.github.Checks(pr)) == 2 })
	kill()
	writable()
	e.start(t)
	if check := e.check(t, commit); check.Conclusion != "success" || check.Output.Title != "Applied to every unit" {
		t.Errorf("got check %+v", check)
	}
	e.waitForPoll(t)
	if applies := e.of(t, "apply"); len(applies) != 1 || applies[0]["not_planned"] != "killed_late" {
		t.Errorf("got applies %v", applies)
	}
}

// For a while, GitHub can answer with a commit from before the last push. That must not make the server forget what it knows about the
// newest one.
func TestOutdatedAnswerAboutTheBranch(t *testing.T) {
	e := applying(t)
	t.Setenv("GRUNTLED_RETRY_MAX_ATTEMPTS", "1")
	e.started(t)
	older := e.push(t, "", "")
	eventually(t, "the comparison", func() bool { return strings.Contains(e.log.String(), `nothing is applied" commit=`+older) })
	write(t, filepath.Join(e.github.Work, "infrastructure", "network", "apply-fails"), "")
	failing := e.github.Push(t)
	eventually(t, "the end", func() bool { return e.applyAttempts(t).GaveUp })
	e.github.AnswerBranch(older)
	e.waitForHead(t, older)
	e.waitForPoll(t)
	if attempts := e.applyAttempts(t); !attempts.GaveUp {
		t.Errorf("got attempts %+v", attempts)
	}
	e.github.AnswerBranch("")
	e.waitForPoll(t)
	// A push that goes back to it counts as a new one, once the one in between was seen. By then, any other attempt would be in the log.
	between := e.push(t, "", "")
	e.check(t, between)
	if attempts := strings.Count(e.log.String(), "msg=applying commit="+failing); attempts != 1 {
		t.Errorf("the commit that the server gave up was applied %d times", attempts)
	}
	e.github.Reset(t, failing)
	eventually(t, "another apply of the same commit", func() bool { return len(e.of(t, "apply")) == 3 })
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

// If something else takes the space, no commit is to blame. A unit needs 16 MiB after 9 MiB were reserved for it.
func TestApplyWaitsForSpace(t *testing.T) {
	e := setUp(t)
	junk := filepath.Join(e.calls, "junk")
	leave(t, 24<<20, func() bool { return exists(junk) })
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

// The same goes if the space is gone when the plan before the apply is done.
func TestSpaceThatIsGoneAfterThePlan(t *testing.T) {
	e := setUp(t)
	junk, hold, started := filepath.Join(e.calls, "junk"), filepath.Join(e.calls, "hold"), filepath.Join(e.calls, "started")
	leave(t, 24<<20, func() bool { return exists(junk) })
	e = applyingIn(t, e)
	e.started(t)
	remove(t, started)
	write(t, hold, "")
	commit := e.push(t, "network", create)
	eventually(t, "the plan", func() bool { return exists(started) })
	write(t, junk, "")
	remove(t, hold)
	eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), "there is too little space for an apply") })
	e.waitForPoll(t)
	if attempts := e.applyAttempts(t); attempts.Count > 1 || attempts.GaveUp || len(e.of(t, "apply")) != 0 || len(e.github.Checks(commit)) != 0 {
		t.Errorf("got attempts %+v, applies %v and checks %v", attempts, e.of(t, "apply"), e.github.Checks(commit))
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
	eventually(t, "the reason in the log", func() bool {
		return strings.Contains(e.log.String(), "it took longer than GRUNTLED_RUN_TIMEOUT. It isn't tried again until the branch changes")
	})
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

// The stand-in refuses a unit if the space goes while others are applied. The commit isn't to blame then either.
func TestUnitThatIsRefusedForSpace(t *testing.T) {
	e := applying(t)
	t.Setenv("GRUNTLED_RETRY_MAX_ATTEMPTS", "1")
	e.started(t)
	refuse := filepath.Join(e.calls, "broken-apply")
	write(t, refuse, `mkdir -p "$plans/network"
printf 'problem: gruntled refused to apply this, because there is too little space to keep a state that can'"'"'t be saved' >"$plans/network/tfplan.tfplan.apply"
touch network/apply-fails`)
	commit := e.push(t, "network", create)
	eventually(t, "the problem", func() bool { return strings.Contains(e.log.String(), "there was too little space to apply every unit") })
	remove(t, refuse)
	e.waitForApplied(t, commit)
	if applies := e.of(t, "apply"); applies[len(applies)-1]["attempt"] != 1.0 {
		t.Errorf("got applies %v", applies)
	}
}

// windsDown makes every apply go on after it was told to stop, until release is called. Then no unit is applied.
func (e *environment) windsDown(t *testing.T) (told func() bool, release func()) {
	t.Helper()
	interrupted, end := filepath.Join(e.calls, "interrupted"), filepath.Join(e.calls, "end")
	write(t, filepath.Join(e.calls, "broken-apply"),
		fmt.Sprintf("trap 'touch %q' INT TERM; while ! [ -e %q ]; do sleep 0.05; done; touch network/apply-fails", interrupted, end))
	release = func() { t.Helper(); write(t, end, "") }
	// Otherwise the server would wait for it after a failure too.
	t.Cleanup(release)
	return func() bool { return exists(interrupted) }, release
}

// Once an apply has reached the time limit, it isn't repeated, whatever happens while it ends.
func TestTimeLimitBeforeAStop(t *testing.T) {
	for _, hook := range []bool{false, true} {
		for _, then := range []string{"it ends", "the server has to interrupt it", "the server is killed"} {
			t.Run(fmt.Sprintf("%s, with a hook: %t", then, hook), func(t *testing.T) {
				e := applying(t)
				e.started(t)()
				t.Setenv("GRUNTLED_RUN_TIMEOUT", "3s")
				t.Setenv("GRUNTLED_SHUTDOWN_TIMEOUT", "2s")
				told, release := e.windsDown(t)
				start := e.start
				if then == "the server is killed" {
					start = e.startKillable
				}
				stop := start(t)
				if hook {
					write(t, filepath.Join(e.github.Work, "infrastructure", "root.hcl"), `terraform { before_hook "x" { execute = ["./apply.sh"] } }`)
				}
				commit := e.push(t, "network", create)
				eventually(t, "the time limit", told)
				switch then {
				case "it ends":
					release()
					eventually(t, "the end", func() bool { return !e.applyAttempts(t).Running })
					stop()
				case "the server has to interrupt it":
					ended := make(chan struct{})
					go func() { stop(); close(ended) }()
					eventually(t, "the interrupt", func() bool { return strings.Contains(e.log.String(), "is almost over") })
					release()
					<-ended
				case "the server is killed":
					eventually(t, "the time limit on disk", func() bool { return strings.Contains(e.lastApplied(t), `"too_long": true`) })
					stop()
					release()
					e.waitForTerragrunt(t)
				}
				remove(t, filepath.Join(e.calls, "broken-apply"))
				if then != "the server is killed" {
					if attempts := e.applyAttempts(t); !attempts.GaveUp || attempts.Count != 1 {
						t.Errorf("got attempts %+v", attempts)
					}
					if strings.Contains(e.log.String(), "the apply was cancelled") || !strings.Contains(e.log.String(), "it took longer than GRUNTLED_RUN_TIMEOUT") {
						t.Error("the log doesn't say that it took too long")
					}
					if applies := e.of(t, "apply"); applies[0]["status"] != "failed" || (applies[0]["state_unsaved"] == true) != hook {
						t.Errorf("got applies %v", applies)
					}
				}
				e.start(t)
				e.check(t, commit)
				const unsafe = "Interrupted, and a state may not be saved"
				eventually(t, "the check", func() bool {
					check := e.github.Checks(commit)[0]
					return check.Conclusion == "failure" && (check.Output.Title == unsafe) == hook
				})
				e.waitForPoll(t)
				e.waitForPoll(t)
				if applies, attempts := e.of(t, "apply"), e.applyAttempts(t); len(applies) != 1 || !attempts.GaveUp {
					t.Errorf("got applies %v and attempts %+v", applies, attempts)
				}
				if !hook {
					if saved := e.lastApplied(t); !strings.Contains(saved, `"gave_up_for": "time_limit"`) || strings.Contains(saved, "lost_state") {
						t.Errorf("got %s", saved)
					}
					e.waitForApplied(t, e.push(t, "", ""))
					return
				}
				// Not even a push of the same commit applies it again.
				e.expectLost(t, commit)
				e.push(t, "", "")
				eventually(t, "the next commit", func() bool { return len(e.of(t, "apply")) == 2 && !e.applyAttempts(t).Running })
			})
		}
	}
}

// Then a push back to the commit applies nothing, unlike after a time limit without a hook.
func TestPushBackAfterTimeLimitWithAHook(t *testing.T) {
	e := applying(t)
	e.started(t)()
	t.Setenv("GRUNTLED_RUN_TIMEOUT", "3s")
	e.start(t)
	write(t, filepath.Join(e.github.Work, "infrastructure", "root.hcl"), `terraform { before_hook "x" { execute = ["./apply.sh"] } }`)
	hold := filepath.Join(e.calls, "hold")
	write(t, hold, "")
	lost := e.push(t, "network", create)
	eventually(t, "the end of the attempt", func() bool { return e.applyAttempts(t).GaveUp })
	next := e.push(t, "other", create)
	eventually(t, "the end of the next attempt", func() bool { got := e.applyAttempts(t); return got.Head == next && got.GaveUp })
	remove(t, hold)
	e.force(t, lost)
	e.waitForHead(t, lost)
	e.waitForPoll(t)
	e.waitForPoll(t)
	if applies := e.of(t, "apply"); len(applies) != 2 {
		t.Errorf("got applies %v", applies)
	}
	e.waitForApplied(t, e.push(t, "", ""))
}

// The journal can prove that every state is saved, and something else can still say the opposite. Once that is gone, the commit must not be
// applied again either.
func TestCrashWithAnyRiskIsNotRepeated(t *testing.T) {
	for name, add := range map[string]func(t *testing.T, e *environment) (gone func()){
		"a block": func(t *testing.T, e *environment) func() {
			e.block(t)
			return func() { e.unblocked(t) }
		},
		"something that is still applying": func(t *testing.T, e *environment) func() {
			other, err := block.Prepare(e.state(), block.Block{RunID: "other", Unit: "other", Dir: t.TempDir()})
			if err == nil {
				err = other.Start()
			}
			if err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := other.Finish(true, false); err != nil {
					t.Fatal(err)
				}
			}
		},
		"an unsaved state": func(t *testing.T, e *environment) func() {
			file := filepath.Join(e.work, "apply", "infrastructure", "network", "errored.tfstate")
			write(t, file, "{}")
			return func() { remove(t, file) }
		},
		"a directory that can't be searched": func(t *testing.T, e *environment) func() {
			if os.Getuid() == 0 {
				t.Skip("root can read everything")
			}
			dir := filepath.Join(e.work, "apply", "secret")
			if err := os.Mkdir(dir, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			return func() { _ = os.Chmod(dir, 0o700) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := applying(t)
			write(t, filepath.Join(e.calls, "stand-in"), "")
			commit := e.killedWhile(t, "hold-change", "started-change")
			e.waitForSaved(t)
			gone := add(t, e)
			e.start(t)
			if check := e.check(t, commit); check.Output.Title != "Interrupted, and a state may not be saved" {
				t.Errorf("got check %+v", check)
			}
			gone()
			e.waitForPoll(t)
			e.waitForPoll(t)
			if applies, attempts := e.of(t, "apply"), e.applyAttempts(t); len(applies) != 1 || !attempts.GaveUp {
				t.Errorf("got applies %v and attempts %+v", applies, attempts)
			}
			e.expectLost(t, commit)
		})
	}
}

// No poll tries that again once the server stops.
func TestTimeLimitThatCannotBeSavedAtFirst(t *testing.T) {
	e := applying(t)
	e.started(t)()
	t.Setenv("GRUNTLED_RUN_TIMEOUT", "5s")
	told, release := e.windsDown(t)
	stop, kill := e.startStoppable(t)
	commit := e.push(t, "network", create)
	eventually(t, "the apply", func() bool { return exists(filepath.Join(e.calls, "started-apply")) })
	writable := readOnly(t, e.state())
	eventually(t, "the time limit", told)
	stop()
	eventually(t, "the stop", func() bool { return strings.Contains(e.log.String(), "the server finishes the apply that is running") })
	// A poll that was running ends too.
	time.Sleep(500 * time.Millisecond)
	if saved := e.lastApplied(t); strings.Contains(saved, `"too_long": true`) {
		t.Fatalf("it was saved too early: %s", saved)
	}
	writable()
	eventually(t, "the time limit on disk", func() bool { return strings.Contains(e.lastApplied(t), `"too_long": true`) })
	kill()
	release()
	e.waitForTerragrunt(t)
	remove(t, filepath.Join(e.calls, "broken-apply"))
	e.start(t)
	e.check(t, commit)
	e.waitForPoll(t)
	e.waitForPoll(t)
	if applies, attempts := e.of(t, "apply"), e.applyAttempts(t); len(applies) != 1 || !attempts.GaveUp {
		t.Errorf("got applies %v and attempts %+v", applies, attempts)
	}
}
