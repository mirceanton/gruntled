package git

import (
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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
		output, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "maintenance.auto=false"}, args...)...).CombinedOutput()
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

// A connection that stalls, or that never ends, must not hold up everything else.
func TestFetchLimits(t *testing.T) {
	stall, limit := stallLimit, fetchLimit
	t.Cleanup(func() { stallLimit, fetchLimit = stall, limit })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "slow") {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			for r.Context().Err() == nil {
				_, _ = w.Write([]byte(strings.Repeat("0", 100)))
				_ = http.NewResponseController(w).Flush()
				time.Sleep(50 * time.Millisecond)
			}
		}
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	for _, test := range []struct {
		path         string
		stall, limit time.Duration
		want         error
	}{
		{"/stalled", time.Second, time.Minute, ErrRemote},
		{"/slow", time.Minute, time.Second, ErrSlow},
	} {
		stallLimit, fetchLimit = test.stall, test.limit
		start := time.Now()
		err := Fetch(t.Context(), filepath.Join(t.TempDir(), "repo.git"), server.URL+test.path, "X-Test: 1", "main", strings.Repeat("0", 40))
		if took := time.Since(start); !errors.Is(err, test.want) || took > 20*time.Second {
			t.Errorf("%s: got error %v after %v", test.path, err, took)
		}
	}
}

// Leftovers that don't stop a fetch, but slow git down or fill the disk over time.
func TestLeftover(t *testing.T) {
	for file, want := range map[string]bool{
		"packed-refs.new":                 true,
		"packed-refs.lock":                true,
		"refs/heads/main.lock":            true,
		"gc.pid":                          true,
		"objects/12/tmp_obj_abc":          true,
		"objects/pack/tmp_pack_abc":       true,
		"objects/pack/.tmp-1-pack-a.pack": true,
		"objects/pack/pack-a.keep":        true,
		"packed-refs":                     false,
		"objects/pack/pack-a.pack":        false,
		"refs/heads/tmp_release":          false,
		"refs/heads/gc.pid":               false,
	} {
		if got := leftover(file); got != want {
			t.Errorf("%s: got %t, want %t", file, got, want)
		}
	}
}

// A merge can change files that the commit itself doesn't touch.
func TestCompareMerged(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "-c", "maintenance.auto=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func() string {
		t.Helper()
		git("add", ".")
		git("commit", "--quiet", "--message", "test")
		return git("rev-parse", "HEAD")
	}
	const text = "one\ntwo\nthree\nfour\nfive\n"
	git("init", "--quiet", "--initial-branch=main")
	write("draft.tf", text)
	write("same", "")
	write("deleted", "to delete")
	if err := os.Symlink("odd \n target ", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	commit()
	git("checkout", "--quiet", "-b", "feature")
	write("draft.tf", text+"six\n")
	write("odd \tname\n", "")
	git("rm", "--quiet", "deleted")
	if err := os.Symlink("same", filepath.Join(dir, "added")); err != nil {
		t.Fatal(err)
	}
	head := commit()
	git("checkout", "--quiet", "main")
	git("mv", "draft.tf", "live.tf")
	write("only-in-main", "")
	commit()

	changes, err := CompareMerged(t.Context(), dir, "main", head)
	if err != nil {
		t.Fatal(err)
	}
	want := []ChangedFile{
		{Path: "added", Indirect: true}, {Path: "deleted", Deleted: true}, {Path: "live.tf"}, {Path: "odd \tname\n"},
	}
	if !slices.Equal(changes.Files, want) {
		t.Errorf("got %+v, want %+v", changes.Files, want)
	}
	if links := map[string]string{"added": "same", "link": "odd \n target "}; !maps.Equal(changes.Links, links) {
		t.Errorf("got links %q, want %q", changes.Links, links)
	}
	if changes, err := CompareMerged(t.Context(), dir, "main", "main"); err != nil || len(changes.Files) > 0 {
		t.Errorf("without a change: got %v and error %v", changes, err)
	}

	write("live.tf", "conflict\n")
	commit()
	var unusable *UnusableError
	if _, err := CompareMerged(t.Context(), dir, "main", head); !errors.As(err, &unusable) || !unusable.Conflict {
		t.Errorf("got error %v, want a conflict", err)
	}
}
