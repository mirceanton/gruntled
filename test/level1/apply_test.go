//go:build level1

package level1

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

// apply runs gruntled apply without a terminal, and checks its exit code and what every such run must do.
func apply(t *testing.T, project string, wantExit int, env ...string) *planRun {
	t.Helper()
	run := newRun(t, "apply", project)
	run.cmd.Env = append(run.cmd.Env, env...)
	if exit := run.run(t); exit != wantExit {
		t.Errorf("exit code %d, want %d\n%s", exit, wantExit, &run.stderr)
	}
	run.checkApplied(t, wantExit == 0)
	return run
}

// checkApplied checks what an apply leaves behind. Unless everything was applied, the downloads can hold unsaved state.
func (r *planRun) checkApplied(t *testing.T, complete bool) {
	t.Helper()
	r.checkNothingPrivate(t)
	if left, err := os.ReadDir(r.scratch); err != nil || len(left) > 0 {
		t.Errorf("scratch files were not deleted: %v %v", left, err)
	}
	if got := r.downloads(t); (len(got) == 0) != complete {
		t.Errorf("new downloads %v are left after an apply that is complete: %t", got, complete)
	}
	if complete {
		r.checkSaved(t, "apply", "complete", "succeeded")
	}
}

// downloads returns the directories with downloaded sources that this run left behind.
func (r *planRun) downloads(t *testing.T) []string {
	t.Helper()
	return slices.DeleteFunc(listDownloads(t, r.cmd.Dir), func(dir string) bool { return slices.Contains(r.oldDownloads, dir) })
}

func listDownloads(t *testing.T, project string) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(project, "infrastructure/.terragrunt-cache/gruntled-*"))
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

// checkOutput compares everything that was printed.
func (r *planRun) checkOutput(t *testing.T, want string) {
	t.Helper()
	if got := r.stdout.String(); got != strings.TrimPrefix(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func (r *planRun) checkError(t *testing.T, unit, want string) {
	t.Helper()
	if got := r.read(t, "private/errors/"+unit+".txt"); !strings.Contains(got, want) {
		t.Errorf("the error text of %s doesn't contain %q:\n%s", unit, want, got)
	}
}

// appendTo adds text to a unit's terragrunt.hcl.
func appendTo(t *testing.T, project, unit, text string) {
	t.Helper()
	file := filepath.Join(project, "infrastructure", unit, "terragrunt.hcl")
	old, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, append(old, "\n"+text+"\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitForFile(t *testing.T, file string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(file); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s didn't appear", file)
		}
	}
}

// dns can't be planned before app/web is applied, and database is planned with mock values. Neither may matter.
func TestFirstApply(t *testing.T) {
	t.Parallel()
	project := newProject(t)
	run := apply(t, project, 0)
	run.checkOutput(t, `
                     PLANNED
UNIT        STATUS   CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api     applied  1       0       0        0        0       0       0     1       yes
app/web     applied  1       0       0        0        0       0       0     1       yes
database    applied  2       0       0        0        0       0       0     1       yes
dns         applied  -       -       -        -        -       -       -     -       yes
network     applied  2       0       0        0        0       0       0     2       no
secrets     applied  2       0       0        0        0       0       0     2       no
standalone  applied  0       0       0        0        0       0       0     1       no

Risk: high
`)
	if got := run.stderr.String(); got != "" {
		t.Errorf("unexpected error output:\n%s", got)
	}
	run.checkError(t, "dns", "Error from the plan before the apply:")
	if got := run.read(t, "private/plans/database.txt"); !strings.Contains(got, "mock-network") {
		t.Errorf("database wasn't planned with a mock value, so this test proves nothing:\n%s", got)
	}
	for _, unit := range []string{"app/api", "app/web", "database", "dns"} {
		if state := pullState(t, project, unit); strings.Contains(state, "mock-") {
			t.Errorf("a mock value was applied to %s:\n%s", unit, state)
		}
	}

	var summary struct {
		Units []map[string]any
	}
	if err := json.Unmarshal([]byte(run.read(t, "summary.json")), &summary); err != nil {
		t.Fatal(err)
	}
	for _, unit := range summary.Units {
		if _, found := unit["counts"]; found {
			t.Errorf("the counts of an apply aren't labelled as planned: %v", unit)
		}
		if _, found := unit["planned_counts"]; found == (unit["name"] == "dns") {
			t.Errorf("got planned counts: %t for %v", found, unit)
		}
	}
	var record struct {
		LockIdentity string `json:"lock_identity"`
	}
	if err := json.Unmarshal([]byte(run.read(t, "run.json")), &record); err != nil {
		t.Fatal(err)
	}
	if host, _ := os.Hostname(); record.LockIdentity != "root@"+host {
		t.Errorf("got lock identity %q", record.LockIdentity)
	}

	plan, exit := runCommand(t, "drift", project)
	if exit != 0 {
		t.Errorf("not everything was applied:\n%s", &plan.stdout)
	}
}

// pullState returns a unit's state.
func pullState(t *testing.T, project, unit string) string {
	t.Helper()
	pull := exec.Command("terragrunt", "state", "pull")
	pull.Dir = filepath.Join(project, "infrastructure", unit)
	state, err := pull.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(state)
}

