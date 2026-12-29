//go:build level1

// Package level1 tests the image's gruntled command against the throwaway project, using local state.
// With the tag level2 as well, they use encrypted state in S3 instead.
// Run it with test/level1.sh or test/level2.sh.
package level1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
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

// base is a copy of the project that has been applied.
var base string

// Where projects keep their state. Level 2 replaces these to keep it in S3.
var (
	// createState gives a new project its own empty state.
	createState = func(project string) error { return nil }
	// copyState copies the state of one project to another.
	copyState = func(from, to string) error {
		return os.CopyFS(filepath.Join(to, ".state"), os.DirFS(filepath.Join(from, ".state")))
	}
)

func TestMain(m *testing.M) {
	var err error
	if base, err = applyBase(); err != nil {
		fmt.Fprintln(os.Stderr, "apply the project:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// applyBase leaves its directory behind. It goes when the container is removed.
func applyBase() (string, error) {
	project, err := os.MkdirTemp("", "base-")
	if err != nil {
		return "", err
	}
	if err := copyProject(project); err != nil {
		return "", err
	}
	apply := exec.Command("terragrunt", "run", "--all", "--non-interactive", "--", "apply", "-auto-approve")
	apply.Dir = filepath.Join(project, "infrastructure")
	if output, err := apply.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, output)
	}
	return project, nil
}

// copyProject copies the project to dir and gives the copy its own empty state.
func copyProject(dir string) error {
	if err := os.CopyFS(dir, os.DirFS("../project")); err != nil {
		return err
	}
	return createState(dir)
}

// toolVersions returns the versions that the image should have. It reads them from the other Dockerfile, so an update has to change both.
func toolVersions(t *testing.T) (terragrunt, tofu string) {
	t.Helper()
	text := readFile(t, "../Dockerfile")
	terragruntVersion := regexp.MustCompile(`(?m)^ARG TERRAGRUNT_VERSION=(\S+)$`).FindStringSubmatch(text)
	tofuVersion := regexp.MustCompile(`(?m)^FROM ghcr\.io/opentofu/opentofu:([0-9.]+)-minimal@`).FindStringSubmatch(text)
	if terragruntVersion == nil || tofuVersion == nil {
		t.Fatal("test/Dockerfile doesn't say which versions it uses")
	}
	return terragruntVersion[1], tofuVersion[1]
}

func TestToolVersions(t *testing.T) {
	terragrunt, tofu := toolVersions(t)
	for _, test := range []struct{ tool, want string }{
		{"terragrunt", "terragrunt version v" + terragrunt + "\n"},
		{"tofu", "OpenTofu v" + tofu + "\n"},
		{"git", "git version 2.56."},
	} {
		output, err := exec.Command(test.tool, "--version").Output()
		if err != nil {
			t.Errorf("%s --version: %v", test.tool, err)
		}
		if !strings.Contains(string(output), test.want) {
			t.Errorf("%s --version printed %q, want %q", test.tool, output, test.want)
		}
	}
}

// 1Password's provider needs glibc, which Alpine doesn't have. Without gcompat in the image, it can't even start.
func TestProviderForGlibc(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config := `terraform {
  required_providers {
    onepassword = {
      source  = "1Password/onepassword"
      version = "3.5.0"
    }
  }
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, arguments := range [][]string{{"init", "-no-color"}, {"providers", "schema", "-json"}} {
		var stderr bytes.Buffer
		tofu := exec.Command("tofu", arguments...)
		tofu.Dir, tofu.Stderr = dir, &stderr
		if err := tofu.Run(); err != nil {
			t.Fatalf("tofu %s: %v\n%s", arguments[0], err, &stderr)
		}
	}
}

// GRUNTLED_VERSION is the version the image was built with, if it is a release.
func TestVersion(t *testing.T) {
	t.Parallel()
	gruntled := "dev"
	if version := os.Getenv("GRUNTLED_VERSION"); version != "" {
		gruntled = version
	}
	terragrunt, tofu := toolVersions(t)
	for _, test := range []struct {
		name, tool, commands string
		wantExit             int
		want                 string
	}{
		{"every tool", "", "", 0, "Terragrunt  v" + terragrunt + "\nOpenTofu    v" + tofu + "\n"},
		{"broken tool", "tofu", "echo OpenTofu v1.13.2; exit 1", 1, "Terragrunt  v" + terragrunt + "\nOpenTofu    unknown\n"},
		{"unrecognised version", "terragrunt", "echo latest", 1, "Terragrunt  unknown\nOpenTofu    v" + tofu + "\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			bin := t.TempDir()
			if test.tool != "" {
				script := "#!/bin/sh\n" + test.commands + "\n"
				if err := os.WriteFile(filepath.Join(bin, test.tool), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			command := exec.Command("gruntled", "version")
			command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			command.Stdout, command.Stderr = &stdout, &stderr
			err := command.Run()
			if exit := command.ProcessState.ExitCode(); exit != test.wantExit {
				t.Errorf("exit code %d (%v), want %d", exit, err, test.wantExit)
			}
			if want := "gruntled    " + gruntled + "\n" + test.want; stdout.String() != want {
				t.Errorf("got:\n%s\nwant:\n%s", &stdout, want)
			}
			if test.tool == "" && stderr.Len() > 0 || !strings.Contains(stderr.String(), test.tool) {
				t.Errorf("error output should name the tool that failed (%q), got:\n%s", test.tool, &stderr)
			}
		})
	}
}

func TestPlanNeedsToolVersions(t *testing.T) {
	t.Parallel()
	run := newPlan(t, newProject(t))
	run.cmd.Env = append(run.cmd.Env, replaceCommand(t, "tofu", `[ "$1" = --version ]`, "echo latest; exit 0"))
	if exit := run.run(t); exit != 1 || !strings.Contains(run.stderr.String(), "gruntled: tofu --version: ") {
		t.Errorf("exit code %d and %q, want 1 and an error about tofu", exit, &run.stderr)
	}
	if status := run.status(t); status != "failed" {
		t.Errorf("status %q, want failed", status)
	}
}

// Before the first apply, units with mock outputs can be planned. dns has none, so it fails.
func TestFirstPlan(t *testing.T) {
	t.Parallel()
	checkPlan(t, newProject(t), 1, `
UNIT        STATUS   CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api     changes  1       0       0        0        0       0       0     1       yes
app/web     changes  1       0       0        0        0       0       0     1       yes
database    changes  2       0       0        0        0       0       0     1       yes
dns         failed   -       -       -        -        -       -       -     -       yes
network     changes  2       0       0        0        0       0       0     2       no
secrets     changes  2       0       0        0        0       0       0     2       no
standalone  changes  0       0       0        0        0       0       0     1       no

Risk: high
`)
}

func TestSecondPlan(t *testing.T) {
	t.Parallel()
	checkPlan(t, appliedProject(t), 0, `
UNIT        STATUS      CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api     no_changes  0       0       0        0        0       0       0     0       no
app/web     no_changes  0       0       0        0        0       0       0     0       no
database    no_changes  0       0       0        0        0       0       0     0       no
dns         no_changes  0       0       0        0        0       0       0     0       no
network     no_changes  0       0       0        0        0       0       0     0       no
secrets     no_changes  0       0       0        0        0       0       0     0       no
standalone  no_changes  0       0       0        0        0       0       0     0       no

Risk: none
`)
}

// A clean copy matches its code.
func TestCleanDrift(t *testing.T) {
	t.Parallel()
	run, exit := runCommand(t, "drift", appliedProject(t))
	if exit != 0 {
		t.Errorf("exit code %d, want 0", exit)
	}
	if got := run.stdout.String(); !strings.HasSuffix(got, "\n\nResult: clean\nRisk: none\n") {
		t.Errorf("got:\n%s", got)
	}
	run.checkSaved(t, "drift", "clean", "succeeded")
}

// driftScenarios are checked with gruntled drift instead of gruntled plan, which costs no extra plans. Other tests plan
// the same kinds of change.
var driftScenarios = []string{"drift", "import", "output-only"}

// Every scenario that plans must give the result in its expected.json.
func TestScenarios(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("../scenarios/*/expected.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no scenarios found: %v", err)
	}
	for _, file := range files {
		var expected struct {
			Run      string
			Units    map[string]expectedUnit
			Gruntled struct {
				Risk        string
				Provisional []string
			}
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &expected); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if expected.Run != "plan" {
			continue
		}
		scenario := filepath.Base(filepath.Dir(file))
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			project := appliedProject(t)
			applyScenario(t, scenario, project)
			command := "plan"
			if slices.Contains(driftScenarios, scenario) {
				command = "drift"
			}
			run, exit := runCommand(t, command, project)

			wantExit := 0
			want := []string{"UNIT STATUS CREATE UPDATE REPLACE DESTROY IMPORT FORGET MOVE OUTPUT PROVISIONAL"}
			for _, name := range slices.Sorted(maps.Keys(expected.Units)) {
				unit := expected.Units[name]
				provisional := "no"
				if slices.Contains(expected.Gruntled.Provisional, name) {
					provisional = "yes"
				}
				want = append(want, name+" "+unit.row()+" "+provisional)
				if !unit.planned() {
					wantExit = 1
				}
			}
			want = append(want, "")
			if command == "drift" {
				want = append(want, "Result: drifted")
				wantExit = 2
				run.checkSaved(t, "drift", "drifted", "succeeded")
			}
			want = append(want, "Risk: "+expected.Gruntled.Risk)
			var got []string
			for line := range strings.Lines(run.stdout.String()) {
				got = append(got, strings.Join(strings.Fields(line), " "))
			}
			if !slices.Equal(got, want) {
				t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if exit != wantExit {
				t.Errorf("exit code %d, want %d", exit, wantExit)
			}
		})
	}
}

// expectedUnit is a unit in a scenario's expected.json.
type expectedUnit struct {
	Status                           string
	Create, Update, Replace, Destroy int
	Import, Forget, Move, Output     int
}

func (u expectedUnit) planned() bool {
	return u.Status == "no_changes" || u.Status == "changes"
}

func (u expectedUnit) row() string {
	if !u.planned() {
		return u.Status + strings.Repeat(" -", 8)
	}
	return fmt.Sprintf("%s %d %d %d %d %d %d %d %d", u.Status,
		u.Create, u.Update, u.Replace, u.Destroy, u.Import, u.Forget, u.Move, u.Output)
}

// Terragrunt exits 0 after an interrupted run even if units failed, so the report must decide.
func TestExitCodeIsNotTrusted(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "plan-failure", project)
	checkPlan(t, project, 1, `
UNIT        STATUS      CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api     blocked     -       -       -        -        -       -       -     -       no
app/web     blocked     -       -       -        -        -       -       -     -       no
database    failed      -       -       -        -        -       -       -     -       no
dns         blocked     -       -       -        -        -       -       -     -       no
network     no_changes  0       0       0        0        0       0       0     0       no
secrets     no_changes  0       0       0        0        0       0       0     0       no
standalone  no_changes  0       0       0        0        0       0       0     0       no

Risk: high
`, tamper(t, `exit_code=0`)...)
}

// Terragrunt fails a unit whose dependencies block names another unit's file, and lists the dependency as that file.
func TestDependencyOnFile(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "import", project)
	file := filepath.Join(project, "infrastructure/standalone/terragrunt.hcl")
	config, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	config = append(config, "\ndependencies {\n  paths = [\"../network/terragrunt.hcl\"]\n}\n"...)
	if err := os.WriteFile(file, config, 0o644); err != nil {
		t.Fatal(err)
	}
	checkPlan(t, project, 1, `
UNIT        STATUS      CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api     no_changes  0       0       0        0        0       0       0     0       yes
app/web     no_changes  0       0       0        0        0       0       0     0       yes
database    no_changes  0       0       0        0        0       0       0     0       yes
dns         no_changes  0       0       0        0        0       0       0     0       yes
network     changes     0       0       0        0        1       0       0     0       no
secrets     no_changes  0       0       0        0        0       0       0     0       no
standalone  failed      -       -       -        -        -       -       -     -       yes

Risk: high
`)
}

// A stack's units don't exist until Terragrunt generates them during the run. It must do so even if told not to, because
// otherwise nothing would show that they are missing.
func TestGeneratedUnitMissingFromReport(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "stack", project)
	checkPlan(t, project, 1, `
UNIT                               STATUS      CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api                            no_changes  0       0       0        0        0       0       0     0       no
app/web                            no_changes  0       0       0        0        0       0       0     0       no
database                           no_changes  0       0       0        0        0       0       0     0       no
dns                                no_changes  0       0       0        0        0       0       0     0       no
network                            no_changes  0       0       0        0        0       0       0     0       no
secrets                            no_changes  0       0       0        0        0       0       0     0       no
stack/.terragrunt-stack/generated  unknown     -       -       -        -        -       -       -     -       no
standalone                         no_changes  0       0       0        0        0       0       0     0       no

Risk: high
`, append(tamper(t, `
		edited=$(jq 'map(select(.Name | startswith("stack/") | not))' "$report")
		echo "$edited" >"$report"
	`), "TG_NO_STACK_GENERATE=true")...)
}

func TestMissingResultsAreUnknown(t *testing.T) {
	t.Parallel()
	checkPlan(t, appliedProject(t), 1, `
UNIT         STATUS      CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api      no_changes  0       0       0        0        0       0       0     0       no
app/web      no_changes  0       0       0        0        0       0       0     0       no
database     unknown     -       -       -        -        -       -       -     -       no
dns          unknown     -       -       -        -        -       -       -     -       no
network      unknown     -       -       -        -        -       -       -     -       no
not-in-find  failed      -       -       -        -        -       -       -     -       no
secrets      unknown     -       -       -        -        -       -       -     -       no
standalone   no_changes  0       0       0        0        0       0       0     0       no

Risk: high
`, tamper(t, `
		edited=$(jq 'map(select(.Name != "network")) + [{Name: "not-in-find", Result: "failed"}]' "$report")
		echo "$edited" >"$report"
		rm "$json/database/tfplan.json"
		truncate -s 100 "$json/dns/tfplan.json"
		echo '{}' >"$json/secrets/tfplan.json"
	`)...)
}

func TestUnusableReport(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, commands string }{
		{"missing", `rm "$report"`},
		{"cut short", `truncate -s 100 "$report"`},
		{"one invalid entry", `edited=$(jq '.[0].Name = 1' "$report"); echo "$edited" >"$report"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			checkPlan(t, appliedProject(t), 1, `
UNIT        STATUS   CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api     unknown  -       -       -        -        -       -       -     -       no
app/web     unknown  -       -       -        -        -       -       -     -       no
database    unknown  -       -       -        -        -       -       -     -       no
dns         unknown  -       -       -        -        -       -       -     -       no
network     unknown  -       -       -        -        -       -       -     -       no
secrets     unknown  -       -       -        -        -       -       -     -       no
standalone  unknown  -       -       -        -        -       -       -     -       no

Risk: high
`, tamper(t, test.commands)...)
		})
	}
}

