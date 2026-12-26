package terragrunt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		{name: "no lock", extra: []string{"-lock=false"}, want: "-lock=false"},
		{name: "another state", extra: []string{"-state=other"}, want: "-state"},
		{name: "another state to write", extra: []string{"-state-out=other"}, want: "-state-out"},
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
	}{
		{"no backend", "", "", false},
		{"unreadable", "{", "", false},
		{"remote", `{"backend": {"type": "s3", "config": {"path": null}}}`, "", true},
		{"remote, workspace", `{"backend": {"type": "s3", "config": {}}}`, "a", true},
		{"local, no path", `{"backend": {"type": "local", "config": {"path": null}}}`, "", false},
		{"local, relative path", `{"backend": {"type": "local", "config": {"path": "state/a.tfstate"}}}`, "", false},
		{"local, relative path out of the cache", `{"backend": {"type": "local", "config": {"path": "../../../a.tfstate"}}}`, "", true},
		{"local, absolute path", `{"backend": {"type": "local", "config": {"path": "/state/a.tfstate"}}}`, "", true},
		{"local, default workspace", `{"backend": {"type": "local", "config": {"path": "/state/a.tfstate"}}}`, "default", true},
		{"local, workspace in the cache", `{"backend": {"type": "local", "config": {"path": "/state/a.tfstate"}}}`, "a", false},
		{"local, workspace elsewhere", `{"backend": {"type": "local", "config": {"workspace_dir": "/state"}}}`, "a", true},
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
			if err := checkStateLocation(dir); (err == nil) != test.kept {
				t.Errorf("got error %v, want one: %t", err, !test.kept)
			}
		})
	}
}

func TestLockHolder(t *testing.T) {
	const message = "Error: Error acquiring the state lock\n\nLock Info:\n  ID:        1\n  Path:      a\n  Operation: OperationTypeApply\n" +
		"  Who:       some one@host-1\n  Version:   1.13.2\n"
	for _, test := range []struct{ name, text, want string }{
		{"locked", message, "some one@host-1"},
		{"with borders", strings.ReplaceAll(message, "\n", "\n│ "), "some one@host-1"},
		{"something else", "Error: no\n  Who: a@b\n", ""},
	} {
		if got := lockHolder(test.text); got != test.want {
			t.Errorf("%s: got %q, want %q", test.name, got, test.want)
		}
	}
}
