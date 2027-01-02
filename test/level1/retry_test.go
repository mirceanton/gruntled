//go:build level1

package level1

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// attempts returns the attempt number and the status of every run, oldest first.
func (r *planRun) attempts(t *testing.T) []string {
	t.Helper()
	// The runs of one second only differ in their suffix, but these take longer.
	files, err := filepath.Glob(filepath.Join(r.results, "runs", "*", "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var attempts []string
	for _, file := range files {
		var record struct {
			Attempt json.Number
			Status  string
		}
		if err := json.Unmarshal([]byte(readFile(t, file)), &record); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, record.Attempt.String()+" "+record.Status)
	}
	return attempts
}

const lookedInDefault = "Looked for blocks in the default state directory, because GRUNTLED_STATE_DIR isn't set\n"

// unblock runs gruntled unblock and checks its exit code. Its output must not name files.
func unblock(t *testing.T, project string, wantExit int) string {
	t.Helper()
	command := exec.Command("gruntled", "unblock")
	command.Dir = project
	command.Env = append(os.Environ(), "CI=")
	output, _ := command.CombinedOutput()
	if exit := command.ProcessState.ExitCode(); exit != wantExit {
		t.Errorf("gruntled unblock exited with %d, want %d:\n%s", exit, wantExit, output)
	}
	if strings.Contains(string(output), project) {
		t.Errorf("gruntled unblock printed a path without a terminal:\n%s", output)
	}
	return string(output)
}

// checkBlocked checks that nothing can be applied now.
func checkBlocked(t *testing.T, project string) {
	t.Helper()
	touched := filepath.Join(t.TempDir(), "touched")
	run := newRun(t, "apply", project)
	// It must not even wait for another attempt.
	run.cmd.Env = append(run.cmd.Env, "GRUNTLED_RETRY_MAX_ATTEMPTS=3", replaceCommand(t, "tofu", "true", "touch "+touched))
	if exit := run.run(t); exit != 1 || !strings.HasPrefix(run.stderr.String(), "gruntled: applies are blocked, ") {
		t.Errorf("exit code %d and %q, want 1 and a message that applies are blocked", exit, &run.stderr)
	}
	if status := run.status(t); status != "blocked" {
		t.Errorf("status %q, want blocked", status)
	}
	if _, err := os.Stat(touched); err == nil {
		t.Error("OpenTofu ran although applies are blocked")
	}
	run.checkNothingPrivate(t)
	if strings.Contains(run.stderr.String(), project) {
		t.Errorf("a path was published:\n%s", &run.stderr)
	}
}

func recoveryFiles(t *testing.T, project string) []string {
	t.Helper()
	found, err := exec.Command("find", filepath.Join(project, "infrastructure"), "-name", "errored.tfstate").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(found))
}

func TestApplyIsRetried(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "apply-failure", project)
	edit(t, filepath.Join(project, "infrastructure/database/main.tf"), "&& exit 1", "&& mkdir '"+project+"/failed' && exit 1 || true")
	edit(t, filepath.Join(project, "infrastructure/database/main.tf"), "echo 'This", "[ -e '"+project+"/failed' ] || echo 'This")
	run := newRun(t, "apply", project)
	run.cmd.Env = append(run.cmd.Env, "GRUNTLED_RETRY_MAX_ATTEMPTS=3", "GRUNTLED_RETRY_INITIAL_BACKOFF=2s", "GRUNTLED_RETRY_MAX_BACKOFF=2s")
	if exit := run.run(t); exit != 0 {
		t.Errorf("exit code %d, want 0\n%s", exit, &run.stderr)
	}
	if got, want := strings.Join(run.attempts(t), ", "), "1 failed, 2 succeeded"; got != want {
		t.Errorf("got attempts %s, want %s", got, want)
	}
	if got, want := run.stderr.String(), "gruntled: attempt 1 of 3 failed, the next one starts in 2s\n"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
	if got := unblock(t, project, 0); got != lookedInDefault+"Applies aren't blocked.\n" {
		t.Errorf("gruntled unblock printed %q", got)
	}
}