func TestApplyThatFailsPartway(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "apply-failure", project)
	run := apply(t, project, 1)
	run.checkOutput(t, `
                     PLANNED
UNIT        STATUS   CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api     blocked  0       0       0        0        0       0       0     0       yes
app/web     blocked  0       0       0        0        0       0       0     0       yes
database    failed   2       0       0        0        0       0       0     0       no
dns         blocked  0       0       0        0        0       0       0     0       yes
network     applied  0       0       0        0        0       0       0     0       no
secrets     applied  0       0       0        0        0       0       0     0       no
standalone  applied  0       0       0        0        0       0       0     0       no

Risk: high
`)
	run.checkSaved(t, "apply", "incomplete", "failed")
	run.checkError(t, "database", "This resource fails to apply on purpose.")
	if state := pullState(t, project, "database"); !strings.Contains(state, "before_failure") {
		t.Errorf("the finished resource isn't in the state:\n%s", state)
	}

	// Once the cause is gone, another apply completes the rest.
	edit(t, filepath.Join(project, "infrastructure/database/main.tf"), "on purpose.' && exit 1", "'")
	apply(t, project, 0)
	if plan, exit := runCommand(t, "drift", project); exit != 0 {
		t.Errorf("not everything was applied:\n%s", &plan.stdout)
	}
}

// Whatever Terragrunt's exit code and the plan say, a unit without a clear success in the apply's report isn't applied.
func TestApplyReportDecides(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, commands string
		want           map[string]string
	}{
		{"exit code 1 after a success", `exit_code=1`, nil},
		{"changed report", `
			edited=$(jq '[.[] | if .Name == "network" then .Result = "failed"
				elif .Name == "secrets" then .Result = "early exit"
				elif .Name == "dns" then .Result = "new" else . end | select(.Name != "standalone")]' "$report")
			echo "$edited" >"$report"; exit_code=0`,
			map[string]string{"network": "failed", "secrets": "blocked", "dns": "unknown", "standalone": "unknown", "database": "applied"}},
		{"no report", `rm "$report"`, map[string]string{"network": "unknown", "standalone": "unknown"}},
		{"report cut short", `truncate -s 100 "$report"`, map[string]string{"network": "unknown", "standalone": "unknown"}},
		{"nothing known about OpenTofu", `rm "$(dirname "$report")"/applies/dns/*.apply`,
			map[string]string{"dns": "unknown", "network": "applied"}},
		// This is what is left if the scratch directory was full.
		{"empty record", `: >"$(echo "$(dirname "$report")"/applies/dns/*.apply)"`,
			map[string]string{"dns": "unknown", "network": "applied"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			wantExit := 0
			if test.want != nil {
				wantExit = 1
			}
			run := apply(t, appliedProject(t), wantExit, append(tamper(t, ""), "TAMPER_APPLY="+test.commands)...)
			run.checkStatuses(t, test.want)
			if test.want != nil {
				run.checkSaved(t, "apply", "incomplete", "failed")
			}
		})
	}
}

// Units can come and go between the plan and the apply. standalone was planned and is gone. The other one is new.
func TestUnitsThatChangeBeforeTheApply(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	run := apply(t, project, 1, replaceCommand(t, "terragrunt", `echo "$*" | grep -q -- "--non-interactive.*-- apply"`, "mv standalone new"))
	run.checkStatuses(t, map[string]string{"standalone": "unknown  0", "new": "applied  -", "network": "applied"})
	run.checkError(t, "standalone", "This unit was in the plan")
	run.checkSaved(t, "apply", "incomplete", "failed")
}

// In all of these, Terragrunt or OpenTofu would say that everything went well.
func TestApplyThatIsNotFull(t *testing.T) {
	t.Parallel()
	extraArguments := func(attributes string) string {
		return "terraform {\n  extra_arguments \"test\" {\n    commands = [\"apply\"]\n    " + attributes + "\n  }\n}"
	}
	project := driftedProject(t)
	appendTo(t, project, "dns", extraArguments(`arguments = ["-target=terraform_data.nothing"]`))
	appendTo(t, project, "standalone", extraArguments(`env_vars = { TF_CLI_ARGS_apply = "-destroy" }`))
	appendTo(t, project, "app/api", `exclude {
  if      = true
  no_run  = true
  actions = ["apply"]
}`)
	appendTo(t, project, "app/web", `errors {
  ignore "everything" {
    ignorable_errors = [".*"]
  }
}`)
	edit(t, filepath.Join(project, "infrastructure/app/web/terragrunt.hcl"), "terraform {", strings.TrimSuffix(extraArguments(`arguments = ["-lock=false"]`), "}"))
	appendTo(t, project, "network", extraArguments(`arguments = ["-parallelism=3"]`))
	before := pullState(t, project, "dns")
	run := apply(t, project, 1)
	run.checkStatuses(t, map[string]string{
		"dns": "failed", "standalone": "failed", "app/api": "unknown", "app/web": "unknown", "network": "applied", "secrets": "applied",
	})
	run.checkError(t, "dns", "-target")
	run.checkError(t, "standalone", "-destroy=true")
	run.checkError(t, "app/web", "another apply could run at the same time, because of the argument -lock=false")
	run.checkSaved(t, "apply", "incomplete", "failed")
	if after := pullState(t, project, "dns"); after != before {
		t.Errorf("the refused apply changed the state:\n%s", after)
	}
}

// None of these variables may make the apply use saved plans or mocks, or skip a unit or the order.
func TestApplyIgnoresSettings(t *testing.T) {
	t.Parallel()
	plans := t.TempDir()
	project := driftedProject(t)
	shell(t, filepath.Join(project, "infrastructure"), `terragrunt run --all --out-dir "$PLANS" -- plan -target=terraform_data.nothing`, "PLANS="+plans)
	run := apply(t, project, 0, "TG_OUT_DIR="+plans, "TG_FILTER=!./dns", "TG_QUEUE_EXCLUDE_DIR=dns", "TG_NO_DEPENDENCY_OUTPUTS=true",
		"TG_QUEUE_IGNORE_ERRORS=true", "TG_QUEUE_IGNORE_DAG_ORDER=true", "TG_SOURCE_UPDATE=true", "TF_CLI_ARGS_plan=-parallelism=3")
	run.checkStatuses(t, map[string]string{"dns": "applied", "database": "applied"})
	if plan, exit := runCommand(t, "drift", project); exit != 0 {
		t.Errorf("not everything was applied:\n%s", &plan.stdout)
	}
}

