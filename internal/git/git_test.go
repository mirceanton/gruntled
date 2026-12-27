package git

import (
	"errors"
	"fmt"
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

	"github.com/mirceanton/gruntled/internal/disk"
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

// bareRepo returns a function that runs git in a new repo with an empty main branch, and one that commits a tree on top of it.
func bareRepo(t *testing.T) (dir string, git func(stdin string, args ...string) string, commit func(tree string) string) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	dir = t.TempDir()
	git = func(stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("", "init", "--quiet", "--bare", "--initial-branch=main")
	base := git("", "commit-tree", "-m", "test", git("", "mktree"))
	git("", "update-ref", "refs/heads/main", base)
	return dir, git, func(tree string) string { t.Helper(); return git("", "commit-tree", "-m", "test", "-p", base, tree) }
}

func TestLinksThatCannotBeFollowed(t *testing.T) {
	dir, git, commit := bareRepo(t)
	link := func(target, name string) string {
		return "120000 blob " + git(target, "hash-object", "-w", "--stdin") + "\t" + name + "\n"
	}
	longest := strings.Repeat("a", 4096)
	tree := git(link(longest, "longest")+link(longest+"a", "too-long")+link("a\x00b", "nul")+link("", "empty")+link("a", "one")+link("a", "two"), "mktree")
	changes, err := CompareMerged(t.Context(), dir, "main", commit(tree))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"longest": longest, "too-long": "", "nul": "", "empty": "", "one": "a", "two": "a"}
	if !maps.Equal(changes.Links, want) || changes.Incomplete || len(changes.Files) != len(want) {
		t.Errorf("got %+v", changes)
	}
	// None can be read at all.
	if changes, err = CompareMerged(t.Context(), dir, "main", commit(git(link(longest+"a", "too-long"), "mktree"))); err != nil || len(changes.Links) != 1 {
		t.Errorf("got %+v, %v", changes, err)
	}
}

// A few objects describe more files than anything could hold, or targets that are long together.
// The checkout must go on working without the clone, because someone may need it to recover a state.
func TestCheckOutIsARepoOfItsOwn(t *testing.T) {
	bare, _, _ := bareRepo(t)
	dir := filepath.Join(t.TempDir(), "a clone with 100% odd#name?")
	if err := os.Rename(bare, dir); err != nil {
		t.Fatal(err)
	}
	bare = dir
	run := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", bare, "-c", "user.name=test", "-c", "user.email=test@example.invalid"}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		output, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(output))
	}
	object := run("content", "hash-object", "-w", "--stdin")
	first := run("", "commit-tree", "-m", "first", run("100644 blob "+object+"\tfile\n", "mktree"))
	second := run("", "commit-tree", "-p", first, "-m", "second", run("100644 blob "+object+"\terrored.tfstate\n100644 blob "+object+"\tnew\n", "mktree"))

	changes, err := Compare(t.Context(), bare, first, second)
	if want := []ChangedFile{{Path: "errored.tfstate"}, {Path: "file", Deleted: true}, {Path: "new"}}; err != nil || !slices.Equal(changes.Files, want) {
		t.Errorf("got %+v, %v", changes, err)
	}
	checkout := filepath.Join(t.TempDir(), "apply")
	var unusable *UnusableError
	if err := CheckOut(t.Context(), bare, checkout, second); !errors.As(err, &unusable) || !unusable.State {
		t.Errorf("got error %v for a commit with a state", err)
	}
	if err := CheckOut(t.Context(), bare, checkout, first); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(bare); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(checkout, "file"))
	if err != nil || string(data) != "content" || Commit(t.Context(), checkout) != first[:7] {
		t.Errorf("got %q, %v at commit %q", data, err, Commit(t.Context(), checkout))
	}
}

func TestTooManyFiles(t *testing.T) {
	old := outputLimit
	outputLimit = 1 << 20
	t.Cleanup(func() { outputLimit = old })
	dir, git, commit := bareRepo(t)
	object, kind := git("", "hash-object", "-w", "--stdin"), "100644 blob "
	for range 8 {
		var entries strings.Builder
		for n := range 50 {
			fmt.Fprintf(&entries, "%s%s\t%02d\n", kind, object, n)
		}
		object, kind = git(entries.String(), "mktree"), "040000 tree "
	}
	var targets strings.Builder
	for n := range 300 {
		fmt.Fprintf(&targets, "120000 blob %s\t%03d\n", git(fmt.Sprintf("%04096d", n), "hash-object", "-w", "--stdin"), n)
	}
	for name, tree := range map[string]string{"files": object, "targets": git(targets.String(), "mktree")} {
		began := time.Now()
		changes, err := CompareMerged(t.Context(), dir, "main", commit(tree))
		if err != nil || !changes.Incomplete {
			t.Errorf("%s: got %+v, %v", name, changes, err)
		}
		if took := time.Since(began); took > 10*time.Second {
			t.Errorf("%s: it took %v", name, took)
		}
	}
	free := disk.Free
	disk.Free = func(string) (uint64, error) { return 100 << 20, nil }
	t.Cleanup(func() { disk.Free = free })
	if fits(t.Context(), dir, commit(object)) {
		t.Error("more files than any disk can hold fit")
	}
}

// Fetching a large commit can need more memory than there is. The kernel must then kill git, and not the server.
func TestGitIsKilledBeforeTheServer(t *testing.T) {
	if _, err := os.Stat("/proc/self/oom_score_adj"); err != nil {
		t.Skip("only Linux can be told which process to kill first")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	// git runs the alias in a shell, whose parent it is. The value is set just after git has started.
	score, err := run(t.Context(), t.TempDir(), "-c", "alias.score=!sleep 1; cat /proc/$PPID/oom_score_adj", "score")
	if err != nil || score != "1000" {
		t.Errorf("got %q, %v, want 1000", score, err)
	}
	own, err := os.ReadFile("/proc/self/oom_score_adj")
	if err != nil || strings.TrimSpace(string(own)) == "1000" {
		t.Errorf("this process has %q too, %v", own, err)
	}
}