func TestInterruptedWait(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "apply-failure", project)
	run := newRun(t, "apply", project)
	run.cmd.Env = append(run.cmd.Env, "GRUNTLED_RETRY_MAX_ATTEMPTS=3", "GRUNTLED_RETRY_INITIAL_BACKOFF=1h", "GRUNTLED_RETRY_MAX_BACKOFF=1h")
	log := filepath.Join(t.TempDir(), "stderr")
	file, err := os.Create(log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	run.cmd.Stderr = file
	run.start(t)
	for deadline := time.Now().Add(patience); !strings.Contains(readFile(t, log), "the next one starts in 1h0m0s"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it never waited for the next attempt")
		}
	}
	start := time.Now()
	if err := run.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = run.cmd.Wait()
	if exit := run.cmd.ProcessState.ExitCode(); exit != 1 || time.Since(start) > 5*time.Minute {
		t.Errorf("exit code %d after %v, want 1 long before the hour is over", exit, time.Since(start))
	}
	if got, want := readFile(t, log), "gruntled: attempt 1 of 3 failed, the next one starts in 1h0m0s\n"+
		"gruntled: interrupted while waiting for the next attempt\n"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
	run.checkSaved(t, "apply", "incomplete", "failed")
}

// Terragrunt can retry an apply by itself, and gruntled does too. Neither may happen with state that couldn't be saved, and
// nothing may delete it.
func TestUnsavedStateBlocksApplies(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	appendTo(t, project, "standalone", `errors {
  retry "everything" {
    retryable_errors   = [".*"]
    max_attempts       = 2
    sleep_interval_sec = 1
  }
}`)
	run := apply(t, project, 1, "GRUNTLED_RETRY_MAX_ATTEMPTS=3", replaceCommand(t, "tofu",
		`[ "$1" = apply ] && [ ! -e errored.tfstate ] && grep -q hello main.tf`,
		"echo unsaved >errored.tfstate; echo state not saved; exit 1"))
	run.checkStatuses(t, map[string]string{"standalone": "failed", "network": "applied"})
	if got := run.attempts(t); len(got) != 1 {
		t.Errorf("got attempts %q, want one", got)
	}

	checkBlocked(t, project)
	if got := unblock(t, project, 1); !strings.Contains(got, "there is still a file with an unsaved state") {
		t.Errorf("gruntled unblock printed %q", got)
	}
	files := recoveryFiles(t, project)
	if len(files) != 1 || readFile(t, files[0]) != "unsaved\n" {
		t.Fatalf("got recovery files %q, want one that is unchanged", files)
	}
	if err := os.Remove(files[0]); err != nil {
		t.Fatal(err)
	}
	checkBlocked(t, project)
	if got := unblock(t, project, 0); got != lookedInDefault+"Applies can start again.\n" {
		t.Errorf("gruntled unblock printed %q", got)
	}
	apply(t, project, 0)
}

// askForApproval does what OpenTofu does before it changes anything.
const askForApproval = `printf "Only 'yes' will be accepted to approve.\n\n  Enter a value: "; read answer; [ "$answer" = yes ] || exit 1; `

// Whatever killed OpenTofu, it had no chance to save its state or to leave a recovery file.
func TestKilledOpenTofuBlocksApplies(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	run := apply(t, project, 1, "GRUNTLED_RETRY_MAX_ATTEMPTS=3", replaceCommand(t, "tofu", `[ "$1" = apply ] && grep -q hello main.tf`,
		askForApproval+"kill -9 $$"))
	run.checkStatuses(t, map[string]string{"standalone": "failed", "network": "applied"})
	run.checkError(t, "standalone", "may not have been saved")
	if got := run.stderr.String(); !strings.HasPrefix(got, "gruntled: a state may not have been saved, ") || len(run.attempts(t)) != 1 {
		t.Errorf("printed %q in attempts %q", got, run.attempts(t))
	}
	checkBlocked(t, project)
	unblock(t, project, 0)
	apply(t, project, 0)
}

// Something can delete the file that OpenTofu prints to while it waits for a lock. Nobody would see its question then, so it must
// give up instead of holding the lock. Nothing was approved, so nothing is blocked.
func TestLostOutputBlocksNothing(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	run := apply(t, project, 1, replaceCommand(t, "tofu", `[ "$1" = apply ] && grep -q hello main.tf`,
		`rm "$(readlink /proc/$$/fd/1)"; `+askForApproval+"touch approved"))
	run.checkStatuses(t, map[string]string{"standalone": "failed", "network": "applied"})
	run.checkError(t, "standalone", "can't read what OpenTofu prints")
	if got := unblock(t, project, 0); got != lookedInDefault+"Applies aren't blocked.\n" {
		t.Errorf("gruntled unblock printed %q", got)
	}
	apply(t, project, 0)
}

