//go:build level1

// Package level1 tests the image's gruntled command against the throwaway project, using local state.
// Run it with test/level1.sh.
package level1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// base is a copy of the project that has been applied.
var base string

func TestMain(m *testing.M) {
	var err error
	if base, err = applyBase(); err != nil {
		fmt.Fprintln(os.Stderr, "apply the project:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// applyBase leaves its directory behind. It goes when level1.sh removes the container.
func applyBase() (string, error) {
	project, err := os.MkdirTemp("", "base-")
	if err != nil {
		return "", err
	}
	if err := os.CopyFS(project, os.DirFS("../project")); err != nil {
		return "", err
	}
	apply := exec.Command("terragrunt", "run", "--all", "--non-interactive", "--", "apply", "-auto-approve")
	apply.Dir = filepath.Join(project, "infrastructure")
	if output, err := apply.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, output)
	}
	return project, nil
}

func TestToolVersions(t *testing.T) {
	for _, test := range []struct{ tool, want string }{
		{"terragrunt", "1.2.0"},
		{"tofu", "v1.13.2"},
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

// Before the first apply, units with mock outputs can be planned. dns has none, so it fails.
func TestFirstPlan(t *testing.T) {
	t.Parallel()
	checkPlan(t, newProject(t), 1, `
UNIT        STATUS   CREATE  UPDATE  DESTROY
app/api     changes  1       0       0
app/web     changes  1       0       0
database    changes  2       0       0
dns         failed   -       -       -
network     changes  2       0       0
secrets     changes  2       0       0
standalone  changes  0       0       0
`)
}

func TestSecondPlan(t *testing.T) {
	t.Parallel()
	checkPlan(t, appliedProject(t), 0, `
UNIT        STATUS      CREATE  UPDATE  DESTROY
app/api     no_changes  0       0       0
app/web     no_changes  0       0       0
database    no_changes  0       0       0
dns         no_changes  0       0       0
network     no_changes  0       0       0
secrets     no_changes  0       0       0
standalone  no_changes  0       0       0
`)
}

// Every scenario that plans must give the result in its expected.json.
func TestScenarios(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("../scenarios/*/expected.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no scenarios found: %v", err)
	}
	for _, file := range files {
		var expected struct {
			Run   string
			Units map[string]expectedUnit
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
			stdout, exit := runPlan(t, project)

			wantExit := 0
			want := []string{"UNIT STATUS CREATE UPDATE DESTROY"}
			for _, name := range slices.Sorted(maps.Keys(expected.Units)) {
				unit := expected.Units[name]
				want = append(want, name+" "+unit.row())
				if !unit.planned() {
					wantExit = 1
				}
			}
			var got []string
			for line := range strings.Lines(stdout) {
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
	Status                        string
	Create, Update, Destroy       int
	Replace, Import, Forget, Move int
}

// planned reports whether gruntled should show the unit as planned. It can't count some changes yet (issue #3), so a
// unit with one of them is unknown.
func (u expectedUnit) planned() bool {
	return (u.Status == "no_changes" || u.Status == "changes") && u.Replace+u.Import+u.Forget+u.Move == 0
}

func (u expectedUnit) row() string {
	switch {
	case u.planned():
		return fmt.Sprintf("%s %d %d %d", u.Status, u.Create, u.Update, u.Destroy)
	case u.Status == "changes":
		return "unknown - - -"
	default:
		return u.Status + " - - -"
	}
}

// Terragrunt exits 0 after an interrupted run even if units failed, so the report must decide.
func TestExitCodeIsNotTrusted(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "plan-failure", project)
	checkPlan(t, project, 1, `
UNIT        STATUS      CREATE  UPDATE  DESTROY
app/api     blocked     -       -       -
app/web     blocked     -       -       -
database    failed      -       -       -
dns         blocked     -       -       -
network     no_changes  0       0       0
secrets     no_changes  0       0       0
standalone  no_changes  0       0       0
`, tamper(t, `exit_code=0`)...)
}

// A stack's units don't exist until Terragrunt generates them during the run.
func TestGeneratedUnitMissingFromReport(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "stack", project)
	checkPlan(t, project, 1, `
UNIT                               STATUS      CREATE  UPDATE  DESTROY
app/api                            no_changes  0       0       0
app/web                            no_changes  0       0       0
database                           no_changes  0       0       0
dns                                no_changes  0       0       0
network                            no_changes  0       0       0
secrets                            no_changes  0       0       0
stack/.terragrunt-stack/generated  unknown     -       -       -
standalone                         no_changes  0       0       0
`, tamper(t, `
		edited=$(jq 'map(select(.Name | startswith("stack/") | not))' "$report")
		echo "$edited" >"$report"
	`)...)
}

func TestMissingResultsAreUnknown(t *testing.T) {
	t.Parallel()
	checkPlan(t, appliedProject(t), 1, `
UNIT         STATUS      CREATE  UPDATE  DESTROY
app/api      no_changes  0       0       0
app/web      no_changes  0       0       0
database     unknown     -       -       -
dns          unknown     -       -       -
network      unknown     -       -       -
not-in-find  failed      -       -       -
secrets      unknown     -       -       -
standalone   no_changes  0       0       0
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
UNIT        STATUS   CREATE  UPDATE  DESTROY
app/api     unknown  -       -       -
app/web     unknown  -       -       -
database    unknown  -       -       -
dns         unknown  -       -       -
network     unknown  -       -       -
secrets     unknown  -       -       -
standalone  unknown  -       -       -
`, tamper(t, test.commands)...)
		})
	}
}

