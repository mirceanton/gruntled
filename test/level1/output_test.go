//go:build level1

package level1

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// marker is the sensitive value in the secrets unit. It must never be published.
const marker = "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH"

// markerProject returns a project whose readable plan contains the marker. OpenTofu shows the old output of a changed
// terraform_data in plain text, because only its input is marked sensitive. database fails too, so there is error text.
func markerProject(t *testing.T) string {
	t.Helper()
	project := appliedProject(t)
	applyScenario(t, "plan-failure", project)
	edit(t, filepath.Join(project, "infrastructure/secrets/main.tf"), `sensitive("`, `sensitive("NEW-`)
	return project
}

func TestSavedRun(t *testing.T) {
	t.Parallel()
	run := newPlan(t, markerProject(t))
	if exit := run.run(t); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkScratch(t)
	run.checkNothingPrivate(t)

	want := []string{
		"private/errors/app/api.txt", "private/errors/app/web.txt", "private/errors/database.txt", "private/errors/dns.txt",
		"private/log.txt",
		"private/plans/database.txt", "private/plans/network.txt", "private/plans/secrets.txt", "private/plans/standalone.txt",
		"run.json", "summary.json",
	}
	if got := run.files(t); !slices.Equal(got, want) {
		t.Errorf("got files %q, want %q", got, want)
	}
	for name, want := range map[string]string{
		"private/errors/database.txt": "This unit fails to plan on purpose.",
		"private/log.txt":             "This unit fails to plan on purpose.",
		"private/plans/secrets.txt":   "terraform_data.marker will be updated in-place",
	} {
		if got := run.read(t, name); !strings.Contains(got, want) {
			t.Errorf("%s doesn't contain %q:\n%s", name, want, got)
		}
	}
	// Without this the checks for the marker would prove nothing.
	if !strings.Contains(run.read(t, "private/plans/secrets.txt"), marker) {
		t.Error("the private plan doesn't contain the marker")
	}
	if got := run.status(t); got != "failed" {
		t.Errorf("status %q, want failed", got)
	}

	var summary map[string]any
	if err := json.Unmarshal([]byte(run.read(t, "summary.json")), &summary); err != nil {
		t.Fatal(err)
	}
	id := filepath.Base(run.dir(t))
	if summary["run_id"] != id || !regexp.MustCompile(`^\d{8}T\d{6}Z-plan$`).MatchString(id) {
		t.Errorf("run ID %q in %s", summary["run_id"], id)
	}
	delete(summary, "run_id")
	const noChanges = `{"create": 0, "update": 0, "replace": 0, "destroy": 0, "import": 0, "forget": 0, "move": 0, "output": 0}`
	terragrunt, tofu := toolVersions(t)
	var wantSummary map[string]any
	if err := json.Unmarshal([]byte(`{
		"schema": 1, "kind": "plan", "result": "incomplete", "risk": "high",
		"tools": {"terragrunt": "`+terragrunt+`", "opentofu": "`+tofu+`"},
		"units": [
			{"name": "app/api", "status": "blocked", "provisional": true},
			{"name": "app/web", "status": "blocked", "provisional": true},
			{"name": "database", "status": "failed", "provisional": true},
			{"name": "dns", "status": "blocked", "provisional": true},
			{"name": "network", "status": "no_changes", "provisional": false, "counts": `+noChanges+`},
			{"name": "secrets", "status": "changes", "provisional": false, "counts":
				{"create": 0, "update": 1, "replace": 0, "destroy": 0, "import": 0, "forget": 0, "move": 0, "output": 1}},
			{"name": "standalone", "status": "no_changes", "provisional": false, "counts": `+noChanges+`}
		]
	}`), &wantSummary); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(summary, wantSummary) {
		t.Errorf("got summary  %v\nwant summary %v", summary, wantSummary)
	}
}