// Its state would be deleted with the downloads, so the next apply would create everything again.
func TestApplyWithoutBackend(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	infrastructure := filepath.Join(project, "infrastructure")
	shell(t, infrastructure, `
		mkdir none relative
		echo >none/terragrunt.hcl
		echo 'resource "terraform_data" "a" {}' >none/main.tf
		cp none/* relative
		printf 'terraform {\n  backend "local" {\n    path = "a.tfstate"\n  }\n}\n' >>relative/main.tf`)
	run := apply(t, project, 1)
	run.checkStatuses(t, map[string]string{"none": "failed", "relative": "failed", "network": "applied"})
	run.checkError(t, "none", "configure a backend")
	run.checkError(t, "relative", "configure a backend")
}

// Terragrunt retries an apply if its configuration says so. That must not hide state that couldn't be saved.
func TestNoRetryAfterUnsavedState(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	appendTo(t, project, "standalone", `errors {
  retry "everything" {
    retryable_errors   = [".*"]
    max_attempts       = 2
    sleep_interval_sec = 1
  }
}`)
	run := apply(t, project, 1, replaceCommand(t, "tofu", `[ "$1" = apply ] && [ ! -e errored.tfstate ] && grep -q hello main.tf`,
		"echo unsaved >errored.tfstate; echo state not saved; exit 1"))
	run.checkStatuses(t, map[string]string{"standalone": "failed", "network": "applied"})
	kept, err := exec.Command("find", append(run.downloads(t), "-name", "errored.tfstate")...).Output()
	if err != nil || len(kept) == 0 {
		t.Errorf("the unsaved state is gone: %v", err)
	}
}

// The apply phase starts when database is being applied, and only then can state be lost.
func startSlowApply(t *testing.T, project string) *planRun {
	t.Helper()
	run := newRun(t, "apply", project)
	if err := run.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.cmd.Process.Signal(syscall.SIGTERM); _ = run.cmd.Wait() })
	waitForFile(t, filepath.Join(project, "infrastructure/database/slow-started"))
	return run
}

// waitForApplied waits until gruntled knows that a unit was applied.
func (r *planRun) waitForApplied(t *testing.T, unit string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(20 * time.Millisecond) {
		files, _ := filepath.Glob(filepath.Join(r.scratch, "*/apply/applies", unit, "*.apply"))
		if len(files) == 1 {
			if text, err := os.ReadFile(files[0]); err == nil && string(text) == "ok" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s wasn't applied", unit)
		}
	}
}

// interruptApply sends a signal several times, like an impatient user, and waits for the end.
func (r *planRun) interruptApply(t *testing.T, signal syscall.Signal) time.Duration {
	t.Helper()
	start := time.Now()
	for range 3 {
		if err := r.cmd.Process.Signal(signal); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	_ = r.cmd.Wait()
	if exit := r.cmd.ProcessState.ExitCode(); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	r.checkApplied(t, false)
	r.checkSaved(t, "apply", "incomplete", "interrupted")
	if got := r.stderr.String(); !strings.Contains(got, "gruntled: stopping. ") || !strings.HasSuffix(got, "gruntled: interrupted\n") {
		t.Errorf("printed %q", got)
	}
	return time.Since(start)
}

func TestInterruptedApply(t *testing.T) {
	t.Parallel()
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(signal.String(), func(t *testing.T) {
			t.Parallel()
			project := appliedProject(t)
			applyScenario(t, "slow-apply", project)
			run := startSlowApply(t, project)
			// It doesn't wait for any of these, but they must be done before the interrupt.
			for _, unit := range []string{"network", "secrets", "standalone"} {
				run.waitForApplied(t, unit)
			}
			run.interruptApply(t, signal)
			run.checkStatuses(t, map[string]string{
				"network": "applied", "secrets": "applied", "standalone": "applied",
				"database": "failed", "app/api": "blocked", "app/web": "blocked", "dns": "blocked",
			})
			if log := run.read(t, "private/log.txt"); strings.Contains(log, "Two interrupts received") {
				t.Errorf("OpenTofu was interrupted twice:\n%s", log)
			}
			// The resource was created, but its provisioner didn't finish, and the state must say so.
			var state struct {
				Resources []struct {
					Name      string
					Instances []struct{ Status string }
				}
			}
			if err := json.Unmarshal([]byte(pullState(t, project, "database")), &state); err != nil {
				t.Fatal(err)
			}
			saved := false
			for _, resource := range state.Resources {
				saved = saved || resource.Name == "slow" && resource.Instances[0].Status == "tainted"
			}
			if !saved {
				t.Errorf("the state wasn't saved: %+v", state)
			}
			// This also shows that the lock was released.
			edit(t, filepath.Join(project, "infrastructure/database/main.tf"), "sleep 60", "true")
			apply(t, project, 0)
		})
	}
}