// newProject returns a copy of the project that has never been applied.
func newProject(t *testing.T) string {
	t.Helper()
	project := t.TempDir()
	if err := copyProject(project); err != nil {
		t.Fatal(err)
	}
	return project
}

// appliedProject returns a copy of the project with the state of base.
func appliedProject(t *testing.T) string {
	t.Helper()
	project := newProject(t)
	if err := copyState(base, project); err != nil {
		t.Fatal(err)
	}
	return project
}

func applyScenario(t *testing.T, name, project string) {
	t.Helper()
	if output, err := exec.Command("../scenario.sh", name, project).CombinedOutput(); err != nil {
		t.Fatalf("apply scenario %s: %v\n%s", name, err, output)
	}
}

// tamper returns the environment that makes terragrunt.sh stand in for Terragrunt and run commands after each plan.
func tamper(t *testing.T, commands string) []string {
	t.Helper()
	script, err := filepath.Abs("terragrunt.sh")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(script, filepath.Join(bin, "terragrunt")); err != nil {
		t.Fatal(err)
	}
	return []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "TAMPER=" + commands}
}

// checkPlan runs gruntled plan and compares its exit code and everything it prints.
func checkPlan(t *testing.T, project string, wantExit int, want string, env ...string) {
	t.Helper()
	stdout, exit := runPlan(t, project, env...)
	if exit != wantExit {
		t.Errorf("exit code %d, want %d", exit, wantExit)
	}
	if want := strings.TrimPrefix(want, "\n"); stdout != want {
		t.Errorf("got:\n%s\nwant:\n%s", stdout, want)
	}
}

