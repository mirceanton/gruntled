package terragrunt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHidesChanges(t *testing.T) {
	for _, test := range []struct {
		name, file, text string
		hides            bool
	}{
		{"a unit", "dns/terragrunt.hcl", `terraform { source = "../modules/dns" }`, false},
		{"a hook", "dns/terragrunt.hcl", `terraform { after_hook "x" { commands = ["apply"] } }`, true},
		{"a hook before", "root.hcl", "terraform {\n before_hook \"x\" {}\n}", true},
		{"a hook for errors", "root.hcl", `error_hook "x" {}`, true},
		{"a command", "region.hcl", `locals { x = run_cmd("./x.sh") }`, true},
		{"in a file that anything can include", "common.txt", `run_cmd("x")`, true},
		{"in JSON", "dns/terragrunt.hcl.json", `{"terraform": {"after_hook": {}}}`, true},
		{"written in another way", "dns/terragrunt.hcl.json", `{"terraform": {"after\\u005fhook": {}}}`, true},
		{"a normal escape", "dns/plan.json", `{"a": "\\u003c"}`, false},
		{"across two pieces", "large.hcl", strings.Repeat(" ", 1<<20-5) + "after_hook", true},
		{"a large file", "large.hcl", strings.Repeat(" ", 3<<20), false},
		{"documentation", "docs/README.md", "after_hook", false},
		{"git's files", ".git/config", "after_hook", false},
		{"a stack in the repo", "terragrunt.stack.hcl", "unit \"dns\" {\n  source = \"./standalone\"\n  path = \"dns\"\n}", false},
		{"a stack by its root", "terragrunt.stack.hcl", "unit \"dns\" {\n  source = \"${get_repo_root()}/standalone\"\n}", false},
		{"a stack that is downloaded", "terragrunt.stack.hcl", "unit \"dns\" {\n  source = \"git::https://example.invalid/units.git//dns\"\n}", true},
		{"a stack with a comment", "terragrunt.stack.hcl", "unit \"dns\" {\n  source /* here */ = \"./standalone\"\n}", true},
		{"a stack that leaves the repo", "terragrunt.stack.hcl", "unit \"dns\" {\n  source = \"../outside\"\n}", true},
		{"a stack that isn't in the repo", "terragrunt.stack.hcl", "unit \"dns\" {\n  source = \"./gone\"\n}", true},
		{"a stack of an absolute path", "terragrunt.stack.hcl", "unit \"dns\" {\n  source = \"/units/dns\"\n}", true},
		{"a stack that uses git's files", "terragrunt.stack.hcl", "unit \"dns\" {\n  source = \"./.git/units\"\n}", true},
		{"a stack in a stack", "terragrunt.stack.hcl", "stack \"dns\" {\n  source = \"./standalone\"\n}", true},
		{"a stack that includes something", "terragrunt.stack.hcl", "include \"x\" {\n  path = \"../../units.hcl\"\n}", true},
		{"a unit in one line", "terragrunt.stack.hcl", "unit \"dns\" { source = \"./standalone\" }", true},
		{"a file that a stack includes", "units.hcl", "unit \"dns\" {\n  source = \"git::https://example.invalid/units.git\"\n}", true},
		{"a label without quotes", "units.hcl", "unit dns {\n}", true},
		{"a comment before the label", "units.hcl", "unit /* x */ \"dns\" {\n}", true},
		{"a quote in the label", "units.hcl", "unit \"d\\\"ns\" {\n}", true},
		{"what Terragrunt adds to a stack", "terragrunt.autoinclude.stack.hcl", "stack \"dns\" {\n}", true},
		{"a stack in JSON", "units.json", `{"unit": {"dns": {}}}`, true},
		{"the word in other files", "dashboard.json", `{"unit": "ms", "title": "the stack"}`, false},
		{"a variable of that name", "main.tf", "variable \"unit\" {\n  description = \"the unit\"\n}", false},
		{"a stack from anywhere", "terragrunt.stack.hcl", "unit \"dns\" {\n  source = local.source\n}", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "repo")
			file := filepath.Join(dir, test.file)
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, unit := range []string{"standalone", ".git/units", "../outside"} {
				if err := os.MkdirAll(filepath.Join(dir, unit), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(file, []byte(strings.ReplaceAll(test.text, `\\u`, `\u`)), 0o600); err != nil {
				t.Fatal(err)
			}
			if hides, err := HidesChanges(dir); err != nil || hides != test.hides {
				t.Errorf("got %t, %v", hides, err)
			}
		})
	}
	t.Run("links", func(t *testing.T) {
		dir := t.TempDir()
		for _, link := range []struct {
			target string
			hides  bool
		}{{"gone", false}, {"inside", false}, {t.TempDir(), true}} {
			if err := os.WriteFile(filepath.Join(dir, "inside"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(dir, "link")
			_ = os.Remove(name)
			if err := os.Symlink(link.target, name); err != nil {
				t.Fatal(err)
			}
			if hides, err := HidesChanges(dir); err != nil || hides != link.hides {
				t.Errorf("%s: got %t, %v", link.target, hides, err)
			}
		}
	})
	t.Run("a file that can't be read", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root can read everything")
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "terragrunt.hcl"), nil, 0o000); err != nil {
			t.Fatal(err)
		}
		if hides, err := HidesChanges(dir); err == nil || !hides {
			t.Errorf("got %t, %v", hides, err)
		}
	})
}
