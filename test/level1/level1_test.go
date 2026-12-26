//go:build level1

// Package level1 tests the image's gruntled command against the throwaway project, using local state.
// Run it with test/level1.sh.
package level1

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

func TestScenarios(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		scenario string
		wantExit int
		want     string
	}{
		{"create", 0, `
UNIT        STATUS      CREATE  UPDATE  DESTROY
app/api     no_changes  0       0       0
app/web     no_changes  0       0       0
database    changes     1       0       0
dns         no_changes  0       0       0
network     no_changes  0       0       0
secrets     no_changes  0       0       0
standalone  no_changes  0       0       0
`},
		{"update", 0, `
UNIT        STATUS      CREATE  UPDATE  DESTROY
app/api     no_changes  0       0       0
app/web     no_changes  0       0       0
database    changes     0       1       0
dns         no_changes  0       0       0
network     no_changes  0       0       0
secrets     no_changes  0       0       0
standalone  no_changes  0       0       0
`},
		{"destroy", 0, `
UNIT        STATUS      CREATE  UPDATE  DESTROY
app/api     no_changes  0       0       0
app/web     no_changes  0       0       0
database    no_changes  0       0       0
dns         changes     0       0       1
network     no_changes  0       0       0
secrets     no_changes  0       0       0
standalone  no_changes  0       0       0
`},
		{"plan-failure", 1, planFailure},
	} {
		t.Run(test.scenario, func(t *testing.T) {
			t.Parallel()
			project := appliedProject(t)
			applyScenario(t, test.scenario, project)
			checkPlan(t, project, test.wantExit, test.want)
		})
	}
}

const planFailure = `
UNIT        STATUS      CREATE  UPDATE  DESTROY
app/api     blocked     -       -       -
app/web     blocked     -       -       -
database    failed      -       -       -
dns         blocked     -       -       -
network     no_changes  0       0       0
secrets     no_changes  0       0       0
standalone  no_changes  0       0       0
`

// Terragrunt exits 0 after an interrupted run even if units failed, so the report must decide.
func TestExitCodeIsNotTrusted(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	applyScenario(t, "plan-failure", project)
	checkPlan(t, project, 1, planFailure, tamper(t, `exit_code=0`)...)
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

func TestMissingReport(t *testing.T) {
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
`, tamper(t, `rm "$report"`)...)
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

// checkPlan runs gruntled plan and compares everything it prints with want. env is added to its environment.
func checkPlan(t *testing.T, project string, wantExit int, want string, env ...string) {
	t.Helper()
	scratch := t.TempDir()
	var stdout, stderr bytes.Buffer
	plan := exec.Command("gruntled", "plan")
	plan.Dir = project
	plan.Env = append(os.Environ(), "TMPDIR="+scratch)
	plan.Env = append(plan.Env, env...)
	plan.Stdout, plan.Stderr = &stdout, &stderr

	var exitError *exec.ExitError
	if err := plan.Run(); err != nil && !errors.As(err, &exitError) {
		t.Fatal(err)
	}
	if got := plan.ProcessState.ExitCode(); got != wantExit {
		t.Errorf("exit code %d, want %d", got, wantExit)
	}
	if got, want := stdout.String(), strings.TrimPrefix(want, "\n"); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if stderr.Len() > 0 {
		t.Errorf("unexpected error output:\n%s", &stderr)
	}
	// Plan JSON holds sensitive values in plain text.
	if left, _ := filepath.Glob(filepath.Join(scratch, "gruntled-*")); len(left) > 0 {
		t.Errorf("plan files were not deleted: %v", left)
	}
}