// runPlan runs gruntled plan like runCommand, and returns its output and exit code.
func runPlan(t *testing.T, project string, env ...string) (string, int) {
	t.Helper()
	run, exit := runCommand(t, "plan", project, env...)
	return run.stdout.String(), exit
}

// runCommand runs a gruntled command without a terminal, with env added to its environment, and returns its exit code.
// It also checks what every such run must do: print no errors, delete its files and publish nothing private.
func runCommand(t *testing.T, command, project string, env ...string) (*planRun, int) {
	t.Helper()
	run := newRun(t, command, project)
	run.cmd.Env = append(run.cmd.Env, env...)
	exit := run.run(t)
	// The summary can't explain why a unit is unknown, so it says where to look.
	if got := run.stderr.String(); got != "" && got != run.logPointer(t) {
		t.Errorf("unexpected error output:\n%s", got)
	}
	run.checkScratch(t)
	run.checkNothingPrivate(t)
	return run, exit
}

// planRun is one gruntled plan, apply or drift check with its own results and scratch directories.
type planRun struct {
	cmd              *exec.Cmd
	stdout, stderr   bytes.Buffer
	results, scratch string
	// oldDownloads holds what earlier applies left behind.
	oldDownloads []string
}

func newPlan(t *testing.T, project string, args ...string) *planRun {
	t.Helper()
	return newRun(t, "plan", project, args...)
}