// On a first plan database is planned with mock outputs, and Terragrunt refuses to show such a plan.
func TestSavedPlansHideSensitiveValues(t *testing.T) {
	t.Parallel()
	run := newPlan(t, newProject(t))
	run.run(t)
	for _, unit := range []string{"app/api", "app/web", "database", "network", "secrets", "standalone"} {
		if text := run.read(t, "private/plans/"+unit+".txt"); !strings.Contains(text, "Changes to Outputs:") {
			t.Errorf("%s has no readable plan: %q", unit, text)
		}
	}
	for unit, want := range map[string][]string{
		"secrets":  {"+ result      = (sensitive value)", "+ input  = (sensitive value)", "+ database_password = (sensitive value)"},
		"database": {"+ password     = (sensitive value)"},
	} {
		text := run.read(t, "private/plans/"+unit+".txt")
		for _, want := range want {
			if !strings.Contains(text, want) {
				t.Errorf("%s doesn't contain %q:\n%s", unit, want, text)
			}
		}
		if strings.Contains(text, marker) || strings.Contains(text, "mock-password") {
			t.Errorf("%s shows a sensitive value:\n%s", unit, text)
		}
	}
}

func TestWhatIsPrinted(t *testing.T) {
	t.Parallel()
	project := markerProject(t)
	for _, test := range []struct {
		name string
		// Where stdout and stderr go. Both are read back, except from /dev/null.
		stdout, stderr string
		ci             string
		args           []string
		full           bool
	}{
		{"terminal", "terminal", "pipe", "", nil, true},
		{"terminal in CI", "terminal", "pipe", "true", nil, false},
		{"terminal in CI, full output", "terminal", "pipe", "true", []string{"--output", "full"}, true},
		{"pipe", "pipe", "pipe", "", nil, false},
		{"pipe, stderr on a terminal", "pipe", "terminal", "", nil, false},
		{"pipe in CI", "pipe", "pipe", "true", nil, false},
		{"pipe, full output", "pipe", "pipe", "", []string{"--output", "full"}, true},
		{"file", "file", "file", "", nil, false},
		{"/dev/null", "/dev/null", "pipe", "", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := newPlan(t, project, test.args...)
			run.cmd.Env = append(run.cmd.Env, "CI="+test.ci)
			readStdout := redirect(t, &run.cmd.Stdout, &run.stdout, test.stdout)
			readStderr := redirect(t, &run.cmd.Stderr, &run.stderr, test.stderr)
			if exit := run.run(t); exit != 1 {
				t.Errorf("exit code %d, want 1", exit)
			}
			readStdout()
			readStderr()
			run.checkScratch(t)
			if run.stderr.Len() > 0 {
				t.Errorf("unexpected error output:\n%s", &run.stderr)
			}
			if !test.full {
				run.checkNothingPrivate(t)
			}
			if test.stdout == "/dev/null" {
				return
			}
			want := []string{"UNIT  ", "Risk: high"}
			if test.full {
				want = append(want, marker, "This unit fails to plan on purpose.", "Saved in "+run.dir(t))
			}
			for _, want := range want {
				if !strings.Contains(run.stdout.String(), want) {
					t.Errorf("%q is missing from:\n%s", want, &run.stdout)
				}
			}
		})
	}
}

// redirect sends a command's stream to a pipe, file, terminal or /dev/null. The function it returns waits until buffer
// holds everything that was written, and must be called once the command is done.
func redirect(t *testing.T, stream *io.Writer, buffer *bytes.Buffer, target string) (read func()) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	switch target {
	case "pipe":
		*stream = buffer
		return func() {}
	case "/dev/null":
		null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
		check(err)
		*stream = null
		return func() { check(null.Close()) }
	case "file":
		file, err := os.Create(filepath.Join(t.TempDir(), "output"))
		check(err)
		*stream = file
		return func() {
			data, err := os.ReadFile(file.Name())
			check(err)
			buffer.Write(data)
			check(file.Close())
		}
	case "terminal":
		screen, terminal, err := pty.Open()
		check(err)
		*stream = terminal
		done := make(chan struct{})
		go func() {
			// Linux reports the end of the output as an error.
			_, _ = io.Copy(buffer, screen)
			close(done)
		}()
		return func() {
			check(terminal.Close())
			<-done
			check(screen.Close())
		}
	default:
		t.Fatalf("unknown target %q", target)
		return nil
	}
}

