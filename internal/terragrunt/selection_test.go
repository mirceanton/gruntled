package terragrunt

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// tree creates files, and links given as "link -> target", in a new directory called project.
func tree(t *testing.T, entries ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "project")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name, target, link := strings.Cut(entry, " -> ")
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		var err error
		if link {
			err = os.Symlink(target, path)
		} else {
			err = os.WriteFile(path, nil, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestScanDisk(t *testing.T) {
	const linked, broken = "link", "can't be followed"
	for _, test := range []struct {
		name          string
		entries       []string
		units, stacks []string
		// What the problem with each directory must mention.
		problems map[string]string
	}{
		{name: "units and stacks", entries: []string{
			"a/terragrunt.hcl", "a/nested/terragrunt.hcl", ".hidden/terragrunt.hcl", "stack/terragrunt.stack.hcl",
			"stack/.terragrunt-stack/b/terragrunt.hcl", "module/main.tf",
			"a/.terragrunt-cache/x/terragrunt.hcl", "a/.terraform/x/terragrunt.hcl", ".git/terragrunt.hcl",
		}, units: []string{".hidden", "a", "a/nested", "stack/.terragrunt-stack/b"}, stacks: []string{"stack"}},
		{name: "unit in the directory itself", entries: []string{"terragrunt.hcl"}, units: []string{"."}},
		{name: "names Terragrunt skips", entries: []string{
			"a/terragrunt.hcl.json", "b/terragrunt.stack.hcl.json", "c/Terragrunt.hcl", "d/TERRAGRUNT.STACK.HCL",
		}, problems: map[string]string{
			"a": "terragrunt.hcl.json", "b": "terragrunt.stack.hcl.json", "c": "Terragrunt.hcl", "d": "TERRAGRUNT.STACK.HCL",
		}},
		{name: "JSON file that isn't used", entries: []string{"a/terragrunt.hcl", "a/terragrunt.hcl.json"}, units: []string{"a"}},
		{name: "generated without a unit file", entries: []string{
			"s/terragrunt.stack.hcl", "s/.terragrunt-stack/a/.terragrunt-stack-manifest", "s/.terragrunt-stack/a/sub/.terragrunt-stack-manifest",
			"s/.terragrunt-stack/b/.terragrunt-stack-manifest", "s/.terragrunt-stack/b/terragrunt.hcl", "s/.terragrunt-stack/b/sub/.terragrunt-stack-manifest",
			"s/.terragrunt-stack/c/.terragrunt-stack-manifest", "s/.terragrunt-stack/c/terragrunt.stack.hcl",
		}, units: []string{"s/.terragrunt-stack/b"}, stacks: []string{"s", "s/.terragrunt-stack/c"},
			problems: map[string]string{"s/.terragrunt-stack/a": "without a terragrunt.hcl"}},
		{name: "similar names", entries: []string{"a/terragrunt.values.hcl", "b/terragrunt.hcl.bak", "c/root.hcl"}},

		{name: "linked unit", entries: []string{"../real/terragrunt.hcl", "a -> ../real"}, problems: map[string]string{"a": linked}},
		{name: "linked stack", entries: []string{"../real/terragrunt.stack.hcl", "a -> ../real"}, problems: map[string]string{"a": linked}},
		{name: "linked JSON unit", entries: []string{"../real/terragrunt.hcl.json", "a -> ../real"}, problems: map[string]string{"a": linked}},
		{name: "unit deep in a linked directory", entries: []string{"../real/x/y/terragrunt.hcl", "d/a -> ../../real"}, problems: map[string]string{"d": "d/a is a link"}},
		{name: "unit behind nested links", entries: []string{
			"../far/x/terragrunt.hcl", "../real/y/next -> ../../far", "a -> ../real"}, problems: map[string]string{".": "a is a link"}},
		{name: "link to a unit that is also here", entries: []string{"b/terragrunt.hcl", "a -> b"}, units: []string{"b"}, problems: map[string]string{"a": linked}},
		{name: "link to a parent", entries: []string{"b/terragrunt.hcl", "b/up -> .."}, units: []string{"b"}, problems: map[string]string{"b": "b/up is a link"}},
		{name: "linked file", entries: []string{"../real.hcl", "a/terragrunt.hcl -> ../../real.hcl"}, units: []string{"a"}},

		{name: "linked module", entries: []string{"../module/main.tf", "a/module -> ../../module", "a/terragrunt.hcl"}, units: []string{"a"}},
		{name: "linked cache", entries: []string{"../cache/terragrunt.hcl", ".terragrunt-cache -> ../cache"}},
		{name: "cache in a linked directory", entries: []string{"../real/.terragrunt-cache/terragrunt.hcl", "a -> ../real"}},
		{name: "linked modules that link to each other", entries: []string{
			"../x/main.tf", "../x/y -> ../y", "../y/x -> ../x", "../y/self -> .", "a -> ../x"}},
		{name: "broken link", entries: []string{"a -> ../nowhere"}, problems: map[string]string{".": "a is a link that " + broken}},
		{name: "broken links in a unit", entries: []string{"a/terragrunt.hcl", "a/terragrunt.hcl.json", "a/secret.tfvars -> nowhere", "a/other -> nowhere"},
			units: []string{"a"}, problems: map[string]string{"a": "a/other is a link that can't be followed, so there may be units behind it. Fix it or remove it: lstat"}},
		{name: "broken link in a stack", entries: []string{"a/terragrunt.stack.hcl", "a/secret.tfvars -> nowhere"},
			stacks: []string{"a"}, problems: map[string]string{"a": "a/secret.tfvars is a link"}},
		{name: "links that only lead to each other", entries: []string{"a -> b", "b -> a"}, problems: map[string]string{".": broken}},
		{name: "broken link in a linked directory", entries: []string{"../real/x -> nowhere", "a -> ../real"}, problems: map[string]string{".": "a is a link that " + broken}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := tree(t, test.entries...)
			start := time.Now()
			disk, err := scanDisk(t.Context(), dir, nil, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("it took %v", took)
			}
			slices.Sort(disk.units)
			slices.Sort(disk.stacks)
			if !slices.Equal(disk.units, test.units) {
				t.Errorf("got units %q, want %q", disk.units, test.units)
			}
			if !slices.Equal(disk.stacks, test.stacks) {
				t.Errorf("got stacks %q, want %q", disk.stacks, test.stacks)
			}
			if got, want := slices.Sorted(maps.Keys(disk.problems)), slices.Sorted(maps.Keys(test.problems)); !slices.Equal(got, want) {
				t.Errorf("got problems %q, want them for %q", disk.problems, want)
			}
			for name, want := range test.problems {
				if got := disk.problems[name]; !strings.Contains(got, want) || !strings.Contains(got, filepath.Base(name)) && want == linked {
					t.Errorf("%s: got problem %q, want it to mention %s", name, got, want)
				}
			}
		})
	}
}

// The directory that Terragrunt runs in can be a link too.
func TestScanLinkedDirectory(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(tree(t, "a/terragrunt.hcl"), link); err != nil {
		t.Fatal(err)
	}
	disk, err := scanDisk(t.Context(), link, nil, io.Discard)
	if err != nil || !slices.Equal(disk.units, []string{"a"}) {
		t.Errorf("got units %q and error %v", disk.units, err)
	}
}

// A link can lead to a whole disk.
func TestScanGivesUpOnHugeLinkedDirectory(t *testing.T) {
	entries := []string{"a -> ../huge"}
	for i := range 20 {
		entries = append(entries, fmt.Sprintf("../huge/%d", i))
	}
	dir := tree(t, entries...)
	defer func(old int) { linkedEntriesLimit = old }(linkedEntriesLimit)
	linkedEntriesLimit = 10
	disk, err := scanDisk(t.Context(), dir, nil, io.Discard)
	if err != nil || !strings.Contains(disk.problems["."], "too many files") {
		t.Errorf("got problems %q and error %v", disk.problems, err)
	}
	linkedEntriesLimit = 20
	if disk, err = scanDisk(t.Context(), dir, nil, io.Discard); err != nil || len(disk.problems) > 0 {
		t.Errorf("got problems %q and error %v", disk.problems, err)
	}
}

func TestScanUnitAndStackInOneDirectory(t *testing.T) {
	_, err := scanDisk(t.Context(), tree(t, "a/terragrunt.hcl", "a/terragrunt.stack.hcl"), nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "a contains both terragrunt.hcl and terragrunt.stack.hcl") {
		t.Errorf("got error %v", err)
	}
}

// With this setting Terragrunt also runs units whose file has another name, which gruntled doesn't look for.
func TestCheckConfigName(t *testing.T) {
	for _, test := range []struct {
		name, value string
		ok          bool
	}{
		{"TG_CONFIG", "", true},
		{"TG_CONFIG", "dir/terragrunt.hcl", true},
		{"TG_CONFIG", "dir/secret-name.hcl", false},
		{"TERRAGRUNT_CONFIG", "secret-name.hcl", false},
	} {
		t.Setenv("TG_CONFIG", "")
		t.Setenv("TERRAGRUNT_CONFIG", "")
		t.Setenv(test.name, test.value)
		err := checkConfigName(nil)
		if (err == nil) != test.ok {
			t.Errorf("%s=%s: got error %v", test.name, test.value, err)
		}
		if err != nil && (!strings.Contains(err.Error(), test.name) || strings.Contains(err.Error(), "secret-name")) {
			t.Errorf("%s=%s: got error %v", test.name, test.value, err)
		}
	}
}

// Results are shared between links, but whether a link leads to too many files depends on the link.
func TestScanCountsEntriesForEachLink(t *testing.T) {
	entries := []string{"small/link -> ../../shared", "wide/link -> ../../wide", "../wide/shared -> ../shared"}
	for i := range 6 {
		entries = append(entries, fmt.Sprintf("../shared/%d", i), fmt.Sprintf("../wide/%d", i))
	}
	dir := tree(t, entries...)
	defer func(old int) { linkedEntriesLimit = old }(linkedEntriesLimit)
	linkedEntriesLimit = 10
	disk, err := scanDisk(t.Context(), dir, nil, io.Discard)
	if err != nil || len(disk.problems) != 1 || !strings.Contains(disk.problems["wide"], "too many files") {
		t.Errorf("got problems %q and error %v", disk.problems, err)
	}
}

// Two links into one loop must give the same answer, whichever is looked at first.
func TestScanSharesLoops(t *testing.T) {
	dir := tree(t, "a/link -> ../../x", "b/link -> ../../y", "../x/y -> ../y", "../y/x -> ../x", "../y/z/terragrunt.hcl")
	disk, err := scanDisk(t.Context(), dir, nil, io.Discard)
	if err != nil || len(disk.problems) != 2 {
		t.Errorf("got problems %q and error %v", disk.problems, err)
	}
}

func TestScanIsFastForSharedLinks(t *testing.T) {
	var entries []string
	for i := range 3000 {
		entries = append(entries, fmt.Sprintf("../shared/%d/main.tf", i))
	}
	for i := range 300 {
		// Half of the links lead to the folder through a directory of their own.
		entries = append(entries, fmt.Sprintf("%d/terragrunt.hcl", i))
		if i%2 == 0 {
			entries = append(entries, fmt.Sprintf("%d/shared -> ../../shared", i))
		} else {
			entries = append(entries, fmt.Sprintf("%d/own -> ../../own/%d", i, i), fmt.Sprintf("../own/%d/shared -> ../../shared", i))
		}
	}
	dir := tree(t, entries...)
	start := time.Now()
	disk, err := scanDisk(t.Context(), dir, nil, io.Discard)
	if err != nil || len(disk.units) != 300 || len(disk.problems) > 0 {
		t.Errorf("got %d units, problems %q and error %v", len(disk.units), disk.problems, err)
	}
	// Reading the folder again for each link takes far longer.
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("it took %v", took)
	}
}