func newRun(t *testing.T, command, project string, args ...string) *planRun {
	t.Helper()
	run := &planRun{results: t.TempDir(), scratch: t.TempDir(), oldDownloads: listDownloads(t, project)}
	// Something that waits forever must fail the test instead of hanging it.
	limited, stop := context.WithTimeout(context.Background(), patience)
	t.Cleanup(stop)
	run.cmd = exec.CommandContext(limited, "gruntled", append([]string{command}, args...)...)
	run.cmd.WaitDelay = time.Minute
	run.cmd.Dir = project
	// CI is unset, because safe output must not depend on it. Tests of retries allow more attempts.
	run.cmd.Env = append(os.Environ(), "CI=", "GRUNTLED_RETRY_MAX_ATTEMPTS=1", "GRUNTLED_RESULTS_DIR="+run.results, "GRUNTLED_SCRATCH_DIR="+run.scratch)
	run.cmd.Stdout, run.cmd.Stderr = &run.stdout, &run.stderr
	return run
}

// patience is how long a test waits for something that must happen. It only matters if that doesn't happen, so it is long
// enough for a busy machine.
const patience = 15 * time.Minute

// start starts gruntled for a test that does something in the meantime. If the test fails before the end of the run, that is
// stopped, because it would still write to directories that the test deletes.
func (r *planRun) start(t *testing.T) {
	t.Helper()
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if r.cmd.ProcessState == nil {
			_ = r.cmd.Process.Signal(syscall.SIGTERM)
			_ = r.cmd.Wait()
		}
	})
}

