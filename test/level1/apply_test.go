//go:build level1

package level1

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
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
	run.checkError(t, "app/web", "-lock=false")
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
