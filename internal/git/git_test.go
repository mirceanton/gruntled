package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCommit(t *testing.T) {
	dir := t.TempDir()
	check := func(when, want string) {
		t.Helper()
		if got := Commit(t.Context(), dir); got != want {
			t.Errorf("%s: got %q, want %q", when, got, want)
		}
	}
	// Keeps git from finding a repo above the temporary directory, and from reading the developer's settings.
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}

	check("no repo", "")
	git("init")
	check("no commit", "")
	write("file", "one")
	write(".gitignore", "ignored\n")
	git("add", ".")
	git("commit", "--message", "one")
	head := git("rev-parse", "HEAD")[:7]
	check("clean", head)
	write("ignored", "")
	check("ignored file", head)
	write("untracked", "")
	check("untracked file", "")
	git("clean", "--force")
	write("file", "two")
	check("edited file", "")
	git("add", "file")
	check("staged file", "")
}