func TestScanMissingSubmodules(t *testing.T) {
	dir := tree(t, "a/terragrunt.hcl", "sub/x", "../vendor/sub/x", "../vendor/y/z", "b/link -> ../../vendor", "c/link -> ../../vendor/sub", "d/link -> ../../vendor/y")
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	// gruntled uses a relative path.
	t.Chdir(filepath.Dir(dir))
	disk, err := scanDisk(t.Context(), filepath.Base(dir), []string{
		filepath.Join(dir, "sub"), filepath.Join(dir, "a/gone"), filepath.Join(dir, ".terraform/sub"), filepath.Join(dir, "../vendor/sub"),
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := slices.Sorted(maps.Keys(disk.problems)), []string{"a/gone", "b", "c", "sub"}; !slices.Equal(got, want) {
		t.Errorf("got problems %q, want them for %q", disk.problems, want)
	}
	for name, problem := range disk.problems {
		if !strings.Contains(problem, "git submodule update --init --recursive") {
			t.Errorf("%s: got problem %q", name, problem)
		}
	}
}

// A path can be private, and errors are published.
func TestScanErrorIsPrivate(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read every directory")
	}
	dir := tree(t, "secret/file")
	if err := os.Chmod(filepath.Join(dir, "secret"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "secret"), 0o700) })
	var log bytes.Buffer
	_, err := scanDisk(t.Context(), dir, nil, &log)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(log.String(), "secret") {
		t.Errorf("got error %v and log %q", err, &log)
	}
}
