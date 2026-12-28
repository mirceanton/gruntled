package terragrunt

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/disk"
)

func TestCheckApplyArguments(t *testing.T) {
	for _, test := range []struct {
		name string
		// Extra arguments from the unit, TF_CLI_ARGS and TF_CLI_ARGS_apply.
		extra          []string
		all, applyOnly string
		// What the error must mention if the apply must not start.
		want string
	}{
		{name: "none"},
		{name: "harmless", extra: []string{"-parallelism=3", "-var-file=a.tfvars", "-var", "target=-target=a", "-suppress-forget-errors"},
			all: "-no-color", applyOnly: "-lock-timeout=1h -backup=-"},
		{name: "target", extra: []string{"-target=a.b"}, want: "-target"},
		{name: "exclude in TF_CLI_ARGS", all: "-exclude=a.b", want: "-exclude"},
		{name: "target in TF_CLI_ARGS_apply", applyOnly: "-target a.b", want: "-target"},
		{name: "no refresh", extra: []string{"-refresh=false"}, want: "-refresh=false"},
		{name: "refresh only", extra: []string{"-refresh-only"}, want: "-refresh-only"},
		{name: "destroy", extra: []string{"-destroy"}, want: "-destroy"},
		{name: "no lock", extra: []string{"-lock=false"}, want: "another apply could run at the same time, because of the argument -lock=false"},
		{name: "another state", extra: []string{"-state=other"}, want: "-state"},
		{name: "another state to write", extra: []string{"-state-out=other"}, want: "the next apply wouldn't find the state, because of the argument -state-out"},
		{name: "saved plan", extra: []string{"saved.tfplan"}, want: "saved plan"},
		{name: "saved plan in a variable", applyOnly: "saved.tfplan", want: "saved plan"},
		{name: "argument of plan only", extra: []string{"-out=a"}, want: "out"},
		{name: "unrecognised flag", extra: []string{"-brand-new"}, want: "brand-new"},
		{name: "unreadable variable", all: `-var "a`, want: "TF_CLI_ARGS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TF_CLI_ARGS", test.all)
			t.Setenv("TF_CLI_ARGS_apply", test.applyOnly)
			// These belong to another command.
			t.Setenv("TF_CLI_ARGS_plan", "-target=a.b")
			err := checkApplyArguments(nil, append(test.extra, "-auto-approve", "-input=false", "-lock-timeout=5m"))
			if test.want == "" {
				if err != nil {
					t.Errorf("got error %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("got error %v, want one about %s", err, test.want)
			}
		})
	}
}