// If nobody can tell whether applies are blocked, they are. Why is private, because it names the directory.
func TestUnreadableRecordsBlockApplies(t *testing.T) {
	t.Parallel()
	project := newProject(t)
	if err := os.WriteFile(filepath.Join(project, "infrastructure/.gruntled"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	checkBlocked(t, project)
	unblock(t, project, 1)
}

// A plan deletes its downloads, but a hook may have applied something in them.
func TestPlanKeepsUnsavedState(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	appendTo(t, project, "standalone", `terraform {
  after_hook "test" {
    commands = ["plan"]
    execute  = ["sh", "-c", "echo unsaved >errored.tfstate"]
  }
}`)
	run := newPlan(t, project)
	if exit := run.run(t); exit != 1 || !strings.Contains(run.stderr.String(), "a hook, or another apply in this project, may have left a state that couldn't be saved") {
		t.Errorf("exit code %d and %q, want 1 and an error about the state", exit, &run.stderr)
	}
	run.checkNothingPrivate(t)
	if files := recoveryFiles(t, project); len(files) != 1 {
		t.Errorf("got recovery files %q, want one", files)
	}
	checkBlocked(t, project)
}

// If the disk with the checkout is full, OpenTofu leaves an empty errored.tfstate and prints the state. The space for that is
// reserved.
func TestUnsavedStateOnFullDisk(t *testing.T) {
	t.Parallel()
	project := "/small/project"
	if _, err := os.Stat("/small"); err != nil {
		t.Fatal("this test needs a small volume, see test/level1.sh: ", err)
	}
	unit := filepath.Join(project, "infrastructure", "unit")
	if err := os.MkdirAll(unit, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(project) })
	for name, text := range map[string]string{
		"terragrunt.hcl": "",
		"main.tf": `terraform {
  backend "local" {
    path = "` + project + `/state/terraform.tfstate"
  }
}
resource "terraform_data" "a" {
  input = "` + marker + `"
  provisioner "local-exec" {
    command = "dd if=/dev/zero of=` + project + `/filler bs=4k 2>/dev/null; true"
  }
}
`,
	} {
		if err := os.WriteFile(filepath.Join(unit, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := apply(t, project, 1, "GRUNTLED_RETRY_MAX_ATTEMPTS=3")
	if err := os.Remove(filepath.Join(project, "filler")); err != nil {
		t.Fatal(err)
	}
	for _, file := range recoveryFiles(t, project) {
		if text := readFile(t, file); text != "" {
			t.Errorf("%s has %d bytes, so this doesn't test an empty file", file, len(text))
		}
		run.checkError(t, "unit", "The file "+file+" is empty or damaged")
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	printed, err := filepath.Glob(filepath.Join(project, "infrastructure/.gruntled/blocked/*.stderr"))
	if err != nil || len(printed) != 1 {
		t.Fatalf("got outputs %q and error %v, want one", printed, err)
	}
	run.checkError(t, "unit", printed[0])
	checkBlocked(t, project)
	unblock(t, project, 1)

	// These are the steps in docs/cli.md.
	shell(t, unit, `
		grep '^{' "$printed" | grep -v '^{"@' >"$dir/terraform.tfstate"
		(cd "$dir" && TF_WORKSPACE= tofu state pull >recovered.tfstate)
		[ "$(jq .serial "$dir/recovered.tfstate")" -gt 0 ]
		TF_WORKSPACE= terragrunt state push "$dir/recovered.tfstate"
	`, "printed="+printed[0], "dir="+t.TempDir(), "TF_WORKSPACE=other")
	if err := os.Remove(printed[0]); err != nil {
		t.Fatal(err)
	}
	unblock(t, project, 0)
	if state := pullState(t, project, "unit"); !strings.Contains(state, marker) {
		t.Errorf("the state lacks the resource:\n%s", state)
	}
	apply(t, project, 0)
}
