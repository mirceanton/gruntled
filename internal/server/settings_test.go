package server

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mirceanton/gruntled/internal/run"
)

const root = "../../"

func readFile(t *testing.T, name string) string {
	t.Helper()
	text, err := os.ReadFile(root + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// documentedSettings returns the column with the default of each setting in section 10 of docs/design.md, by the full name of the variable.
func documentedSettings(t *testing.T) map[string]string {
	t.Helper()
	_, section, _ := strings.Cut(readFile(t, "docs/design.md"), "\n## 10. Configuration\n")
	section, _, _ = strings.Cut(section, "\n### ")
	settings := map[string]string{}
	for _, row := range regexp.MustCompile("(?m)^\\| `([A-Z_]+)` \\| ([^|]+) \\|").FindAllStringSubmatch(section, -1) {
		settings["GRUNTLED_"+row[1]] = row[2]
	}
	return settings
}

// source returns the code without its tests.
func source(t *testing.T) string {
	t.Helper()
	code := readFile(t, "main.go")
	err := filepath.WalkDir(root+"internal", func(path string, _ fs.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			code += readFile(t, strings.TrimPrefix(path, root))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestEverySettingIsDocumented(t *testing.T) {
	read := map[string]bool{}
	code := source(t)
	for _, name := range regexp.MustCompile(`"(GRUNTLED_[A-Z_]+[A-Z])"`).FindAllStringSubmatch(code, -1) {
		read[name[1]] = true
	}
	// The server's own functions for settings take the name without the prefix.
	var readers []string
	for _, reader := range regexp.MustCompile(`(?m)^func (\w+)\(name\b`).FindAllStringSubmatch(readFile(t, "internal/server/config.go"), -1) {
		readers = append(readers, reader[1])
	}
	for _, call := range regexp.MustCompile(`\b(?:`+strings.Join(readers, "|")+`)\("([A-Z_]+)"`).FindAllStringSubmatch(code, -1) {
		read["GRUNTLED_"+call[1]] = true
	}
	// gruntled sets these for its stand-in, and nobody else may.
	delete(read, "GRUNTLED_STAND_IN")
	delete(read, "GRUNTLED_STAND_IN_DIR")

	got := slices.Sorted(maps.Keys(documentedSettings(t)))
	want := slices.Sorted(maps.Keys(read))
	if len(want) < 20 || !slices.Equal(got, want) {
		t.Errorf("section 10 of docs/design.md has\n%q\nbut the code reads\n%q", got, want)
	}
}

// A server that is given the documented defaults must be the same as one that is given nothing.
func TestDocumentedDefaults(t *testing.T) {
	settings := documentedSettings(t)
	code, dockerfile := source(t), readFile(t, "Dockerfile")
	// Whoever runs the tests may have set some.
	for name := range settings {
		t.Setenv(name, "")
	}
	t.Setenv("GRUNTLED_REPO", "example/infrastructure")
	t.Setenv("GRUNTLED_GITHUB_APP_ID", "1")
	t.Setenv("GRUNTLED_PUBLIC_URL", "https://gruntled.example.invalid")
	configure := func() config {
		t.Helper()
		c, err := configFromEnv(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		// The rest of it says only whether something was set.
		c.run = run.Config{Repo: c.run.Repo, WorkingDir: c.run.WorkingDir, Results: c.run.Results, Scratch: c.run.Scratch,
			State: c.run.State, WorkDir: c.run.WorkDir}
		return c
	}
	want := configure()

	value := regexp.MustCompile("^`([^`]+)`(?:, or `([^`]+)`)?( in the image)?")
	for name, text := range settings {
		match := value.FindStringSubmatch(text)
		if match == nil {
			// Such as "required" and "empty".
			if short := strings.TrimPrefix(name, "GRUNTLED_"); regexp.MustCompile(`\("` + short + `", "[^"]+"\)`).MatchString(code) {
				t.Errorf("%s has a default, but section 10 of docs/design.md says %q", name, text)
			}
			continue
		}
		outside, image := match[1], match[2]
		if match[3] != "" {
			if image == "" {
				outside, image = "", outside
			}
			if !strings.Contains(dockerfile, " "+name+"="+image) {
				t.Errorf("the image doesn't set %s to the documented %s", name, image)
			}
		}
		switch {
		case outside == "":
		case name == "GRUNTLED_UI_ADDRESS":
			// The server doesn't read it.
			if !strings.Contains(code, `cmp.Or(os.Getenv("`+name+`"), "`+outside+`")`) {
				t.Errorf("the default of %s isn't the documented %s", name, outside)
			}
		default:
			t.Setenv(name, outside)
			if got := configure(); !reflect.DeepEqual(got, want) {
				t.Errorf("the default of %s isn't the documented %s:\ngot  %+v\nwant %+v", name, outside, got, want)
			}
			t.Setenv(name, "")
		}
	}

	// Other pages repeat some of them, as `GRUNTLED_NAME` (`default`).
	repeated := regexp.MustCompile("`(GRUNTLED_[A-Z_]+)`\\s+\\(`([^`]+)`")
	for _, page := range []string{"README.md", "docs/cli.md", "docs/server.md", "docs/deployment.md"} {
		for _, match := range repeated.FindAllStringSubmatch(readFile(t, page), -1) {
			if !strings.HasPrefix(settings[match[1]], "`"+match[2]+"`") {
				t.Errorf("%s says that %s is %s by default, but section 10 of docs/design.md says %s", page, match[1], match[2], settings[match[1]])
			}
		}
	}
}

// test/level3.sh runs the commands in docs/ that follow a line such as <!-- test: push-state -->. It takes long to get there, so this finds a
// missing one first.
func TestDocumentedCommands(t *testing.T) {
	used := map[string]bool{}
	for _, script := range []string{"test/common.sh", "test/level3.sh"} {
		for _, match := range regexp.MustCompile(`\$\(documented ([a-z-]+)\)`).FindAllStringSubmatch(readFile(t, script), -1) {
			used[match[1]] = true
		}
	}
	if len(used) == 0 {
		t.Fatal("the tests use no commands of the docs")
	}
	pages, err := filepath.Glob(filepath.Join("..", "..", "docs", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	marked := map[string]int{}
	for _, page := range pages {
		for _, match := range regexp.MustCompile("(?m)^ *<!-- test: (.*) -->\n( *```sh\n)?").FindAllStringSubmatch(readFile(t, filepath.Join("docs", filepath.Base(page))), -1) {
			marked[match[1]]++
			if match[2] == "" {
				t.Errorf("%s has no block of sh commands right after the comment %q", filepath.Base(page), match[1])
			}
			if !used[match[1]] {
				t.Errorf("%s marks %q, but no test uses it", filepath.Base(page), match[1])
			}
		}
	}
	for name := range used {
		if marked[name] != 1 {
			t.Errorf("docs/ has %d comments <!-- test: %s -->, want 1", marked[name], name)
		}
	}
}