// The directory that a unit is applied in can be deleted afterwards, so state must not be there.
func TestCheckStateLocation(t *testing.T) {
	for _, test := range []struct {
		name, backend, workspace string
		kept                     bool
		// selected is what tofu workspace select left behind.
		selected string
	}{
		{"no backend", "", "", false, ""},
		{"unreadable", "{", "", false, ""},
		{"remote", `{"backend": {"type": "s3", "config": {"path": null}}}`, "", true, ""},
		{"remote, workspace", `{"backend": {"type": "s3", "config": {}}}`, "a", true, ""},
		{"local, no path", `{"backend": {"type": "local", "config": {"path": null}}}`, "", false, ""},
		{"local, relative path", `{"backend": {"type": "local", "config": {"path": "state/a.tfstate"}}}`, "", false, ""},
		{"local, relative path out of the cache", `{"backend": {"type": "local", "config": {"path": "../../../a.tfstate"}}}`, "", true, ""},
		{"local, absolute path", `{"backend": {"type": "local", "config": {"path": "/state/a.tfstate"}}}`, "", true, ""},
		{"local, default workspace", `{"backend": {"type": "local", "config": {"path": "/state/a.tfstate"}}}`, "default", true, ""},
		{"local, workspace in the cache", `{"backend": {"type": "local", "config": {"path": "/state/a.tfstate"}}}`, "a", false, ""},
		{"local, workspace elsewhere", `{"backend": {"type": "local", "config": {"workspace_dir": "/state"}}}`, "a", true, ""},
		{"local, selected workspace in the cache", `{"backend": {"type": "local", "config": {"path": "/state/a.tfstate"}}}`, "", false, "a"},
		{"local, selected workspace elsewhere", `{"backend": {"type": "local", "config": {"path": "a", "workspace_dir": "/state"}}}`, "", true, "a\n"},
		{"local, selected default workspace", `{"backend": {"type": "local", "config": {"path": "/state/a.tfstate"}}}`, "", true, "default"},
		{"local, variable over selection", `{"backend": {"type": "local", "config": {"path": "/state/a.tfstate"}}}`, "default", true, "a"},
		{"remote, selected workspace", `{"backend": {"type": "s3", "config": {}}}`, "", true, "a"},
		{"memory", `{"backend": {"type": "inmem", "config": {}}}`, "", false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("TF_DATA_DIR", "")
			t.Setenv("TF_WORKSPACE", test.workspace)
			dir := filepath.Join(t.TempDir(), cacheDir, "gruntled-1", "unit")
			if err := os.MkdirAll(filepath.Join(dir, ".terraform"), 0o700); err != nil {
				t.Fatal(err)
			}
			if test.backend != "" {
				if err := os.WriteFile(filepath.Join(dir, ".terraform/terraform.tfstate"), []byte(test.backend), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.selected != "" {
				if err := os.WriteFile(filepath.Join(dir, ".terraform/environment"), []byte(test.selected), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := checkStateLocation(dir); (err == nil) != test.kept {
				t.Errorf("got error %v, want one: %t", err, !test.kept)
			}
		})
	}
}

func TestFindLock(t *testing.T) {
	const message = "Error: Error acquiring the state lock\n\nLock Info:\n  ID:        1\n  Path:      a\n  Operation: OperationTypeApply\n" +
		"  Who:       some one@host-1\n  Version:   1.13.2\n"
	for _, test := range []struct {
		name, text string
		want       *Lock
	}{
		{"locked", message, &Lock{"some one@host-1"}},
		{"with borders", strings.ReplaceAll(message, "\n", "\n│ "), &Lock{"some one@host-1"}},
		{"something else", "Error: no\n  Who: a@b\n", nil},
		{"access denied", "Error: Error acquiring the state lock\n\nError message: AccessDenied: no\n", nil},
		{"no holder", strings.Replace(message, "some one@host-1", "", 1), nil},
	} {
		if got := findLock(test.text); (got == nil) != (test.want == nil) || got != nil && *got != *test.want {
			t.Errorf("%s: got %v, want %v", test.name, got, test.want)
		}
	}
}

// The path looks fine, but the state would be deleted anyway.
func TestStateBehindLink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), cacheDir)
	link := filepath.Join(t.TempDir(), "link")
	if err := errors.Join(os.MkdirAll(filepath.Join(dir, ".terraform"), 0o700), os.Symlink(dir, link)); err != nil {
		t.Fatal(err)
	}
	backend := `{"backend": {"type": "local", "config": {"path": "` + link + `/new/a.tfstate"}}}`
	if err := os.WriteFile(filepath.Join(dir, ".terraform/terraform.tfstate"), []byte(backend), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkStateLocation(dir); err == nil {
		t.Error("got no error")
	}
}

// Returning too early would interrupt Terragrunt, which then kills OpenTofu before it has saved its state.
func TestWaitForAppliesKeepsTrying(t *testing.T) {
	for _, test := range []struct {
		name string
		// fail makes something fail until the function that it returns is called.
		fail func(t *testing.T, scratch string) (repair func())
		want string
	}{
		{"permit can't be deleted", func(t *testing.T, scratch string) func() {
			// A directory that isn't empty can't be deleted, even by root.
			permit := filepath.Join(scratch, permitFile)
			if err := os.MkdirAll(filepath.Join(permit, "a"), 0o700); err != nil {
				t.Fatal(err)
			}
			return func() { _ = os.RemoveAll(filepath.Join(permit, "a")) }
		}, "stop the applies"},
		{"no locks", func(t *testing.T, _ string) func() {
			var works atomic.Bool
			flock = func(fd, how int) error {
				if works.Load() {
					return syscall.Flock(fd, how)
				}
				return syscall.ENOLCK
			}
			t.Cleanup(func() { flock = syscall.Flock })
			return func() { works.Store(true) }
		}, "tell whether the applies have ended"},
	} {
		t.Run(test.name, func(t *testing.T) {
			scratch := t.TempDir()
			running, err := os.Create(filepath.Join(scratch, runningFile))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = running.Close() }()
			repair := test.fail(t, scratch)
			var log bytes.Buffer
			done := make(chan struct{})
			go func() { waitForApplies(running, scratch, &log); close(done) }()
			select {
			case <-done:
				t.Error("it returned although it couldn't know that nothing is being applied")
			case <-time.After(500 * time.Millisecond):
			}
			repair()
			<-done
			if got := log.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, test.want) {
				t.Errorf("got log %q, want one line about %q", got, test.want)
			}
			if _, err := os.Stat(filepath.Join(scratch, permitFile)); err == nil {
				t.Error("applies can still start")
			}
		})
	}
}