// newProject returns a copy of the project that has never been applied.
func newProject(t *testing.T) string {
	t.Helper()
	project := t.TempDir()
	if err := os.CopyFS(project, os.DirFS("../project")); err != nil {
		t.Fatal(err)
	}
	return project
}

// appliedProject returns a copy of the project with the state of base.
func appliedProject(t *testing.T) string {
	t.Helper()
	project := newProject(t)
	if err := os.CopyFS(filepath.Join(project, ".state"), os.DirFS(filepath.Join(base, ".state"))); err != nil {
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

// runPlan runs gruntled plan the way CI does, with env added to its environment, and returns its output and exit code.
// It also checks what every plan in CI must do: print no errors, delete its files and publish nothing private.
func runPlan(t *testing.T, project string, env ...string) (string, int) {
	t.Helper()
	run := newPlan(t, project)
	run.cmd.Env = append(append(run.cmd.Env, "CI=true"), env...)
	exit := run.run(t)
	if run.stderr.Len() > 0 {
		t.Errorf("unexpected error output:\n%s", &run.stderr)
	}
	run.checkScratch(t)
	run.checkNothingPrivate(t)
	return run.stdout.String(), exit
}

// planRun is one gruntled plan with its own results and scratch directories.
type planRun struct {
	cmd              *exec.Cmd
	stdout, stderr   bytes.Buffer
	results, scratch string
}

func newPlan(t *testing.T, project string, args ...string) *planRun {
	t.Helper()
	run := &planRun{results: t.TempDir(), scratch: t.TempDir()}
	run.cmd = exec.Command("gruntled", append([]string{"plan"}, args...)...)
	run.cmd.Dir = project
	// Whatever CI the tests run in must not decide what is printed.
	run.cmd.Env = append(os.Environ(), "CI=", "GRUNTLED_RESULTS_DIR="+run.results, "GRUNTLED_SCRATCH_DIR="+run.scratch)
	run.cmd.Stdout, run.cmd.Stderr = &run.stdout, &run.stderr
	return run
}

func (r *planRun) run(t *testing.T) (exit int) {
	t.Helper()
	var exitError *exec.ExitError
	if err := r.cmd.Run(); err != nil && !errors.As(err, &exitError) {
		t.Fatal(err)
	}
	return r.cmd.ProcessState.ExitCode()
}

// checkScratch checks that the plan's files are gone. Plan JSON holds sensitive values in plain text.
func (r *planRun) checkScratch(t *testing.T) {
	t.Helper()
	if left, err := os.ReadDir(r.scratch); err != nil || len(left) > 0 {
		t.Errorf("plan files were not deleted: %v %v", left, err)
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
