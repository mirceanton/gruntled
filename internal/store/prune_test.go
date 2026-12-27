package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
)

const day = 24 * time.Hour

// retention is what the tests use: applies are kept longer than other runs.
var retention = Retention{Applies: 90 * day, Others: 30 * day}

// old saves a run that started some days before the test's clock. status can be Running, and then it isn't over.
func old(t *testing.T, root string, kind result.Kind, days int, pr *PullRequest, status Status) string {
	t.Helper()
	at := start.Add(-time.Duration(days) * day)
	run, err := Start(root, kind, "c15c54e", pr, at)
	if err != nil {
		t.Fatal(err)
	}
	if status != Running {
		if err := run.Finish(status, at.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	return run.ID
}

// prune deletes old runs and checks which ones that were.
func prune(t *testing.T, root string, open OpenPullRequests, want ...string) {
	t.Helper()
	before := names(t, root)
	deleted, err := Prune(t.Context(), root, retention, open, func() time.Time { return start })
	if err != nil {
		t.Error(err)
	}
	after := names(t, root)
	gone := slices.DeleteFunc(before, func(name string) bool { return slices.Contains(after, name) })
	slices.Sort(want)
	if !slices.Equal(gone, want) || deleted != len(want) {
		t.Errorf("deleted %d runs: %v\nwant %v", deleted, gone, want)
	}
}

func names(t *testing.T, root string) (names []string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != temporaryPrefix+"old" {
			names = append(names, entry.Name())
		}
	}
	return names
}

func commit(number int, digit string) *PullRequest {
	return &PullRequest{Number: number, Head: strings.Repeat(digit, 40)}
}

var nothingOpen = OpenPullRequests{Known: true}

func TestAppliesAndOtherRunsHaveTheirOwnPeriods(t *testing.T) {
	root := t.TempDir()
	for _, kind := range []result.Kind{result.KindApply, result.KindDrift, result.KindPlan} {
		old(t, root, kind, 0, nil, Succeeded)
	}
	old(t, root, result.KindApply, 89, nil, Succeeded)
	old(t, root, result.KindDrift, 29, nil, Succeeded)
	old(t, root, result.KindPlan, 29, nil, Failed)
	prune(t, root, nothingOpen)
	prune(t, root, nothingOpen,
		old(t, root, result.KindApply, 91, nil, Succeeded),
		old(t, root, result.KindDrift, 31, nil, Succeeded),
		old(t, root, result.KindPlan, 31, nil, Failed),
		old(t, root, result.KindPlan, 32, commit(7, "a"), Succeeded),
		old(t, root, result.KindPlan, 33, nil, Running))
}

// The UI and the metrics need these, however long ago they were.
func TestLastRunOfEachKindIsKept(t *testing.T) {
	root := t.TempDir()
	for _, kind := range []result.Kind{result.KindApply, result.KindDrift, result.KindPlan} {
		old(t, root, kind, 200, nil, Failed)
	}
	// While this one runs, the last apply is still the one before it.
	old(t, root, result.KindApply, 100, nil, Running)
	prune(t, root, nothingOpen)
}

func TestLatestRunOfOpenPullRequestIsKept(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Succeeded)
	first := old(t, root, result.KindPlan, 90, commit(1, "a"), Succeeded)
	old(t, root, result.KindPlan, 80, commit(1, "b"), Failed)
	// The commit's plan must stay, or it would be planned again. The run after it was cancelled.
	old(t, root, result.KindPlan, 70, commit(2, "a"), Succeeded)
	cancelled := old(t, root, result.KindPlan, 60, commit(2, "b"), Interrupted)
	last := old(t, root, result.KindPlan, 50, commit(2, "b"), Interrupted)
	closed := old(t, root, result.KindPlan, 40, commit(3, "a"), Succeeded)
	open := OpenPullRequests{Known: true, Commits: []PullRequest{*commit(1, "b"), *commit(2, "a")}}
	prune(t, root, open, first, cancelled, closed)
	if !slices.Contains(names(t, root), last) {
		t.Error("the pull request's last run is gone")
	}
}