// Errors are printed in public CI, so they must not name files. The private log does.
func TestApplyErrorsArePrivate(t *testing.T) {
	scratch := filepath.Join(t.TempDir(), "private-scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "apply"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	applied, err := ApplyAll(t.Context(), t.TempDir(), nil, scratch, Blocks{State: t.TempDir()}, nil, []Unit{{Name: "a"}}, log)
	if err == nil || strings.Contains(err.Error(), "private-scratch") || applied.Started {
		t.Errorf("got error %v and %+v", err, applied)
	}
	if text, _ := os.ReadFile(log.Name()); !strings.Contains(string(text), scratch) {
		t.Errorf("the log doesn't say what happened: %q", text)
	}
}

func TestMayUseMocks(t *testing.T) {
	for _, test := range []struct {
		block string
		want  bool
	}{
		{`{}`, false},
		{`{"mock_outputs": {}}`, false},
		{`{"mock_outputs": {"a": 1}}`, true},
		{`{"mock_outputs": {"a": 1}, "mock_outputs_allowed_terraform_commands": []}`, true},
		{`{"mock_outputs": {"a": 1}, "mock_outputs_allowed_terraform_commands": ["plan", "apply"]}`, true},
		{`{"mock_outputs": {"a": 1}, "mock_outputs_allowed_terraform_commands": ["plan"]}`, false},
		{`{"mock_outputs": {"a": 1}, "mock_outputs_allowed_terraform_commands": "${local.commands}"}`, true},
		{`{"mock_outputs": {"a": 1}, "mock_outputs_allowed_terraform_commands": ["plan"], "skip": true}`, false},
		{`{"mock_outputs": {"a": 1}, "mock_outputs_allowed_terraform_commands": ["plan"], "enabled": false}`, true},
	} {
		var block dependencyBlock
		if err := json.Unmarshal([]byte(test.block), &block); err != nil {
			t.Fatal(err)
		}
		if got := block.mayUseMocks(); got != test.want {
			t.Errorf("%s: got %t", test.block, got)
		}
	}
}

// The search must not end at a link or at a directory that can't be read, because it would miss state that is about to be
// deleted. The downloads of other runs count too, because gruntled could have been killed right after them.
func TestUnsavedState(t *testing.T) {
	dir := t.TempDir()
	unreadable := filepath.Join(dir, "a")
	downloads := filepath.Join(cacheDir, "gruntled-apply-1")
	for _, name := range []string{"a", "b", downloads, filepath.Join(cacheDir, "gruntled-apply-2")} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, unsavedState), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := errors.Join(os.Symlink(dir, link), os.Chmod(unreadable, 0)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o700) })
	files, err := UnsavedState(link)
	if err == nil && os.Getuid() != 0 {
		t.Error("got no error about the directory that can't be read")
	}
	for _, name := range []string{"b", downloads, filepath.Join(cacheDir, "gruntled-apply-2")} {
		if want := filepath.Join(realPath(dir), name, unsavedState); !slices.Contains(files, want) {
			t.Errorf("%s is missing from %q", want, files)
		}
	}
	if _, err := UnsavedState(filepath.Join(dir, "missing")); err == nil {
		t.Error("got no error about a missing directory")
	}
}

// Terragrunt's cache can be a link to another volume. The state in it counts, and the link isn't gruntled's to delete.
func TestLinkedCache(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	link := filepath.Join(dir, cacheDir)
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	// This must not go on forever.
	if err := os.Symlink(dir, filepath.Join(elsewhere, cacheDir)); err != nil {
		t.Fatal(err)
	}
	downloads, err := createDownloadDir(dir, "gruntled-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(downloads, unsavedState), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if files, err := UnsavedState(dir); err != nil || len(files) != 1 {
		t.Errorf("got files %q and error %v, want one", files, err)
	}
	if err := errors.Join(removeDownloadDir(downloads), os.Remove(filepath.Join(elsewhere, cacheDir))); err != nil {
		t.Error(err)
	}
	if downloads, err = createDownloadDir(dir, "gruntled-"); err != nil {
		t.Fatal(err)
	}
	if err := removeDownloadDir(downloads); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("the link is gone: %v", err)
	}
}

