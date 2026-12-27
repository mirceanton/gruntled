package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
		{"directories on both sides", "a/**/b/**/c.tf", "a/x/y/b/c.tf", nil, true},
		{"part that is missing", "a/**/b/**/c.tf", "a/x/y/c.tf", nil, false},
		{"file next to what follows **", "modules/**/*.tf", "modules/net/README.md", nil, false},
		{"linked directory on the way to a pattern", "modules/**/*.tf", "shared/net/main.tf", map[string]string{"modules/net": "../shared/net"}, true},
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
		if got := changesInfrastructure(t.Context(), patterns, changes); got != test.want {
			t.Errorf("%s: got %t, want %t", test.name, got, test.want)
		}
	}
}

// Only a link or a submodule can stand for the directories that ** matches.
func TestIndirectChange(t *testing.T) {
	for _, indirect := range []bool{true, false} {
		changes := &git.Changes{Files: []git.ChangedFile{{Path: "modules/net", Indirect: indirect}}}
		if got := changesInfrastructure(t.Context(), []string{"modules/**/*.tf"}, changes); got != indirect {
			t.Errorf("link: %t: got %t", indirect, got)
		}
	}
}

func TestPatternThatCannotBeMatched(t *testing.T) {
	if !matches("modules/[a", "modules/a", false) {
		t.Error("an error passed for a file that doesn't matter")
	}
}

// The pull request controls the links, so they must not take long.
func TestManyLinks(t *testing.T) {
	const count = 50_000
	name := func(n int) string { return fmt.Sprintf("d/%06d", n) }
	chain := map[string]string{"infrastructure/start": "../" + name(0)}
	nested := map[string]string{}
	for n := range count {
		// The last ones come first in every order.
		chain[name(n)] = fmt.Sprintf("%06d", n+1)
		nested[fmt.Sprintf("infrastructure/%06d", n)] = "../shared"
		nested[fmt.Sprintf("shared/%06d", n)] = "../shared"
	}
	for _, test := range []struct {
		links map[string]string
		file  string
		want  bool
	}{{chain, name(count), true}, {chain, "README.md", false}, {nested, "shared/x", true}, {nested, "README.md", false}} {
		changes := &git.Changes{Files: []git.ChangedFile{{Path: test.file}}, Links: test.links}
		start := time.Now()
		if got := changesInfrastructure(t.Context(), []string{"infrastructure/**"}, changes); got != test.want {
			t.Errorf("%s: got %t, want %t", test.file, got, test.want)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("%s: it took %v", test.file, took)
		}
	}

	// Without the time to find out, the pull request must be planned.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, links := range []map[string]string{chain, nil} {
		changes := &git.Changes{Files: []git.ChangedFile{{Path: "README.md"}}, Links: links}
		if !changesInfrastructure(ctx, []string{"infrastructure/**"}, changes) {
			t.Error("a comparison that was stopped found no changes")
		}
	}
}

// Whoever makes a path or a target long must not make the server slow, and what can't be followed can lead anywhere.
func TestLongPaths(t *testing.T) {
	long := strings.Repeat("a/", 500_000) + "b"
	short := strings.Repeat("a/", 1000) + "b"
	many := map[string]string{}
	for n := range 500 {
		many[fmt.Sprintf("infrastructure/%06d", n)] = fmt.Sprintf("../%d/%s", n, short)
	}
	// Each of these leads through 2,000 directories of its own, which would need gigabytes together.
	apart := map[string]string{}
	for n := range 40_000 {
		apart[fmt.Sprintf("infrastructure/zz/%d/x", n)] = short
	}
	// These have no directories, but are long.
	wide := map[string]string{}
	for n := range 100_000 {
		wide[fmt.Sprintf("infrastructure/zz/%d/x", n)] = strings.Repeat("a", 4000)
	}
	for name, test := range map[string]struct {
		changes git.Changes
		want    bool
	}{
		"too many directories": {git.Changes{Links: apart}, true},
		"too long together":    {git.Changes{Links: wide}, true},
		"target":               {git.Changes{Links: map[string]string{"infrastructure/x": long}}, true},
		"link":                 {git.Changes{Links: map[string]string{long: "x"}}, true},
		"file":                 {git.Changes{Files: []git.ChangedFile{{Path: long}}}, true},
		"many targets":         {git.Changes{Links: many, Files: []git.ChangedFile{{Path: "README.md"}}}, false},
		"incomplete":           {git.Changes{Incomplete: true}, true},
		"not followed":         {git.Changes{Links: map[string]string{"infrastructure/x": ""}}, true},
		"of no interest":       {git.Changes{Links: map[string]string{"docs/x": ""}}, false},
		"working dir too":      {git.Changes{Links: map[string]string{"infrastructure": long}}, true},
	} {
		began := time.Now()
		if got := changesInfrastructure(t.Context(), []string{"infrastructure/**"}, &test.changes); got != test.want {
			t.Errorf("%s: got %t, want %t", name, got, test.want)
		}
		_ = removedUnits("infrastructure", &test.changes)
		if took := time.Since(began); took > 5*time.Second {
			t.Errorf("%s: it took %v", name, took)
		}
	}
}

// Whoever wrote the setting has to find the mistake.
func TestInfraPathsErrorNamesThePart(t *testing.T) {
	for value, want := range map[string]string{
		"root.hcl,modules/":        `contains "modules/", but this must be written as "modules"`,
		"root.hcl,./modules/**":    `contains "./modules/**", but this must be written as "modules/**"`,
		`a\`:                       `contains "a\\", but a backslash must stand before the character that it makes literal, which can't be a comma or a slash`,
		`a\,b`:                     `contains "a\\", but a backslash must stand before`,
		"root.hcl,":                `contains "", but every comma must be between two paths`,
		"root.hcl,modules/[!a]/**": `contains "modules/[!a]/**", but square brackets that leave out characters start with [^`,
	} {
		if _, err := parseInfraPaths(value, "infrastructure"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", value, err)
		}
	}
	for _, value := range []string{"modules/[^a]/**", `modules/\[!a`} {
		if _, err := parseInfraPaths(value, "infrastructure"); err != nil {
			t.Errorf("%s: got %v", value, err)
		}
	}
}

func TestInvalidInfraPaths(t *testing.T) {
	for _, value := range []string{
		"", "a,,b", "/a", "../a", ".", "./a", "a/", "a/../b", "a[",
		// These would match nothing, or not what they seem to.
		"modules/[a/b]/**", "modules/{net,dns}/**", "modules/{net}/**", "modules/**.tf", "modules/a**", "!docs/**", "modules/[a,b]", "modules/[!a]", "modules/x[!a]/**",
	} {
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

func TestRemovedUnitsBehindALink(t *testing.T) {
	changes := &git.Changes{
		Files: []git.ChangedFile{{Path: "envs/live/app/terragrunt.hcl", Deleted: true}, {Path: "infrastructure/decoy/terragrunt.hcl", Deleted: true}},
		Links: map[string]string{"infrastructure": "current/live", "current": "envs"},
	}
	if got, want := removedUnits("infrastructure", changes), []string{"app"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	// It must end even if the links don't.
	changes.Links = map[string]string{"infrastructure": "infrastructure"}
	if got := removedUnits("infrastructure", changes); len(got) != 1 {
		t.Errorf("got %v", got)
	}
}
