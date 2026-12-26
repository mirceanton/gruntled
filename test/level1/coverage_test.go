//go:build level1

package level1

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// driftedProject returns an applied project in which dns has drifted.
func driftedProject(t *testing.T) string {
	t.Helper()
	project := appliedProject(t)
	applyScenario(t, "drift", project)
	return project
}

// checkStatuses checks the status of some units in what a run printed.
func (r *planRun) checkStatuses(t *testing.T, want map[string]string) {
	t.Helper()
	for unit, status := range want {
		if !regexp.MustCompile("(?m)^" + regexp.QuoteMeta(unit) + " +" + status + " ").MatchString(r.stdout.String()) {
			t.Errorf("%s isn't %s:\n%s", unit, status, &r.stdout)
		}
	}
}

// None of these may leave out the unit that drifted. A harmless argument must not get in the way.
func TestUnitSelectionIsIgnored(t *testing.T) {
	t.Parallel()
	project := driftedProject(t)
	if err := os.WriteFile(filepath.Join(project, "infrastructure/.terragrunt-filters"), []byte("!./dns\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	excludes := filepath.Join(t.TempDir(), "excludes")
	if err := os.WriteFile(excludes, []byte("dns\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run, exit := runCommand(t, "drift", project,
		"TG_FILTER=!./dns", "TG_QUEUE_EXCLUDE_DIR=dns", "TG_QUEUE_INCLUDE_DIR=network", "TG_QUEUE_EXCLUDES_FILE="+excludes,
		"TERRAGRUNT_EXCLUDE_DIR=dns", "TERRAGRUNT_EXCLUDES_FILE="+excludes, "TG_UNITS_THAT_INCLUDE=none.hcl",
		"TG_WORKING_DIR=network", "TF_CLI_ARGS_plan=-parallelism=3")
	if exit != 2 {
		t.Errorf("exit code %d, want 2", exit)
	}
	run.checkStatuses(t, map[string]string{"dns": "changes", "network": "no_changes", "standalone": "no_changes"})
	run.checkSaved(t, "drift", "drifted", "succeeded")
}

// terragrunt find can't be told to ignore this file, so the run stops.
func TestExcludesFile(t *testing.T) {
	t.Parallel()
	project := driftedProject(t)
	if err := os.WriteFile(filepath.Join(project, "infrastructure/.terragrunt-excludes"), []byte("dns\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := newRun(t, "drift", project)
	if exit := run.run(t); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkScratch(t)
	if got := run.stderr.String(); !strings.Contains(got, ".terragrunt-excludes can leave units out") || run.stdout.Len() > 0 {
		t.Errorf("printed %q and %q", &run.stdout, got)
	}
	if got := run.status(t); got != "failed" {
		t.Errorf("status %q, want failed", got)
	}
}

// If Terragrunt leaves a unit out for a reason gruntled doesn't know, both of its commands agree that it doesn't exist.
func TestUnitThatTerragruntLeavesOut(t *testing.T) {
	t.Parallel()
	run, exit := runCommand(t, "drift", driftedProject(t),
		replaceCommand(t, "terragrunt", `[ "$1" != --version ]`, "export TG_FILTER='!./dns'"))
	if exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkStatuses(t, map[string]string{"dns": "unknown", "network": "no_changes"})
	run.checkSaved(t, "drift", "incomplete", "failed")
	if got := run.read(t, "private/errors/dns.txt"); !strings.Contains(got, "left this unit or stack out") {
		t.Errorf("got error text %q", got)
	}
}

// Terragrunt says nothing about any of these units, except the one in infrastructure itself, which it calls both . and
// infrastructure. The linked modules must not matter.
func TestUnitsThatTerragruntSkips(t *testing.T) {
	t.Parallel()
	project := driftedProject(t)
	infrastructure := filepath.Join(project, "infrastructure")
	command := exec.Command("sh", "-ec", `
		rm dns/terragrunt.hcl
		echo '{"dependency": {"web": {"config_path": "../app/web"}}}' >dns/terragrunt.hcl.json
		cp standalone/main.tf .
		echo >terragrunt.hcl
		mv standalone ../real
		ln -s ../real standalone
		ln -s ../modules modules`)
	command.Dir = infrastructure
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
	run, exit := runCommand(t, "drift", project)
	if exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkStatuses(t, map[string]string{
		"dns": "unknown", "standalone": "unknown", "infrastructure": "changes", "network": "no_changes",
	})
	if got := run.stdout.String(); strings.Contains(got, "\n. ") || strings.Contains(got, "modules") {
		t.Errorf("unexpected units:\n%s", got)
	}
	run.checkSaved(t, "drift", "incomplete", "failed")
	for unit, want := range map[string]string{"dns": "terragrunt.hcl.json", "standalone": "standalone is a link"} {
		if got := run.read(t, "private/errors/"+unit+".txt"); !strings.Contains(got, want) {
			t.Errorf("the error text of %s doesn't mention %q: %q", unit, want, got)
		}
	}
	if got := run.read(t, "private/plans/infrastructure.txt"); !strings.Contains(got, "Changes to Outputs:") {
		t.Errorf("the unit in infrastructure has no readable plan: %q", got)
	}
}

// These stop a run, so the error must say what to change. It is public, so it can't repeat a setting's value.
func TestErrorsSayWhatToChange(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	both := appliedProject(t)
	if err := os.WriteFile(filepath.Join(both, "infrastructure/dns/terragrunt.stack.hcl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	gruntled, err := exec.LookPath("gruntled")
	if err != nil {
		t.Fatal(err)
	}
	link, duplicate := t.TempDir(), t.TempDir()
	if err := os.Symlink(gruntled, filepath.Join(link, "tofu")); err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(gruntled)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(duplicate, "tofu"), program, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, project, env, want string }{
		{"argument for plans in TF_CLI_ARGS", project, "TF_CLI_ARGS=-target=private.value", "TF_CLI_ARGS_plan"},
		{"unit and stack in one directory", both, "", "dns contains both terragrunt.hcl and terragrunt.stack.hcl"},
		{"another name for unit files", project, "TG_CONFIG=private.value", "TG_CONFIG"},
		{"tofu is a link to gruntled", project, "PATH=" + link + ":" + os.Getenv("PATH"), "the tofu on the PATH is gruntled"},
		{"tofu is a copy of gruntled", project, "PATH=" + duplicate + ":" + os.Getenv("PATH"), "tofu --version"},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := newRun(t, "drift", test.project)
			run.cmd.Env = append(run.cmd.Env, test.env)
			if exit := run.run(t); exit != 1 {
				t.Errorf("exit code %d, want 1", exit)
			}
			run.checkScratch(t)
			got := run.stderr.String()
			if !strings.Contains(got, test.want) || strings.Contains(got, "private.value") || run.stdout.Len() > 0 {
				t.Errorf("printed %q and %q, want an error with %q", &run.stdout, got, test.want)
			}
			if test.name == "tofu is a copy of gruntled" && !strings.Contains(run.read(t, "private/log.txt"), "the tofu on the PATH is gruntled") {
				t.Errorf("the log doesn't explain the error")
			}
		})
	}
}

func TestPlanThatIsNotFull(t *testing.T) {
	t.Parallel()
	const target = "-target=terraform_data.nothing"
	extraArguments := func(attributes string) string {
		return "\nterraform {\n  extra_arguments \"test\" {\n    commands = [\"plan\"]\n    " + attributes + "\n  }\n}\n"
	}
	for _, test := range []struct {
		name string
		// What to add to the configuration of each unit.
		config map[string]string
		env    []string
		want   map[string]string
		// What the error text of each unknown unit must mention.
		reasons map[string]string
	}{
		{
			name: "extra_arguments",
			config: map[string]string{
				"dns":        extraArguments(`arguments = ["` + target + `"]`),
				"network":    extraArguments(`arguments = ["-refresh=false"]`),
				"standalone": extraArguments(`env_vars = { TF_CLI_ARGS_plan = "-exclude=terraform_data.nothing" }`),
				"secrets":    extraArguments(`arguments = ["-parallelism=3"]`),
			},
			want: map[string]string{
				"dns": "unknown", "network": "unknown", "standalone": "unknown", "secrets": "no_changes", "database": "no_changes",
			},
			reasons: map[string]string{"dns": "-target", "network": "-refresh=false", "standalone": "-exclude"},
		},
		{
			name:    "TF_CLI_ARGS_plan",
			env:     []string{"TF_CLI_ARGS_plan=" + target},
			want:    map[string]string{"dns": "unknown", "network": "unknown", "standalone": "unknown"},
			reasons: map[string]string{"dns": "-target"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			project := driftedProject(t)
			for unit, config := range test.config {
				file := filepath.Join(project, "infrastructure", unit, "terragrunt.hcl")
				old, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, slices.Concat(old, []byte(config)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			run, exit := runCommand(t, "drift", project, test.env...)
			if exit != 1 {
				t.Errorf("exit code %d, want 1", exit)
			}
			run.checkStatuses(t, test.want)
			run.checkSaved(t, "drift", "incomplete", "failed")
			for unit, want := range test.reasons {
				if got := run.read(t, "private/errors/"+unit+".txt"); !strings.Contains(got, want) {
					t.Errorf("the error text of %s doesn't mention %s: %q", unit, want, got)
				}
			}
		})
	}
}
