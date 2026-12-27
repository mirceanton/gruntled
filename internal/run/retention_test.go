package run

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

// The cleanup must understand applies as Execute saves them, also one that is running in another process.
func TestCleanupOfApplies(t *testing.T) {
	dir := t.TempDir()
	bin, repo := filepath.Join(dir, "bin"), filepath.Join(dir, "repo")
	report, hold, applying := filepath.Join(dir, "report"), filepath.Join(dir, "hold"), filepath.Join(dir, "applying")
	for _, path := range []string{bin, filepath.Join(repo, "dns")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(repo, "dns", "terragrunt.hcl"), "")
	write(filepath.Join(bin, "tofu"), "#!/bin/sh\necho OpenTofu v1.13.2\n")
	write(filepath.Join(bin, "terragrunt"), `#!/bin/sh
case "$*" in
  --version) echo "terragrunt version v1.2.0" ;;
  find*) echo '[{"type": "unit", "path": "dns"}]' ;;
  *" apply "*)
    touch '`+applying+`'
    while [ -e '`+hold+`' ]; do sleep 0.05; done
    while [ $# -gt 0 ]; do
      case "$1" in
        --out-dir) out=$2 ;;
        --report-file) cp '`+report+`' "$2" ;;
      esac
      shift
    done
    mkdir -p "$out/dns"
    printf ok >"$out/dns/tfplan.tfplan.apply"
    ;;
esac
`)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	config := Config{Repo: repo, Results: filepath.Join(dir, "results"), Scratch: filepath.Join(dir, "scratch")}
	apply := func(ctx context.Context, unit string, want store.Status) string {
		t.Helper()
		write(report, `[{"Name": "dns", "Result": "`+unit+`"}]`)
		outcome, err := Execute(ctx, config, result.KindApply)
		if want == store.Interrupted {
			runs, _ := os.ReadDir(filepath.Join(config.Results, "runs"))
			if err == nil {
				t.Fatal("it wasn't interrupted")
			}
			return runs[len(runs)-1].Name()
		}
		if err != nil || outcome.Status != want {
			t.Fatalf("got %+v, %v, want %s", outcome, err, want)
		}
		return filepath.Base(outcome.Dir)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	var older, last []string
	for _, runs := range []*[]string{&older, &last} {
		*runs = append(*runs, apply(t.Context(), "succeeded", store.Succeeded), apply(t.Context(), "failed", store.Failed),
			apply(cancelled, "", store.Interrupted))
		// Names only tell the order of runs by the second.
		time.Sleep(1100 * time.Millisecond)
	}

	write(hold, "")
	write(report, `[{"Name": "dns", "Result": "succeeded"}]`)
	if err := os.Remove(applying); err != nil {
		t.Fatal(err)
	}
	ended := make(chan *Outcome, 1)
	go func() {
		outcome, _ := Execute(t.Context(), config, result.KindApply)
		ended <- outcome
	}()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(applying); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the apply never started")
		}
	}
	runs, err := os.ReadDir(filepath.Join(config.Results, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	running := runs[len(runs)-1].Name()
	// This one was killed, and is the last one that isn't finished.
	time.Sleep(1100 * time.Millisecond)
	killed, err := store.Start(config.Results, result.KindApply, "", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	const day = 24 * time.Hour
	later := 89 * day
	history := store.NewHistory(config.Results, func() (time.Time, time.Duration) { return time.Now().Add(later), later })
	clean := func(want ...string) {
		t.Helper()
		before, _ := os.ReadDir(filepath.Join(config.Results, "runs"))
		deleted, _, _ := history.Prune(t.Context(), store.Retention{Applies: 90 * day, Others: time.Hour}, store.OpenPullRequests{})
		var gone []string
		for _, run := range before {
			if _, err := os.Stat(filepath.Join(config.Results, "runs", run.Name())); os.IsNotExist(err) {
				gone = append(gone, run.Name())
			}
		}
		slices.Sort(want)
		if deleted != len(want) || !slices.Equal(gone, want) {
			t.Errorf("deleted %v, want %v", gone, want)
		}
	}
	clean()
	later = 91 * day
	clean(older...)
	later = 200 * day
	clean()

	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	if outcome := <-ended; outcome == nil || outcome.Status != store.Succeeded || filepath.Base(outcome.Dir) != running {
		t.Fatalf("the apply was disturbed: %+v", outcome)
	}
	// Now it is the last one that was applied, so the one before isn't needed any more.
	later = 201 * day
	clean(last[0])
	later = 300 * day
	clean()
	if _, err := os.Stat(killed.Dir); err != nil {
		t.Error(err)
	}
}
