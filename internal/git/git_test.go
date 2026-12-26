package git

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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
	}{
		{"/stalled", time.Second, time.Minute},
		{"/slow", time.Minute, time.Second},
	} {
		stallLimit, fetchLimit = test.stall, test.limit
		start := time.Now()
		err := Fetch(t.Context(), filepath.Join(t.TempDir(), "repo.git"), server.URL+test.path, "X-Test: 1", "main", strings.Repeat("0", 40))
		if took := time.Since(start); err == nil || took > 20*time.Second {
			t.Errorf("%s: got error %v after %v", test.path, err, took)
		}
	}
}
