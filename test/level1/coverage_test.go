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

// shell runs commands in dir. Git may use local repos as submodules, and does no maintenance, which would go on in the
// background and change files that are being copied or deleted.
func shell(t *testing.T, dir, commands string, env ...string) {
	t.Helper()
	command := exec.Command("sh", "-ec", commands)
	command.Dir = dir
	command.Env = append(os.Environ(), append(env,
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=protocol.file.allow", "GIT_CONFIG_VALUE_0=always",
		"GIT_CONFIG_KEY_1=maintenance.auto", "GIT_CONFIG_VALUE_1=false")...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, output)
	}
}

// Terragrunt and OpenTofu keep copies of remote modules, and those must not hide a change to the module.
func TestSourcesAreCurrent(t *testing.T) {
	t.Parallel()
	project, module := appliedProject(t), t.TempDir()
	shell(t, module, `
		mkdir unit generated
		for dir in . unit; do echo 'resource "terraform_data" "a" { input = "one" }' >$dir/main.tf; done
		root='include "root" { path = find_in_parent_folders("root.hcl") }'
		echo "$root" >unit/terragrunt.hcl
		printf '%s\nterraform { source = "%s" }\n' "$root" "git::file://$PWD" >generated/terragrunt.hcl
		git init --quiet --initial-branch main
		git add .
		git commit --quiet --message one
		cp -R . "$OLD"

		cd "$INFRASTRUCTURE"
		mkdir default branch call stack
		printf '%s\nterraform { source = "%s" }\n' "$root" "git::file://$OLDPWD" >default/terragrunt.hcl
		printf '%s\nterraform { source = "%s" }\n' "$root" "git::file://$OLDPWD?ref=main" >branch/terragrunt.hcl
		echo "$root" >call/terragrunt.hcl
		mkdir call/child
		echo 'resource "terraform_data" "a" { input = "one" }' >call/child/main.tf
		printf 'module "a" { source = "%s" }\nmodule "b" { source = "./child" }\n' "git::file://$OLDPWD" >call/main.tf
		for unit in unit generated; do
			printf 'unit "%s" {\n  source = "%s"\n  path = "%s"\n}\n' $unit "git::file://$OLDPWD//$unit?ref=main" $unit
		done >stack/terragrunt.stack.hcl
		terragrunt run --all --non-interactive -- apply -auto-approve
		# State that a failed apply couldn't save is in the cache.
		touch default/.terragrunt-cache/errored.tfstate`,
		"INFRASTRUCTURE="+filepath.Join(project, "infrastructure"), "OLD="+filepath.Join(module, "..", "old"))
	shell(t, module, `sed -i.bak s/one/two/ main.tf unit/main.tf && git commit --quiet --all --message two`)

	old := filepath.Join(module, "..", "old")
	want := map[string]string{"network": "no_changes"}
	for _, unit := range []string{"default", "branch", "call", "stack/.terragrunt-stack/unit", "stack/.terragrunt-stack/generated"} {
		want[unit] = "changes +0 +1"
	}
	for _, test := range []struct {
		command string
		exit    int
		env     []string
	}{
		{"drift", 2, nil},
		{"plan", 0, []string{"TG_SOURCE=" + old, "TERRAGRUNT_SOURCE=" + old}},
		{"drift", 2, []string{"TG_SOURCE_MAP=git::file://" + module + "=" + old, "TERRAGRUNT_SOURCE_MAP=git::file://" + module + "=" + old}},
	} {
		run, exit := runCommand(t, test.command, project, test.env...)
		if exit != test.exit {
			t.Errorf("exit code %d, want %d", exit, test.exit)
		}
		run.checkStatuses(t, want)
	}
	if _, err := os.Stat(filepath.Join(project, "infrastructure/default/.terragrunt-cache/errored.tfstate")); err != nil {
		t.Errorf("the existing cache is gone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(project, "infrastructure/.terragrunt-cache")); err == nil {
		t.Error("the downloaded sources were left behind")
	}
}

func TestMissingSubmodule(t *testing.T) {
	t.Parallel()
	project, module := driftedProject(t), t.TempDir()
	shell(t, project, `
		mv infrastructure/dns "$MODULE"
		git -C "$MODULE" init --quiet
		git -C "$MODULE" add .
		git -C "$MODULE" commit --quiet --message one
		git init --quiet
		git submodule --quiet add "$MODULE" infrastructure/sub
		git submodule --quiet add "$MODULE" other
		git add .
		git commit --quiet --message one
		git submodule --quiet deinit --force --all`, "MODULE="+module)
	run, exit := runCommand(t, "drift", project)
	if exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkStatuses(t, map[string]string{"sub": "unknown", "network": "no_changes"})
	run.checkSaved(t, "drift", "incomplete", "failed")
	if got := run.read(t, "private/errors/sub.txt"); !strings.Contains(got, "git submodule update --init --recursive") {
		t.Errorf("got error text %q", got)
	}

	// The working directory can be in a missing submodule itself.
	shell(t, project, `rm -r infrastructure && ln -s other infrastructure`)
	missing := newRun(t, "drift", project)
	if exit := missing.run(t); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	if got := missing.stderr.String(); !strings.Contains(got, "infrastructure is in a submodule that isn't checked out") {
		t.Errorf("printed %q", got)
	}
}

// What isn't a unit has no place in public output.
func TestPathsArePrivate(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	shell(t, project, `ln -s nowhere infrastructure/dns/`+marker+`.auto.tfvars`)
	run, exit := runCommand(t, "drift", project)
	if exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkStatuses(t, map[string]string{"dns": "unknown", "network": "no_changes"})
	if got := run.read(t, "private/errors/dns.txt"); !strings.Contains(got, "dns/"+marker+".auto.tfvars is a link") {
		t.Errorf("got error text %q", got)
	}

	if os.Geteuid() == 0 {
		// Root can read every directory. TestScanErrorIsPrivate covers this without root.
		return
	}
	shell(t, project, `rm infrastructure/dns/`+marker+`* && mkdir -m 0 infrastructure/`+marker)
	unreadable := newRun(t, "drift", project)
	if exit := unreadable.run(t); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	unreadable.checkNothingPrivate(t)
	if !strings.Contains(unreadable.stderr.String(), "can't read every directory in infrastructure") || !strings.Contains(unreadable.read(t, "private/log.txt"), marker) {
		t.Errorf("printed %q", &unreadable.stderr)
	}
}
