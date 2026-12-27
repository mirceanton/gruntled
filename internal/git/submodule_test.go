package git

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMissingSubmodules(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", root)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	git := func(dir string, args ...string) {
		t.Helper()
		args = append([]string{"-C", filepath.Join(root, dir), "-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "maintenance.auto=false", "-c", "protocol.file.allow=always"}, args...)
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	check := func(when, dir string, want ...string) {
		t.Helper()
		for i := range want {
			want[i] = filepath.Join(root, want[i])
		}
		got, inside, err := MissingSubmodules(t.Context(), filepath.Join(root, dir), io.Discard)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: got %q and error %v, want %q", when, got, err, want)
		}
		if wantInside := strings.Contains(when, "from") && len(want) > 0 && strings.HasPrefix(filepath.Join(root, dir)+"/", want[0]+"/"); inside != wantInside {
			t.Errorf("%s: inside is %t", when, inside)
		}
	}
	for _, repo := range []string{"inner", "outer", "main"} {
		if err := os.MkdirAll(filepath.Join(root, repo, "infrastructure"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, repo, "infrastructure/file"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		check("no repo", repo)
		git(repo, "init")
		check("no commit", repo)
		git(repo, "add", ".")
		git(repo, "commit", "--message", "one")
	}
	// The name needs quoting unless git is told otherwise.
	const inner, outer = "infrastructure/in üner", "infrastructure/outer"
	git("outer", "submodule", "add", filepath.Join(root, "inner"), inner)
	git("outer", "commit", "--message", "two")
	git("main", "submodule", "add", filepath.Join(root, "outer"), outer)
	git("main", "commit", "--message", "two")

	nested := filepath.Join("main", outer, inner)
	check("nested one is missing", "main/infrastructure", nested)
	git("main", "submodule", "update", "--init", "--recursive")
	check("all are there", "main/infrastructure")
	check("from the nested one", nested)
	git("main/"+outer, "submodule", "deinit", "--force", "--all")
	check("nested one is gone", "main/infrastructure", nested)
	check("from the outer one", filepath.Join("main", outer, "infrastructure"), nested)
	git("main", "submodule", "deinit", "--force", "--all")
	check("outer one is gone", "main/infrastructure", "main/"+outer)
	check("from the outer one, which is gone", "main/"+outer, "main/"+outer)
	check("from a directory that would be in it", "main/"+outer+"/infrastructure/deeper", "main/"+outer)
	if err := os.Remove(filepath.Join(root, "main", outer)); err != nil {
		t.Fatal(err)
	}
	check("its directory is gone too", "main/infrastructure", "main/"+outer)

	// Git created the submodule's repo, but was stopped before it checked anything out.
	if err := os.Mkdir(filepath.Join(root, "main", outer), 0o700); err != nil {
		t.Fatal(err)
	}
	git("main/"+outer, "init")
	check("nothing is checked out", "main/infrastructure", "main/"+outer)

	// Git can't read the repo, for example because only a worktree is mounted into a container.
	if err := os.RemoveAll(filepath.Join(root, "main/.git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main/.git"), []byte("gitdir: /nowhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	_, _, err = MissingSubmodules(t.Context(), filepath.Join(root, "main/infrastructure"), &log)
	if !errors.Is(err, ErrSubmodules) {
		t.Errorf("got error %v although there may be missing submodules", err)
	}
	// The error can become public.
	if strings.Contains(err.Error(), "fatal:") || !strings.Contains(log.String(), "fatal:") {
		t.Errorf("got error %v and log %q", err, &log)
	}
	if err := os.Remove(filepath.Join(root, "main/.gitmodules")); err != nil {
		t.Fatal(err)
	}
	check("unreadable repo without submodules", "main/infrastructure")
}