// In markerProject secrets has changes, but database fails, so nobody can say that the rest only drifted.
func TestIncompleteDrift(t *testing.T) {
	t.Parallel()
	project := markerProject(t)
	for _, test := range []struct {
		name, stdout string
		full         bool
	}{
		{"terminal", "terminal", true},
		{"pipe", "pipe", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := newRun(t, "drift", project)
			read := redirect(t, &run.cmd.Stdout, &run.stdout, test.stdout)
			if exit := run.run(t); exit != 1 {
				t.Errorf("exit code %d, want 1", exit)
			}
			read()
			run.checkScratch(t)
			run.checkSaved(t, "drift", "incomplete", "failed")
			if !test.full {
				run.checkNothingPrivate(t)
			}
			output := run.stdout.String()
			for _, want := range []string{`(?m)^database +failed `, `(?m)^secrets +changes `, `(?m)^Result: incomplete\r?$`} {
				if !regexp.MustCompile(want).MatchString(output) {
					t.Errorf("%s is missing from:\n%s", want, output)
				}
			}
			for _, private := range []string{marker, "This unit fails to plan on purpose."} {
				if strings.Contains(output, private) != test.full {
					t.Errorf("printed %q: %t, want %t", private, !test.full, test.full)
				}
			}
		})
	}
}

func TestWrongArguments(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--output", "everything"}, {"--unknown"}, {"extra"}} {
		run := newPlan(t, t.TempDir(), args...)
		if exit := run.run(t); exit != 1 || !strings.Contains(run.stderr.String(), "usage: ") {
			t.Errorf("%v: exit code %d and %q", args, exit, &run.stderr)
		}
	}
}

// If Terragrunt itself fails, its message goes to the private log only.
func TestTerragruntError(t *testing.T) {
	t.Parallel()
	run := newPlan(t, appliedProject(t))
	run.cmd.Env = append(run.cmd.Env, replaceCommand(t, "terragrunt", `[ "$1" = find ]`, "echo "+marker+" >&2; exit 1"))
	if exit := run.run(t); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkScratch(t)
	run.checkNothingPrivate(t)
	if !strings.Contains(run.stderr.String(), "gruntled: terragrunt find: exit status 1") {
		t.Errorf("got %q", &run.stderr)
	}
	if got := run.files(t); !slices.Equal(got, []string{"private/log.txt", "run.json"}) || run.status(t) != "failed" {
		t.Errorf("got files %q and status %q", got, run.status(t))
	}
	if !strings.Contains(run.read(t, "private/log.txt"), marker) {
		t.Error("the private log doesn't contain the error")
	}
}

// Terragrunt plans nothing if it can't read one unit, and the report doesn't say why.
func TestSyntaxError(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, file string }{
		{"unit", "infrastructure/secrets/terragrunt.hcl"},
		{"globals.hcl", "infrastructure/globals.hcl"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			project := appliedProject(t)
			file, err := os.OpenFile(filepath.Join(project, test.file), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.WriteString("\nbroken = }} " + marker + "\n"); err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}

			summary := newPlan(t, project)
			if exit := summary.run(t); exit != 1 {
				t.Errorf("exit code %d, want 1", exit)
			}
			summary.checkScratch(t)
			summary.checkNothingPrivate(t)
			for _, output := range []string{summary.stdout.String(), summary.stderr.String()} {
				if strings.Contains(output, "Invalid expression") || strings.Contains(output, ".hcl") {
					t.Errorf("the error was published:\n%s", output)
				}
			}
			if got, want := summary.stderr.String(), summary.logPointer(t); got != want {
				t.Errorf("got %q, want %q", got, want)
			}

			full := newPlan(t, project, "--output", "full")
			if exit := full.run(t); exit != 1 {
				t.Errorf("exit code %d, want 1", exit)
			}
			full.checkScratch(t)
			for _, want := range []string{"Invalid expression", test.file, filepath.Join(full.dir(t), "private/log.txt")} {
				if !strings.Contains(full.stdout.String(), want) {
					t.Errorf("%q is missing from:\n%s", want, &full.stdout)
				}
			}
		})
	}
}