func TestUnknownPullRequestsLoseNothing(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Succeeded)
	old(t, root, result.KindDrift, 0, nil, Succeeded)
	old(t, root, result.KindPlan, 90, commit(1, "a"), Succeeded)
	old(t, root, result.KindPlan, 80, commit(1, "a"), Succeeded)
	prune(t, root, OpenPullRequests{}, old(t, root, result.KindDrift, 80, nil, Succeeded))
}

// A record that can't be read may be the plan of the pull request's commit.
func TestPullRequestWithDamagedRunLosesNothing(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Succeeded)
	old(t, root, result.KindPlan, 90, commit(1, "a"), Succeeded)
	damaged := old(t, root, result.KindPlan, 80, commit(1, "a"), Succeeded)
	if err := os.WriteFile(filepath.Join(root, "runs", damaged, "run.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := OpenPullRequests{Known: true, Commits: []PullRequest{*commit(1, "a")}}
	if deleted, err := Prune(t.Context(), root, retention, open, func() time.Time { return start }); deleted != 0 || err == nil {
		t.Errorf("deleted %d, error %v", deleted, err)
	}
}

func TestNoPeriodMeansForever(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Succeeded)
	old(t, root, result.KindPlan, 9000, nil, Succeeded)
	if deleted, err := Prune(t.Context(), root, Retention{}, nothingOpen, func() time.Time { return start }); deleted != 0 || err != nil {
		t.Errorf("deleted %d, %v", deleted, err)
	}
}

func TestPruneStaysInTheResults(t *testing.T) {
	outside := t.TempDir()
	expired := old(t, outside, result.KindPlan, 90, nil, Succeeded)
	old(t, outside, result.KindPlan, 0, nil, Succeeded)
	victim := filepath.Join(outside, "runs", expired)

	// A run that is a link, and links in a run.
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Succeeded)
	linking := old(t, root, result.KindPlan, 80, nil, Succeeded)
	for _, link := range []string{expired, linking + "/private", ".tmp-link"} {
		if err := os.Symlink(victim, filepath.Join(root, "runs", link)); err != nil {
			t.Fatal(err)
		}
	}
	prune(t, root, nothingOpen, linking)

	// All runs are behind a link.
	linked := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "runs"), filepath.Join(linked, "runs")); err != nil {
		t.Fatal(err)
	}
	if deleted, err := Prune(t.Context(), linked, retention, nothingOpen, func() time.Time { return start }); deleted != 0 || err == nil {
		t.Errorf("deleted %d runs behind a link, error %v", deleted, err)
	}
	if _, err := os.Stat(filepath.Join(victim, "run.json")); err != nil {
		t.Errorf("something outside the results is gone: %v", err)
	}
}

func TestPruneWithoutRuns(t *testing.T) {
	if deleted, err := Prune(t.Context(), t.TempDir(), retention, nothingOpen, time.Now); deleted != 0 || err != nil {
		t.Errorf("deleted %d, %v", deleted, err)
	}
}

// What a killed server left must go even if no run can start, because the volume is full.
func TestPruneDeletesLeftovers(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Succeeded)
	leftover := filepath.Join(root, "runs", temporaryPrefix+"old")
	if err := errors.Join(os.Mkdir(leftover, 0o700), os.Chtimes(leftover, time.Time{}, time.Now().Add(-2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	prune(t, root, nothingOpen)
	if _, err := os.Stat(leftover); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the leftover is still there: %v", err)
	}
}

// A reader finds a run with everything in it, or not at all.
func TestPrunedRunsDisappearWhole(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Succeeded)
	for days := range 50 {
		id := old(t, root, result.KindPlan, 40+days, nil, Failed)
		for _, name := range []string{"log", "a", "b", "c"} {
			if err := save(filepath.Join(root, "runs", id), "private/"+name+".txt", []byte("text")); err != nil {
				t.Fatal(err)
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if deleted, err := Prune(t.Context(), root, retention, nothingOpen, func() time.Time { return start }); deleted != 50 || err != nil {
			t.Errorf("deleted %d, %v", deleted, err)
		}
	}()
	for {
		runs, err := OpenRuns(root, func() time.Time { return start })
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range runs.Newest(1000) {
			if run.Problem != "" && run.Outcome() != Unknown || run.Outcome() == Unknown && run.StartedAt != start {
				t.Fatalf("%s looks damaged: %s", run.ID, run.Problem)
			}
		}
		select {
		case <-done:
			return
		default:
		}
	}
}