// The server's cleanup can't see that the CLI is running an apply on the same results directory.
func TestRunningApplyIsNotCleanedUp(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "slow-apply", project)
	run := startSlowApply(t, project)
	dir := run.dir(t)

	const day = 24 * time.Hour
	later := 100 * day
	history := store.NewHistory(run.results, func() (time.Time, time.Duration) { return time.Now().Add(later), later })
	clean := func() int {
		t.Helper()
		deleted, _, _ := history.Prune(t.Context(), store.Retention{Applies: 90 * day, Others: day}, store.OpenPullRequests{})
		return deleted
	}
	// It is newer, so it is the last one that isn't finished.
	killed, err := store.Start(run.results, result.KindApply, "", nil, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if deleted := clean(); deleted > 0 {
			t.Errorf("%d applies were deleted", deleted)
		}
		later += day
	}
	if err := killed.Discard(); err != nil {
		t.Fatal(err)
	}
	run.interruptApply(t, syscall.SIGINT)
	run.checkSaved(t, "apply", "incomplete", "interrupted")

	newer, err := store.Start(run.results, result.KindApply, "", nil, time.Now().Add(time.Minute))
	if err == nil {
		err = newer.Finish(store.Interrupted, time.Now().Add(2*time.Minute))
	}
	if err != nil {
		t.Fatal(err)
	}
	history, later = store.NewHistory(run.results, func() (time.Time, time.Duration) { return time.Now().Add(later), later }), 89*day
	if deleted := clean(); deleted > 0 {
		t.Error("the apply was deleted too early")
	}
	later = 91 * day
	deleted := clean()
	if _, err := os.Stat(dir); deleted != 1 || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%d applies were deleted, want the old one", deleted)
	}
}

// Terragrunt kills OpenTofu 30 seconds after an interrupt, which could lose state.
func TestInterruptedApplyMayTakeLong(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	file := filepath.Join(project, "saved")
	run := newRun(t, "apply", project)
	run.cmd.Env = append(run.cmd.Env, replaceCommand(t, "tofu", `[ "$1" = apply ] && grep -q random_id main.tf`,
		`trap 'echo x >>`+file+`.interrupts; sleep 35; echo saving; touch `+file+`; exit 1' INT TERM; touch `+file+`.started; while :; do sleep 0.1; done`))
	if err := run.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, file+".started")
	took := run.interruptApply(t, syscall.SIGTERM)
	if _, err := os.Stat(file); err != nil {
		t.Errorf("OpenTofu had no time to save its state, only %v", took)
	}
	if got, err := os.ReadFile(file + ".interrupts"); err != nil || string(got) != "x\n" {
		t.Errorf("OpenTofu got interrupts %q", got)
	}
	run.checkStatuses(t, map[string]string{"database": "failed", "dns": "blocked"})
}

// The plan comes first, and nothing has changed as long as it runs.
func TestApplyInterruptedWhilePlanning(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "slow-apply", project)
	started := filepath.Join(project, "planning")
	run := newRun(t, "apply", project)
	run.cmd.Env = append(run.cmd.Env, replaceCommand(t, "tofu", `[ "$1" = plan ]`, "touch "+started+"; exec sleep 60"))
	if err := run.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, started)
	if err := run.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	_ = run.cmd.Wait()
	if exit := run.cmd.ProcessState.ExitCode(); exit != 1 || run.status(t) != "interrupted" {
		t.Errorf("exit code %d and status %q", exit, run.status(t))
	}
	run.checkScratch(t)
	if got := run.stderr.String(); strings.Contains(got, "state must be saved") {
		t.Errorf("there was no state to save, but it printed %q", got)
	}
	if got := run.files(t); !slices.Equal(got, []string{"private/log.txt", "run.json"}) {
		t.Errorf("got files %q", got)
	}
}

