package terragrunt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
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
		{"locked by nobody knows whom", "Error: Error acquiring the state lock\n", &Lock{}},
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
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var log bytes.Buffer
			done := make(chan struct{})
			go func() { waitForApplies(ctx, running, scratch, &log); close(done) }()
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
	applied, err := ApplyAll(t.Context(), t.TempDir(), nil, scratch, nil, []Unit{{Name: "a"}}, log)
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
// deleted. The downloads of other runs aren't its business.
func TestFindUnsavedState(t *testing.T) {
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
	files, err := findUnsavedState(link, filepath.Join(link, downloads))
	if err == nil && os.Getuid() != 0 {
		t.Error("got no error about the directory that can't be read")
	}
	for _, name := range []string{"b", downloads} {
		if want := filepath.Join(realPath(dir), name, unsavedState); !slices.Contains(files, want) {
			t.Errorf("%s is missing from %q", want, files)
		}
	}
	if slices.ContainsFunc(files, func(file string) bool { return strings.Contains(file, "gruntled-apply-2") }) {
		t.Errorf("got a file of another run: %q", files)
	}
}