// On a full disk, OpenTofu leaves an empty file or a part of one behind, and prints the state.
func TestWhereStateIs(t *testing.T) {
	file := filepath.Join(t.TempDir(), unsavedState)
	for text, inFile := range map[string]bool{
		`{"version": 4, "serial": 1}`: true, `{"encrypted_data": "abc"}`: true,
		"": false, "{}": false, `{"version": 4, "ser`: false,
	} {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := whereStateIs(file); !strings.Contains(got, file) || strings.Contains(got, "in the log") == inFile {
			t.Errorf("%q: got %q", text, got)
		}
	}
}

// These are the last checks before OpenTofu changes anything.
func TestMayStart(t *testing.T) {
	free := disk.Free
	t.Cleanup(func() { disk.Free = free })
	disk.Free = func(string) (uint64, error) { return disk.ForApply, nil }
	never := func() bool { return false }
	unit := block.Block{RunID: "b", Unit: "dns", Dir: "/repo"}
	setUp := func(t *testing.T) applyContext {
		return applyContext{Dir: t.TempDir(), Blocks: Blocks{State: t.TempDir(), RunID: "b"}}
	}
	check := func(t *testing.T, project applyContext, about block.Block, want string) {
		t.Helper()
		if err := mayStart(project, about, t.TempDir(), never); want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("got error %v, want %q", err, want)
		}
	}

	t.Run("nothing in the way", func(t *testing.T) { check(t, setUp(t), unit, "") })
	t.Run("blocked", func(t *testing.T) {
		project := setUp(t)
		if err := block.Add(project.Blocks.State, block.Block{Dir: "/repo"}); err != nil {
			t.Fatal(err)
		}
		check(t, project, unit, "may not have saved its state")
	})
	t.Run("unsaved state", func(t *testing.T) {
		project := setUp(t)
		if err := os.WriteFile(filepath.Join(project.Dir, unsavedState), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		check(t, project, unit, "couldn't save its state")
	})
	t.Run("too little space", func(t *testing.T) {
		disk.Free = func(string) (uint64, error) { return disk.ForApply - 1, nil }
		defer func() { disk.Free = func(string) (uint64, error) { return disk.ForApply, nil } }()
		check(t, setUp(t), unit, "too little space")
	})
	for _, saved := range []bool{true, false} {
		t.Run("the same unit in another run, saved: "+strconv.FormatBool(saved), func(t *testing.T) {
			project := setUp(t)
			other, err := block.Prepare(project.Blocks.State, block.Block{RunID: "a", Unit: "dns", Dir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			if err := other.Start(); err != nil {
				t.Fatal(err)
			}
			// Another unit can't have the same state.
			check(t, project, block.Block{Unit: "network"}, "")
			if err := mayStart(project, unit, t.TempDir(), func() bool { return true }); err == nil {
				t.Error("it didn't wait")
			}
			finished := make(chan error, 1)
			time.AfterFunc(50*time.Millisecond, func() { finished <- other.Finish(saved, false) })
			want := "may not have saved its state"
			if saved {
				want = ""
			}
			check(t, project, unit, want)
			if err := <-finished; err != nil {
				t.Error(err)
			}
		})
	}
}

// An apply's error can be about its state's lock, and at the same time gruntled can have something to say about the unit.
func TestApplyErrorTexts(t *testing.T) {
	const holder = "Error: Error acquiring the state lock\n\nLock Info:\n  Who:       a@b\n"
	const denied = "Error: Error acquiring the state lock\n\nError message: AccessDenied: no\n"
	units := applyResults([]foundUnit{
		{name: "denied", path: "denied", report: reportEntry{Name: "denied", Result: Failed, Cause: denied}},
		{name: "problem", path: "problem", problem: "a problem with the unit", report: reportEntry{Name: "problem", Result: Failed, Cause: holder}},
	}, nil, t.TempDir())
	if got := units[0]; got.Lock != nil || !strings.Contains(got.ErrorText, "The state couldn't be locked") ||
		strings.Contains(got.ErrorText, "locked by") || !strings.Contains(got.ErrorText, "AccessDenied") {
		t.Errorf("got lock %v and error %q", got.Lock, got.ErrorText)
	}
	if got := units[1]; got.Lock == nil || got.Applied != "" || !strings.Contains(got.ErrorText, "a problem with the unit\n") ||
		!strings.Contains(got.ErrorText, "The state is locked by a@b") {
		t.Errorf("got lock %v, result %q and error %q", got.Lock, got.Applied, got.ErrorText)
	}
}

// Only what was written as a success is one. Anything else, such as an empty file on a full disk, isn't.
func TestRecord(t *testing.T) {
	file := filepath.Join(t.TempDir(), "record")
	check := func(when, want string) {
		t.Helper()
		if err := readRecord(file, "missing"); err == nil && want != "" || err != nil && err.Error() != want {
			t.Errorf("%s: got %v, want %q", when, err, want)
		}
	}
	check("no file", "missing")
	for _, text := range []string{"", "o", "ok\n"} {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := readRecord(file, "missing"); err == nil {
			t.Errorf("%q counts as a success", text)
		}
	}
	if err := saveRecord(file, errors.New("a problem")); err != nil {
		t.Fatal(err)
	}
	check("problem", "a problem")
	// A failure to write must leave the old record alone.
	if err := os.Mkdir(file+newSuffix, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveRecord(file, nil); err == nil {
		t.Error("got no error")
	}
	check("failed write", "a problem")
	if err := os.Remove(file + newSuffix); err != nil {
		t.Fatal(err)
	}
	if err := saveRecord(file, nil); err != nil {
		t.Fatal(err)
	}
	check("success", "")
}

// If Terragrunt dies, a stand-in that it has just started may not have locked anything yet. It must not start OpenTofu once
// gruntled has stopped waiting.
func TestNoApplyAfterTerragrunt(t *testing.T) {
	scratch := t.TempDir()
	started, err := runApplies(t.Context(), exec.Command("sh", "-c", "kill -9 $$"), scratch, io.Discard)
	if !started || err == nil {
		t.Fatalf("got started %t and error %v", started, err)
	}
	if err := runApply(scratch, "/bin/false", nil); err == nil || !strings.Contains(err.Error(), "starts no more applies") {
		t.Errorf("got error %v", err)
	}
}

// The copies need space too, so a plan can still work with an environment that is too large for an apply.
func TestApplyWithLargeEnvironment(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "terragrunt"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	log, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	// Linux limits each variable and macOS all of them together.
	env := []string{"PATH=" + bin}
	for _, name := range []string{"A", "B", "C", "D", "E"} {
		env = append(env, name+"="+strings.Repeat("x", 131_060))
	}
	applied, err := ApplyAll(t.Context(), t.TempDir(), env, t.TempDir(), Blocks{State: t.TempDir()}, nil, []Unit{{Name: "a"}}, log)
	if applied.Started || err == nil || !strings.Contains(err.Error(), "the environment is too large") {
		t.Errorf("got %+v and error %v", applied, err)
	}
}

// Whatever isn't known to be fine counts as a state that may be lost.
func TestSavedState(t *testing.T) {
	free := disk.Free
	t.Cleanup(func() { disk.Free = free })
	for _, test := range []struct {
		name, script string
		full, want   bool
	}{
		{"success", "exit 0", true, true},
		{"failure", "echo 'Error: a resource failed'; exit 1", false, true},
		{"failure on a full disk", "exit 1", true, false},
		{"state not saved", "echo 'Error: Failed to save state'; exit 1", false, false},
		{"state not saved, JSON", `echo '{"@message":"Error: Failed to persist state to backend"}'; exit 1`, false, false},
		{"interrupted twice", "echo 'Two interrupts received. Exiting immediately.'; exit 1", false, false},
		{"crash", "exit 11", false, false},
		{"killed", "kill -9 $$", false, false},
	} {
		disk.Free = func(string) (uint64, error) {
			if test.full {
				return 0, nil
			}
			return disk.Low, nil
		}
		file := filepath.Join(t.TempDir(), "output")
		cmd := exec.Command("sh", "-c", test.script)
		text, _ := cmd.Output()
		if err := os.WriteFile(file, text, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := savedState(cmd.ProcessState, filepath.Dir(file), file); got != test.want {
			t.Errorf("%s: got %t", test.name, got)
		}
	}
	if savedState(func() *os.ProcessState { cmd := exec.Command("false"); _ = cmd.Run(); return cmd.ProcessState }(), t.TempDir(), "missing") {
		t.Error("it believes output that it can't read")
	}
}

// Two applies of a unit wait for each other only if both backends lock the state. Otherwise the second plan could be outdated.
func TestUnitOfAnotherRun(t *testing.T) {
	for config, locks := range map[string]bool{
		`{"type": "s3", "config": {"use_lockfile": true, "dynamodb_table": null}}`:  true,
		`{"type": "s3", "config": {"use_lockfile": null, "dynamodb_table": "a"}}`:   true,
		`{"type": "s3", "config": {"use_lockfile": null, "dynamodb_table": null}}`:  false,
		`{"type": "s3", "config": {"use_lockfile": false, "dynamodb_table": null}}`: false,
		`{"type": "local", "config": {}}`:                                           true,
		`{"type": "http", "config": {}}`:                                            false,
		`{}`:                                                                        false,
	} {
		dir, state := t.TempDir(), t.TempDir()
		if err := errors.Join(os.Mkdir(filepath.Join(dir, ".terraform"), 0o700), os.Mkdir(filepath.Join(state, "blocked"), 0o700),
			os.WriteFile(filepath.Join(dir, ".terraform", "terraform.tfstate"), []byte(`{"backend": `+config+`}`), 0o600)); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		first, err := lockUnit(state, "dns")
		if err != nil {
			t.Fatal(err)
		}
		second, err := lockUnit(state, "dns")
		if locks && err != nil || !locks && (err == nil || !strings.Contains(err.Error(), "another run is applying the same unit")) {
			t.Errorf("%s: got error %v", config, err)
		}
		_ = second.Close()
		_ = first.Close()
	}
}

func TestOutputThatCannotBeRead(t *testing.T) {
	if asks, err := asksForApproval(filepath.Join(t.TempDir(), "missing")); asks || err == nil {
		t.Errorf("got %t and error %v", asks, err)
	}
}

func TestMostAtOnce(t *testing.T) {
	free := disk.Free
	t.Cleanup(func() { disk.Free = free })
	state := filepath.Join(t.TempDir(), "not", "there")
	for _, test := range []struct {
		free   uint64
		wanted string
		want   int
	}{
		// Each unit takes 9 MiB, and 16 MiB must be left.
		{17 << 20, "", 1}, {25 << 20, "", 1}, {33 << 20, "", 1}, {34 << 20, "", 2}, {60 << 20, "", 4}, {61 << 20, "", 0},
		{34 << 20, "1", 0}, {34 << 20, "2", 0}, {34 << 20, "3", 2}, {34 << 20, "many", 2},
	} {
		disk.Free = func(string) (uint64, error) { return test.free, nil }
		if got := mostAtOnce(state, []string{"TG_PARALLELISM=" + test.wanted}, 5); got != test.want {
			t.Errorf("%d MiB free, %q wanted: got %d, want %d", test.free>>20, test.wanted, got, test.want)
		}
	}
}

func TestOnlyLackedSpace(t *testing.T) {
	for _, test := range []struct {
		name string
		// failed holds what the stand-in recorded about each unit that failed.
		failed []error
		want   bool
	}{
		{"nothing failed", nil, false},
		{"no space", []error{errNoSpace, errNoSpace}, true},
		{"another problem too", []error{errNoSpace, errors.New("OpenTofu's apply failed")}, false},
	} {
		applies := t.TempDir()
		found := []foundUnit{{name: "good", path: "good", report: reportEntry{Name: "good"}}, {name: "waits", path: "waits", report: reportEntry{Name: "waits"}}}
		units := []Unit{{Name: "good", Applied: Succeeded}, {Name: "waits", Applied: "early exit"}}
		for i, problem := range test.failed {
			name := strconv.Itoa(i)
			if err := os.Mkdir(filepath.Join(applies, name), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := saveRecord(filepath.Join(applies, name, planFile)+recordSuffix, problem); err != nil {
				t.Fatal(err)
			}
			found = append(found, foundUnit{name: name, path: name, report: reportEntry{Name: name}})
			units = append(units, Unit{Name: name, Applied: Failed})
		}
		if got := onlyLackedSpace(found, units, applies); got != test.want {
			t.Errorf("%s: got %t", test.name, got)
		}
	}
}