// Only the private log says where scratch is.
func TestUnusableScratch(t *testing.T) {
	t.Parallel()
	run := newPlan(t, t.TempDir())
	file := filepath.Join(run.scratch, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	run.cmd.Env = append(run.cmd.Env, "GRUNTLED_SCRATCH_DIR="+file)
	if exit := run.run(t); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	if got := run.stderr.String(); got != "gruntled: GRUNTLED_SCRATCH_DIR can't be used: not a directory (details are in the private log of run "+filepath.Base(run.dir(t))+")\n" {
		t.Errorf("got %q", got)
	}
	if got := run.files(t); !slices.Equal(got, []string{"private/log.txt", "run.json"}) || run.status(t) != "failed" {
		t.Errorf("got files %q and status %q", got, run.status(t))
	}
	if log := readFile(t, filepath.Join(run.dir(t), "private/log.txt")); !strings.Contains(log, file) {
		t.Errorf("the log doesn't name the directory:\n%s", log)
	}
}

// A plan nobody can review must not count as planned.
func TestPlanThatCannotBeShown(t *testing.T) {
	t.Parallel()
	run := newPlan(t, appliedProject(t))
	run.cmd.Env = append(run.cmd.Env, tamper(t, `echo broken >"$json/../plans/network/tfplan.tfplan"`)...)
	if exit := run.run(t); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	if !regexp.MustCompile(`network +unknown +- `).MatchString(run.stdout.String()) {
		t.Errorf("network isn't unknown:\n%s", &run.stdout)
	}
	if got := run.read(t, "private/errors/network.txt"); !strings.HasPrefix(got, "tofu show: exit status 1\n") {
		t.Errorf("got error text %q", got)
	}
}

func TestCommit(t *testing.T) {
	t.Parallel()
	project := appliedProject(t)
	git := func(args ...string) string {
		t.Helper()
		git := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "maintenance.auto=false"}, args...)...)
		git.Dir = project
		output, err := git.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	// Nothing is ignored here, so the second plan would find any file that the first one left behind.
	if err := os.Remove(filepath.Join(project, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	git("init")
	git("add", ".")
	git("commit", "--message", "test")
	head := git("rev-parse", "HEAD")[:7]
	// A mounted repo usually belongs to another user.
	if err := os.Chown(project, 12345, 12345); err != nil {
		t.Fatal(err)
	}

	for i, want := range []string{head, head, ""} {
		if i == 2 {
			if err := os.WriteFile(filepath.Join(project, "uncommitted"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		run := newPlan(t, project)
		run.run(t)
		for _, file := range []string{"run.json", "summary.json"} {
			var saved struct{ Commit string }
			if err := json.Unmarshal([]byte(run.read(t, file)), &saved); err != nil {
				t.Fatal(err)
			}
			if saved.Commit != want {
				t.Errorf("plan %d: %s has commit %q, want %q", i+1, file, saved.Commit, want)
			}
		}
	}
}

func TestInterrupted(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		signal syscall.Signal
	}{
		{"Ctrl-C", syscall.SIGINT},
		{"docker stop", syscall.SIGTERM},
		{"closed terminal", syscall.SIGHUP},
		// By default Go exits with 2 after this one, which would mean drift.
		{"Ctrl-\\", syscall.SIGQUIT},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			project := appliedProject(t)
			// Keeps database planning for as long as the test needs.
			edit(t, filepath.Join(project, "infrastructure/database/terragrunt.hcl"), "inputs = {", `terraform {
  before_hook "slow" {
    commands = ["plan"]
    execute  = ["sleep", "60"]
  }
}

inputs = {`)
			run := newPlan(t, project)
			interrupt(t, run, test.signal, "json/secrets/tfplan.json")
		})
	}
}

// Reading the results takes several more commands, and the plan files exist until the last one is done.
func TestInterruptedWhileReadingResults(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, tool, when string }{
		{"find", "terragrunt", `[ "$1" = find ]`},
		// Terragrunt also runs tofu show, but with -json.
		{"show", "tofu", `[ "$2 $3" = "show -no-color" ]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			run := newPlan(t, appliedProject(t))
			run.cmd.Env = append(run.cmd.Env, replaceCommand(t, test.tool, test.when, "touch $(echo "+run.scratch+"/*/json)/started; exec sleep 600"))
			interrupt(t, run, syscall.SIGTERM, "json/started")
		})
	}
}

// Something that ignores the interrupt must be gone before the files are deleted, or it could write new ones.
func TestInterruptedWhileIgnoringSignals(t *testing.T) {
	t.Parallel()
	run := newPlan(t, appliedProject(t))
	run.cmd.Env = append(run.cmd.Env, tamper(t, `
		trap '' INT TERM HUP
		(while :; do mkdir -p "$json/late"; echo x >"$json/late/tfplan.json"; done) &
		while :; do sleep 1; done
	`)...)
	interrupt(t, run, syscall.SIGTERM, "json/late/tfplan.json")
	time.Sleep(200 * time.Millisecond)
	run.checkScratch(t)
}

// interrupt starts a plan, sends it a signal twice once file is in its scratch directory, and checks what is left.
func interrupt(t *testing.T, run *planRun, signal syscall.Signal, file string) {
	t.Helper()
	run.start(t)
	for deadline := time.Now().Add(patience); ; time.Sleep(20 * time.Millisecond) {
		if found, _ := filepath.Glob(filepath.Join(run.scratch, "*", file)); len(found) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s didn't appear", file)
		}
	}
	if got := run.status(t); got != "running" {
		t.Errorf("status %q before the interrupt, want running", got)
	}

	start := time.Now()
	for range 2 {
		if err := run.cmd.Process.Signal(signal); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = run.cmd.Wait()
	// Docker kills a container after 10 seconds.
	if took := time.Since(start); took > 9*time.Second {
		t.Errorf("it took %v to stop", took)
	}
	if exit := run.cmd.ProcessState.ExitCode(); exit != 1 {
		t.Errorf("exit code %d, want 1", exit)
	}
	run.checkScratch(t)
	if run.stdout.Len() > 0 || run.stderr.String() != "gruntled: interrupted\n" {
		t.Errorf("printed %q and %q", &run.stdout, &run.stderr)
	}
	if got := run.files(t); !slices.Equal(got, []string{"private/log.txt", "run.json"}) || run.status(t) != "interrupted" {
		t.Errorf("got files %q and status %q", got, run.status(t))
	}
}

func TestDefaultDirectories(t *testing.T) {
	t.Parallel()
	home, state := t.TempDir(), t.TempDir()
	project := appliedProject(t)
	for _, test := range []struct {
		name    string
		env     []string
		results string
	}{
		{"image", nil, "/data/results"},
		{"XDG_STATE_HOME", []string{"GRUNTLED_RESULTS_DIR=", "XDG_STATE_HOME=" + state}, state + "/gruntled"},
		{"home", []string{"GRUNTLED_RESULTS_DIR=", "XDG_STATE_HOME=", "HOME=" + home}, home + "/.local/state/gruntled"},
	} {
		run := newPlan(t, project)
		run.cmd.Env = append(os.Environ(), test.env...)
		if exit := run.run(t); exit != 0 {
			t.Fatalf("%s: exit code %d\n%s", test.name, exit, &run.stderr)
		}
		run.results, run.scratch = test.results, "/scratch"
		run.checkScratch(t)
		if got := run.status(t); got != "succeeded" {
			t.Errorf("%s: status %q, want succeeded", test.name, got)
		}
	}
}

// replaceCommand returns the PATH on which a tool runs commands instead of itself when a shell condition holds.
func replaceCommand(t *testing.T, tool, when, commands string) string {
	t.Helper()
	real, err := exec.LookPath(tool)
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nif " + when + "; then " + commands + "; fi\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, tool), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return "PATH=" + bin + ":" + os.Getenv("PATH")
}

// edit replaces the first old in a file.
func edit(t *testing.T, path, old, new string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(data), old, new, 1)
	if edited == string(data) {
		t.Fatalf("%s doesn't contain %q", path, old)
	}
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
}