func (r *planRun) run(t *testing.T) (exit int) {
	t.Helper()
	var exitError *exec.ExitError
	if err := r.cmd.Run(); err != nil && !errors.As(err, &exitError) {
		t.Fatal(err)
	}
	return r.cmd.ProcessState.ExitCode()
}

// logPointer returns what gruntled says about units that are unknown for a reason that only the log gives.
func (r *planRun) logPointer(t *testing.T) string {
	t.Helper()
	return "gruntled: some units are unknown, details are in the private log of run " + filepath.Base(r.dir(t)) + "\n"
}

// checkScratch checks that the plan's files and downloads are gone. Plan JSON holds sensitive values in plain text.
func (r *planRun) checkScratch(t *testing.T) {
	t.Helper()
	if left, err := os.ReadDir(r.scratch); err != nil || len(left) > 0 {
		t.Errorf("plan files were not deleted: %v %v", left, err)
	}
	if left := r.downloads(t); len(left) > 0 {
		t.Errorf("downloads were not deleted: %v", left)
	}
}

// checkNothingPrivate checks everything a plan may publish.
func (r *planRun) checkNothingPrivate(t *testing.T) {
	t.Helper()
	for name, text := range map[string]string{
		"stdout": r.stdout.String(), "stderr": r.stderr.String(), "summary.json": r.read(t, "summary.json"),
	} {
		for _, private := range []string{
			marker, "fails to plan on purpose", "terraform_data", "random_", "database_password", "mock-", r.scratch,
		} {
			if strings.Contains(text, private) {
				t.Errorf("%s contains %q:\n%s", name, private, text)
			}
		}
	}
}