func TestLockedApply(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "slow-apply", project)
	// The second one runs in another copy with the same state.
	other := newProject(t)
	for _, file := range []string{"backend.hcl", "root.hcl"} {
		data, err := os.ReadFile(filepath.Join(project, file))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ReplaceAll(string(data), "${get_parent_terragrunt_dir()}/.state", project+"/.state")
		if err := os.WriteFile(filepath.Join(other, file), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := startSlowApply(t, project)

	waited := filepath.Join(t.TempDir(), "waited")
	// Waiting for five minutes would take too long here.
	second := apply(t, other, 1, replaceCommand(t, "tofu", `[ "$1" = apply ]`, `
		for argument; do
			shift
			if [ "$argument" = -lock-timeout=5m ]; then argument=-lock-timeout=1s; touch `+waited+`; fi
			set -- "$@" "$argument"
		done`))
	second.checkStatuses(t, map[string]string{
		"network": "applied", "secrets": "applied", "standalone": "applied", "database": "failed", "app/api": "blocked", "dns": "blocked",
	})
	if _, err := os.Stat(waited); err != nil {
		t.Error("the apply doesn't wait for the lock")
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	second.checkError(t, "database", "The state is locked by root@"+host+", so this unit wasn't applied.")
	id := filepath.Base(second.dir(t))
	if got, want := second.stderr.String(), "gruntled: the state of some units is locked, the private errors of run "+id+" say by whom\n"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
	for _, public := range []string{second.stdout.String(), second.stderr.String(), second.read(t, "summary.json")} {
		if strings.Contains(public, host) {
			t.Errorf("the lock's holder was published:\n%s", public)
		}
	}
	first.interruptApply(t, syscall.SIGINT)
}

// On a terminal the private details are printed too, and a unit's error says who holds the lock.
func TestApplyOnTerminal(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "apply-failure", project)
	run := newRun(t, "apply", project)
	read := redirect(t, &run.cmd.Stdout, &run.stdout, "terminal")
	if exit := run.run(t); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	read()
	for _, want := range []string{`=== database: plan ===`, `=== database: error ===`, `This resource fails to apply on purpose\.`, `(?m)^database +failed +2 `} {
		if !regexp.MustCompile(want).MatchString(run.stdout.String()) {
			t.Errorf("%s is missing from:\n%s", want, &run.stdout)
		}
	}
}

// addUnits creates units from their terragrunt.hcl, which gets the include of the root, and their main.tf.
func addUnits(t *testing.T, project string, units map[string][2]string) {
	t.Helper()
	for name, files := range units {
		dir := filepath.Join(project, "infrastructure", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		config := "include \"root\" {\n  path = find_in_parent_folders(\"root.hcl\")\n}\n" + files[0]
		for file, text := range map[string]string{"terragrunt.hcl": config, "main.tf": files[1]} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Terragrunt fills in mocks in many ways, most of them without a word, and all of these units would be applied with one.
// The others only look like that, and must keep working.
func TestMockValuesAreNotApplied(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	const resource = "variable \"v\" {}\nresource \"terraform_data\" \"a\" {\n  input = var.v\n}\n"
	const mocks = "mock_outputs = { v = \"MOCK\" }\n"
	const shallow = "mock_outputs_merge_strategy_with_state = \"shallow\"\n"
	uses := func(dependency, attributes string) [2]string {
		return [2]string{"dependency \"a\" {\nconfig_path = \"../" + dependency + "\"\n" + attributes +
			"}\ninputs = { v = dependency.a.outputs.v }\n", resource}
	}
	// reads returns a unit that reads the block from another file, so Terragrunt evaluates it before gruntled sees it. The
	// file is in a directory of its own, and output is what the unit uses.
	reads := func(dependency, attributes, output string) [2]string {
		dir := filepath.Join(t.TempDir(), "read")
		target, err := filepath.Rel(dir, filepath.Join(project, "infrastructure", dependency))
		if err != nil {
			t.Fatal(err)
		}
		block := "dependency \"a\" {\nconfig_path = \"" + target + "\"\n" + attributes + "}\n"
		if err := errors.Join(os.Mkdir(dir, 0o700), os.WriteFile(filepath.Join(dir, "read.hcl"), []byte(block), 0o600)); err != nil {
			t.Fatal(err)
		}
		return [2]string{"locals {\n  other = read_terragrunt_config(\"" + dir + "/read.hcl\")\n}\n" +
			"dependencies {\n  paths = [\"../" + dependency + "\"]\n}\n" +
			"inputs = { v = local.other.dependency.a.outputs" + output + " }\n", resource}
	}
	absolute := func(unit [2]string, dependency string) [2]string {
		file := regexp.MustCompile(`"(/.*read\.hcl)"`).FindStringSubmatch(unit[0])[1]
		edit(t, file, regexp.MustCompile(`config_path = ".*"`).FindString(readFile(t, file)),
			"config_path = \""+filepath.Join(project, "infrastructure", dependency)+"\"")
		return unit
	}
	const onlyPlanAndApply = "mock_outputs_allowed_terraform_commands = [\"plan\", \"apply\"]\n"
	const deep = "mock_outputs_merge_strategy_with_state = \"deep_map_only\"\n"
	newWith := func(value string) string { return "mock_outputs = { new = \"MOCK\", tags = " + value + " }\n" }
	units := map[string][2]string{
		"a-empty":    {"", "resource \"terraform_data\" \"a\" {}\n"},
		"a-renamed":  {"", "output \"new\" {\n  value = \"real\"\n}\n"},
		"a-map":      {"", "output \"m\" {\n  value = { a = \"real\" }\n}\n"},
		"a-full":     {"", "output \"v\" {\n  value = \"real\"\n}\n"},
		"a-excluded": {"exclude {\n  if      = true\n  actions = [\"apply\"]\n}\n", "output \"v\" {\n  value = \"real\"\n}\n"},
		"a-ignored": {"errors {\n  ignore \"all\" {\n    ignorable_errors = [\".*\"]\n  }\n}\n",
			"resource \"terraform_data\" \"a\" {\n  provisioner \"local-exec\" {\n    command = \"exit 1\"\n  }\n}\n" +
				"output \"v\" {\n  value = terraform_data.a.id\n}\n"},

		"bad-empty":      uses("a-empty", mocks),
		"bad-listed":     uses("a-empty", mocks+"mock_outputs_allowed_terraform_commands = [\"plan\", \"apply\"]\n"),
		"bad-renamed":    uses("a-renamed", mocks+shallow),
		"bad-deprecated": uses("a-renamed", mocks+"mock_outputs_merge_with_state = true\n"),
		"bad-deep":       uses("a-renamed", mocks+"mock_outputs_merge_strategy_with_state = \"deep_map_only\"\n"),
		"bad-skip":       uses("a-full", mocks+"skip_outputs = true\n"),
		"bad-disabled":   uses("a-full", mocks+"enabled = false\n"),
		"bad-excluded":   uses("a-excluded", mocks),
		"bad-ignored":    uses("a-ignored", mocks),
		// These merge during an apply, but not during the check, which runs another command.
		"bad-read-merge":  reads("a-renamed", mocks+shallow+onlyPlanAndApply, ".v"),
		"bad-read-deep":   reads("a-renamed", mocks+deep+onlyPlanAndApply, ".v"),
		"good-read-merge": reads("a-full", mocks+shallow+onlyPlanAndApply, ".v"),
		// These have already merged, and the unit gets something that looks harmless.
		"bad-read-empty":     reads("a-renamed", newWith("{}")+shallow, ""),
		"bad-read-absolute":  absolute(reads("a-renamed", newWith("{}")+shallow, ""), "a-renamed"),
		"bad-read-list":      reads("a-renamed", newWith("[]")+shallow, ""),
		"bad-read-null":      reads("a-renamed", newWith("null")+shallow, ""),
		"bad-read-nested":    reads("a-map", "mock_outputs = { m = { a = \"MOCK\", tags = {} } }\n"+deep, ".m"),
		"bad-read-expansion": reads("a-full", "expansion {\n  for_each = toset([\"x\"])\n}\n"+mocks, ""),
		// These only look like that.
		"good-read-other-keys": reads("a-map", "mock_outputs = { m = { b = \"MOCK\" } }\n"+shallow, ".m.a"),
		"good-read-equal":      reads("a-full", "mock_outputs = { v = \"real\" }\n", ".v"),
		"good-read-deprecated": reads("a-renamed", "mock_outputs = { new = \"real\", v = \"MOCK\" }\nmock_outputs_merge_strategy_with_state = \"no_merge\"\n"+
			"mock_outputs_merge_with_state = true\n", ".new"),
		"bad-expansion": {"dependency \"a\" {\nexpansion {\n  for_each = toset([\"a-empty\"])\n}\nconfig_path = \"../${each.key}\"\n" + mocks +
			"}\ninputs = { v = dependency.a[\"a-empty\"].outputs.v }\n", resource},
		"bad-read": {"locals {\n  other = read_terragrunt_config(\"../bad-empty/terragrunt.hcl\")\n}\n" +
			"dependencies {\n  paths = [\"../a-empty\"]\n}\n" +
			"inputs = { v = local.other.dependency.a.outputs.v }\n", resource},

		"good-unlisted": uses("a-full", mocks),
		"good-shallow":  uses("a-full", mocks+shallow),
		"good-listed":   uses("a-renamed", "mock_outputs = { new = \"MOCK\", v = \"MOCK\" }\nmock_outputs_allowed_terraform_commands = [\"plan\"]\n"),
		"good-empty": {"dependency \"a\" {\nconfig_path = \"../a-empty\"\nmock_outputs = {}\n}\ninputs = { v = \"real\" }\n",
			resource},
		"good-read": {"locals {\n  other = read_terragrunt_config(\"../good-unlisted/terragrunt.hcl\")\n}\n" +
			"dependencies {\n  paths = [\"../a-full\"]\n}\n" +
			"inputs = { v = local.other.inputs.v }\n", resource},
	}
	// The name of the local doesn't matter.
	kept := reads("a-renamed", newWith("{}")+shallow, "")
	kept[0] = strings.Replace(strings.Replace(kept[0], `read.hcl")`, `read.hcl").dependency`, 1), "other.dependency", "other", 1)
	units["bad-read-kept"] = kept
	// Terragrunt can't even evaluate the outputs of this one.
	expansion := units["bad-read-expansion"]
	expansion[0] = strings.Replace(expansion[0], "a.outputs", "a.config_path", 1)
	units["bad-read-expansion"] = expansion
	single := reads("a-renamed", newWith("{}")+shallow, "")
	single[0] = strings.Replace(strings.Replace(single[0], `read.hcl")`, `read.hcl").dependency.a`, 1), "other.dependency.a", "other", 1)
	units["bad-read-single"] = single
	merged := reads("a-renamed", newWith("{}")+shallow, "")
	merged[0] = strings.Replace(strings.Replace(merged[0], "read_terragrunt_config(", "merge(read_terragrunt_config(", 1),
		`read.hcl")`, `read.hcl").dependency.a, { extra = 1 })`, 1)
	merged[0] = strings.Replace(merged[0], "other.dependency.a", "other", 1)
	units["bad-read-changed"] = merged
	// Without the rest of its configuration, nothing can use the outputs of such a block.
	harmless := reads("a-full", "expansion {\n  for_each = toset([\"x\"])\n}\n"+mocks, "")
	harmless[0] = strings.Replace(harmless[0], `read.hcl")`, `read.hcl").dependency`, 1)
	harmless[0] = strings.Replace(harmless[0], "local.other.dependency.a.outputs", `"real"`, 1)
	units["good-read-expansion"] = harmless

	// These are settings that a block is made from, and not blocks.
	const almost = "enabled = false, inputs = null, mock_outputs_allowed_terraform_commands = null, " +
		"mock_outputs_merge_strategy_with_state = null, mock_outputs_merge_with_state = null, name = \"a\""
	for name, more := range map[string]string{
		"plain":     "",
		"name":      "name = \"a\"",
		"extra":     "name = \"a\", outputs = { v = \"MOCK\" }, team = \"x\", enabled = false",
		"expansion": "name = \"a\", expansion = { for_each = [\"x\"] }",
		"no-skip":   almost + ", outputs = { v = \"other\" }",
		"no-output": almost + ", skip = null",
		"no-name":   strings.Replace(almost, "name = \"a\"", "name = null, outputs = null, skip = null", 1),
		"types":     strings.Replace(almost, "enabled = false", "enabled = \"no\", outputs = null, skip = \"no\"", 1),
	} {
		object := "{ config_path = \"../a-full\", mock_outputs = { v = \"MOCK\" }, " + more + " }"
		block := "dependency \"a\" {\n  config_path  = local.net.config_path\n  mock_outputs = local.net.mock_outputs\n}\n" +
			"inputs = { v = dependency.a.outputs.v }\n"
		units["good-object-"+name] = [2]string{"locals {\n  net  = " + object + "\n  list = [" + object + "]\n}\n" + block, resource}
		common := filepath.Join(t.TempDir(), "common.hcl")
		if err := os.WriteFile(common, []byte("locals {\n  net = "+object+"\n  dependency = { a = "+object+" }\n}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		units["good-object-read-"+name] = [2]string{"locals {\n  whole = read_terragrunt_config(\"" + common + "\")\n  net   = local.whole.locals.net\n" +
			"  c     = read_terragrunt_config(\"" + common + "\").locals\n}\n" + block, resource}
	}
	const stackMocks = "mock_outputs = { full = { v = \"MOCK\" }, empty = { v = \"MOCK\" } }\n"
	for name, unit := range map[string]string{"good-stack": "full", "bad-stack": "empty"} {
		units[name] = uses("a-stack", stackMocks)
		units[name] = [2]string{strings.Replace(units[name][0], "outputs.v", "outputs."+unit+".v", 1), resource}
	}
	shell(t, filepath.Join(project, "infrastructure"), `mkdir a-stack
		for unit in full empty; do
			printf 'unit "%s" {\n  source = "../a-%s"\n  path   = "%s"\n}\n' $unit $unit $unit >>a-stack/terragrunt.stack.hcl
		done`)
	// It uses the output that exists.
	listed := units["good-listed"]
	listed[0] = strings.Replace(listed[0], "outputs.v", "outputs.new", 1)
	units["good-listed"] = listed
	addUnits(t, project, units)
	run := apply(t, project, 1)
	want := map[string]string{"network": "applied"}
	for name := range units {
		switch {
		case strings.HasPrefix(name, "bad-"):
			want[name] = "failed"
			if name == "bad-stack" {
				// Terragrunt refuses this one itself.
				run.checkError(t, name, `does not have an attribute named "empty"`)
				continue
			}
			run.checkError(t, name, "gruntled refused to apply this unit: ")
			run.checkError(t, name, "mock_outputs")
		case strings.HasPrefix(name, "good-"):
			want[name] = "applied"
		}
	}
	run.checkStatuses(t, want)
	run.checkError(t, "bad-read-empty", "because these outputs are missing: tags.")
	run.checkError(t, "bad-renamed", "because these outputs are missing: v.")
	// Only changing the commands wouldn't help here.
	run.checkError(t, "bad-disabled", `Enable the block "a", or remove its mock_outputs`)
	for name := range units {
		if strings.HasPrefix(name, "a-") {
			continue
		}
		// Some of the dependencies can't be evaluated for anything but an apply.
		addUnits(t, project, map[string][2]string{name: {"", resource}})
		state := pullState(t, project, name)
		if strings.Contains(state, "MOCK") {
			t.Errorf("a mock value was applied to %s", name)
		}
		if good := strings.HasPrefix(name, "good-"); good != strings.Contains(state, "\"real\"") {
			t.Errorf("%s has an unexpected state:\n%s", name, state)
		}
	}
}

// The workspace that is selected decides where a local backend keeps the state, not only the path.
func TestApplyInSelectedWorkspace(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	kept := t.TempDir()
	shell(t, filepath.Join(project, "infrastructure"), `
		for unit in lost kept; do
			mkdir $unit
			cat >$unit/terragrunt.hcl <<'END'
terraform {
  before_hook "workspace" {
    commands = ["plan", "apply"]
    execute  = ["tofu", "workspace", "select", "-or-create", "prod"]
  }
}
END
			echo 'resource "terraform_data" "a" {}' >$unit/main.tf
		done
		printf 'terraform {\n  backend "local" {\n    path = "%s/lost.tfstate"\n  }\n}\n' "$KEPT" >>lost/main.tf
		printf 'terraform {\n  backend "local" {\n    workspace_dir = "%s"\n  }\n}\n' "$KEPT" >>kept/main.tf`, "KEPT="+kept)
	run := apply(t, project, 1)
	run.checkStatuses(t, map[string]string{"lost": "failed", "kept": "applied", "network": "applied"})
	run.checkError(t, "lost", "configure a backend")
	if _, err := os.Stat(filepath.Join(kept, "prod/terraform.tfstate")); err != nil {
		t.Error(err)
	}
}

// Everything was applied, but a hook's own apply couldn't save its state.
func TestUnsavedStateAfterSuccess(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	appendTo(t, project, "standalone", `terraform {
  after_hook "test" {
    commands = ["apply"]
    execute  = ["sh", "-c", "echo unsaved >errored.tfstate"]
  }
}`)
	run := apply(t, project, 1)
	run.checkStatuses(t, map[string]string{"standalone": "failed", "network": "applied"})
	run.checkSaved(t, "apply", "incomplete", "failed")
	found, err := exec.Command("find", append(run.downloads(t), "-name", "errored.tfstate")...).Output()
	file := strings.TrimSpace(string(found))
	if err != nil || file == "" || strings.Contains(file, "\n") {
		t.Fatalf("the unsaved state is gone: %v %q", err, found)
	}
	run.checkError(t, "standalone", file)
	if log := run.read(t, "private/log.txt"); !strings.Contains(log, file) {
		t.Error("the log doesn't say where the state is")
	}
	if got := run.stderr.String(); !strings.Contains(got, "gruntled: a state couldn't be saved") || strings.Contains(got, project) {
		t.Errorf("printed %q", got)
	}
}

// Something may kill only gruntled's part of an apply. OpenTofu goes on then, and gruntled must wait for it.
func TestKilledStandIn(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	file := filepath.Join(t.TempDir(), "apply")
	run := newRun(t, "apply", project)
	run.cmd.Env = append(run.cmd.Env, replaceCommand(t, "tofu", `[ "$1" = apply ] && grep -q random_id main.tf`,
		`echo $PPID >`+file+`.pid; touch `+file+`.started; for i in $(seq 50); do echo still working; sleep 0.1; done; touch `+file+`.finished; exit 0`))
	if err := run.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, file+".started")
	shell(t, project, "kill -9 $(cat "+file+".pid)")
	_ = run.cmd.Wait()
	if exit := run.cmd.ProcessState.ExitCode(); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	if _, err := os.Stat(file + ".finished"); err != nil {
		t.Error("gruntled didn't wait for OpenTofu, or OpenTofu was killed")
	}
	run.checkApplied(t, false)
	run.checkStatuses(t, map[string]string{"database": "failed", "dns": "blocked", "network": "applied"})
	if log := run.read(t, "private/log.txt"); !strings.Contains(log, "still working") {
		t.Error("OpenTofu's output is lost")
	}
}

// Terragrunt prints the output of run_cmd to the same place as what gruntled asks it for.
func TestApplyWithPrintingConfiguration(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	edit(t, filepath.Join(project, "root.hcl"), "locals {\n", `locals {
  who     = run_cmd("echo", "team")
  json    = run_cmd("echo", "{\"dependency\": {}, \"inputs\": {\"d0\": null}}")
  no_line = run_cmd("printf", "{\"dependency\": {")
`)
	const resource = "variable \"v\" {}\nresource \"terraform_data\" \"a\" {\n  input = var.v\n}\n"
	addUnits(t, project, map[string][2]string{
		"empty": {"", "resource \"terraform_data\" \"a\" {}\n"},
		"mocked": {"dependency \"a\" {\n  config_path = \"../empty\"\n  mock_outputs = { v = \"MOCK\" }\n}\n" +
			"inputs = { v = dependency.a.outputs.v }\n", resource},
	})
	run := apply(t, project, 1)
	// network has no dependencies, and database has one with mocks.
	run.checkStatuses(t, map[string]string{"network": "applied", "database": "applied", "dns": "applied", "empty": "applied", "mocked": "failed"})
	run.checkError(t, "mocked", "the dependency \"a\" would give it mock_outputs, because these outputs are missing: v.")
}

// Terragrunt already uses the port when gruntled runs it again to look for mock values.
func TestApplyWithProviderCache(t *testing.T) {
	t.Parallel()
	run := apply(t, appliedProject(t), 0, "TG_PROVIDER_CACHE=true", "TG_PROVIDER_CACHE_PORT=5758")
	run.checkStatuses(t, map[string]string{"network": "applied", "database": "applied", "dns": "applied"})
}

// The environment has credentials, so it must not be on the disk, where it would stay if something killed gruntled. The
// stand-in needs it, but OpenTofu must not get a second copy.
func TestApplyKeepsCredentialsOffTheDisk(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "slow-apply", project)
	seen := filepath.Join(t.TempDir(), "env")
	run := newRun(t, "apply", project)
	run.cmd.Env = append(run.cmd.Env, "TEST_CREDENTIAL=not-on-disk",
		replaceCommand(t, "tofu", `[ "$1" = apply ] && grep -q random_id main.tf`, "env >"+seen))
	if err := run.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.cmd.Process.Signal(syscall.SIGTERM); _ = run.cmd.Wait() })
	waitForFile(t, filepath.Join(project, "infrastructure/database/slow-started"))
	if found, _ := exec.Command("grep", "-rl", "not-on-disk", run.scratch).Output(); len(found) > 0 {
		t.Errorf("the environment is in %s", found)
	}
	if text, err := os.ReadFile(seen); err != nil || strings.Count(string(text), "not-on-disk") != 1 {
		t.Errorf("OpenTofu got this environment, with error %v:\n%s", err, text)
	}
	run.interruptApply(t, syscall.SIGINT)
}

// Whoever reads the output may be gone, but nobody may miss that a state wasn't saved.
func TestUnsavedStateIsAlwaysReported(t *testing.T) {
	t.Parallel()
	for _, arguments := range [][]string{nil, {"--output=full"}} {
		project := appliedProject(t)
		run := newRun(t, "apply", project)
		run.cmd.Args = append(run.cmd.Args, arguments...)
		run.cmd.Env = append(run.cmd.Env, replaceCommand(t, "tofu", `[ "$1" = apply ] && grep -q hello main.tf`,
			"echo unsaved >errored.tfstate; exit 1"))
		read, write, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = read.Close()
		run.cmd.Stdout = write
		if exit := run.run(t); exit != 1 {
			t.Errorf("exit code %d, want 1", exit)
		}
		_ = write.Close()
		if got := run.stderr.String(); !strings.Contains(got, "gruntled: a state couldn't be saved") {
			t.Errorf("printed %q with arguments %q", got, arguments)
		}
	}
}

func readFile(t *testing.T, file string) string {
	t.Helper()
	text, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// OpenTofu goes on when Terragrunt is killed, and nobody else can say what it did.
func TestKilledTerragrunt(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "slow-apply", project)
	run := startSlowApply(t, project)
	shell(t, project, `for file in /proc/[0-9]*/cmdline; do
		if tr '\0' ' ' <"$file" 2>/dev/null | grep -q "^[^ ]*terragrunt run .*--report-file $SCRATCH/.* apply "; then
			kill -9 "$(basename "$(dirname "$file")")"
		fi
	done`, "SCRATCH="+run.scratch)
	_ = run.cmd.Wait()
	if exit := run.cmd.ProcessState.ExitCode(); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkApplied(t, false)
	log := run.read(t, "private/log.txt")
	for _, want := range []string{"Terragrunt ended while something was still being applied, so gruntled interrupts that", "OpenTofu printed all of this:", "Interrupt received."} {
		if !strings.Contains(log, want) {
			t.Errorf("%q is missing from the log:\n%s", want, log)
		}
	}
}
