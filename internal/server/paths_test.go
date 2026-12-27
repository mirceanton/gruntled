package server

import (
	"slices"
	"testing"

	"github.com/mirceanton/gruntled/internal/git"
)

func TestInfrastructureChanges(t *testing.T) {
	links := map[string]string{
		"docs/link":                    "../other",
		"infrastructure/shared":        "../shared",
		"shared/deeper":                "../deeper/file.hcl",
		"infrastructure/through-alias": "../alias/below",
		"alias":                        "real",
	}
	for _, test := range []struct {
		name, setting, file string
		links               map[string]string
		want                bool
	}{
		{"documentation", "", "README.md", nil, false},
		{"similar name", "", "infrastructure-docs/index.md", nil, false},
		{"root configuration", "", "root.hcl", nil, true},
		{"the same name elsewhere", "", "docs/root.hcl", nil, false},
		{"unit", "", "infrastructure/app/web/terragrunt.hcl", nil, true},
		{"working directory that is a link or a submodule", "", "infrastructure", nil, true},
		{"attributes", "", ".gitattributes", nil, true},
		{"attributes in a directory", "", "modules/.gitattributes", nil, true},
		{"module that isn't listed", "", "modules/app/main.tf", nil, false},
		{"module", "modules/**", "modules/app/main.tf", nil, true},
		{"directory without a pattern", "modules", "modules/app/main.tf", nil, true},
		{"on the way to a pattern", "terraform/modules/**", "terraform", nil, true},
		{"working directory that isn't listed", "modules/**", "infrastructure/network/main.tf", nil, true},
		{"any depth", "**/*.hcl", "a/b/c.hcl", nil, true},
		{"no directory", "**/*.hcl", "c.hcl", nil, true},
		{"other file", "**/*.hcl", "a/b/c.md", nil, false},
		{"one directory", "live/*/main.tf", "live/a/b/main.tf", nil, false},
		{"linked directory", "", "shared/common.hcl", links, true},
		{"linked file behind a link", "", "deeper/file.hcl", links, true},
		{"file next to it", "", "deeper/file.md", links, false},
		{"link through another link", "", "real/below/main.tf", links, true},
		{"link from the documentation", "", "other/index.md", links, false},
		{"absolute link", "", "README.md", map[string]string{"infrastructure/a": "/etc/passwd"}, true},
		{"link out of the repo", "", "README.md", map[string]string{"infrastructure/a": "../../x"}, true},
		{"link to the whole repo", "", "README.md", map[string]string{"infrastructure/a": ".."}, true},
		{"link that turns back", "", "README.md", map[string]string{"infrastructure/a": "b/../../x"}, true},
		{"link to a name with a star", "", "abc", map[string]string{"infrastructure/a": "../a*"}, false},
	} {
		setting := test.setting
		if setting == "" {
			setting = defaultInfraPaths
		}
		patterns, err := parseInfraPaths(setting, "infrastructure")
		if err != nil {
			t.Fatal(err)
		}
		changes := &git.Changes{Files: []git.ChangedFile{{Path: test.file}}, Links: test.links}
		if got := changesInfrastructure(patterns, changes); got != test.want {
			t.Errorf("%s: got %t, want %t", test.name, got, test.want)
		}
	}
}

func TestInvalidInfraPaths(t *testing.T) {
	for _, value := range []string{"", "a,,b", "/a", "../a", ".", "./a", "a/", "a/../b", "a["} {
		if patterns, err := parseInfraPaths(value, "infrastructure"); err == nil {
			t.Errorf("%q: got %v, want an error", value, patterns)
		}
	}
}

func TestRemovedUnits(t *testing.T) {
	changes := &git.Changes{Files: []git.ChangedFile{
		{Path: "infrastructure/app/web/terragrunt.hcl", Deleted: true},
		{Path: "infrastructure/app/web/main.tf", Deleted: true},
		{Path: "infrastructure/network/terragrunt.hcl"},
		{Path: "infrastructure/generated/terragrunt.stack.hcl", Deleted: true},
		{Path: "infrastructure/dns/main.tf", Deleted: true},
		{Path: "infrastructure/.terragrunt-cache/x/terragrunt.hcl", Deleted: true},
		{Path: "infrastructure/terragrunt.hcl", Deleted: true},
		{Path: "docs/example/terragrunt.hcl", Deleted: true},
	}}
	if got, want := removedUnits("infrastructure", changes), []string{"app/web", "generated", "infrastructure"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