// dir returns the directory of the only run.
func (r *planRun) dir(t *testing.T) string {
	t.Helper()
	runs, err := filepath.Glob(filepath.Join(r.results, "runs", "*"))
	if err != nil || len(runs) != 1 {
		t.Fatalf("got runs %v, want one", runs)
	}
	return runs[0]
}

// read returns a file of the only run, or nothing if it doesn't exist.
func (r *planRun) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(r.dir(t), name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

// files lists the files of the only run.
func (r *planRun) files(t *testing.T) []string {
	t.Helper()
	var files []string
	dir := r.dir(t)
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, strings.TrimPrefix(path, dir+"/"))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func (r *planRun) status(t *testing.T) string {
	t.Helper()
	var record struct{ Status string }
	if err := json.Unmarshal([]byte(r.read(t, "run.json")), &record); err != nil {
		t.Fatalf("run.json: %v", err)
	}
	return record.Status
}

// checkSaved checks the kind of the only run, the result in its summary and the status in its record.
func (r *planRun) checkSaved(t *testing.T, kind, result, status string) {
	t.Helper()
	var summary struct{ Kind, Result string }
	if err := json.Unmarshal([]byte(r.read(t, "summary.json")), &summary); err != nil {
		t.Fatalf("summary.json: %v", err)
	}
	if summary.Kind != kind || summary.Result != result {
		t.Errorf("summary.json has kind %q and result %q, want %q and %q", summary.Kind, summary.Result, kind, result)
	}
	if id := filepath.Base(r.dir(t)); !strings.HasSuffix(id, "Z-"+kind) {
		t.Errorf("run ID %q doesn't name the kind %s", id, kind)
	}
	if got := r.status(t); got != status {
		t.Errorf("status %q, want %q", got, status)
	}
}
