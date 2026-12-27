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
	"github.com/mirceanton/gruntled/internal/terragrunt"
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

// history is that of a server which has just started.
func history(root string) *History { return NewHistory(root, func() time.Time { return start }) }

// prune deletes old runs and checks which ones that were.
func prune(t *testing.T, root string, open OpenPullRequests, want ...string) {
	t.Helper()
	before := names(t, root)
	deleted, err := history(root).Prune(t.Context(), retention, open)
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
	// Not finished, and the last one of those.
	old(t, root, result.KindPlan, 33, nil, Running)
	prune(t, root, nothingOpen)
	prune(t, root, nothingOpen,
		old(t, root, result.KindApply, 91, nil, Succeeded),
		old(t, root, result.KindDrift, 31, nil, Succeeded),
		old(t, root, result.KindPlan, 31, nil, Failed),
		old(t, root, result.KindPlan, 32, commit(7, "a"), Succeeded),
		old(t, root, result.KindPlan, 34, nil, Running))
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
	if deleted, err := history(root).Prune(t.Context(), retention, open); deleted != 0 || err == nil {
		t.Errorf("deleted %d, error %v", deleted, err)
	}
}

func TestMissingPeriodDeletesNothing(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Failed)
	old(t, root, result.KindPlan, 9000, nil, Failed)
	for _, retention := range []Retention{{Applies: day}, {Others: day}} {
		if deleted, err := history(root).Prune(t.Context(), retention, nothingOpen); deleted != 0 || err == nil {
			t.Errorf("deleted %d, error %v", deleted, err)
		}
	}
}

// good saves an old run that can be used in every way.
func good(t *testing.T, root string, kind result.Kind, days int, units ...result.Status) string {
	t.Helper()
	id := old(t, root, kind, days, nil, Succeeded)
	run := &Run{ID: id, Dir: filepath.Join(root, "runs", id)}
	var classified []result.Unit
	for _, status := range units {
		classified = append(classified, result.Unit{Name: string(status), Status: status})
	}
	if err := run.SaveResults(nil, result.Summarise(id, kind, 0, "c15c54e", terragrunt.Versions{}, classified)); err != nil {
		t.Fatal(err)
	}
	return id
}

// The UI and the metrics say when each of these was, and an alert must not clear because one is deleted.
func TestLastRunWithEachOutcomeIsKept(t *testing.T) {
	root := t.TempDir()
	expired := good(t, root, result.KindApply, 300, result.Applied)
	good(t, root, result.KindApply, 200, result.Applied)
	failed := old(t, root, result.KindApply, 150, nil, Failed)
	old(t, root, result.KindApply, 140, nil, Failed)
	interrupted := old(t, root, result.KindApply, 130, nil, Interrupted)
	old(t, root, result.KindApply, 120, nil, Interrupted)
	// Neither is any use as the last one.
	damaged := old(t, root, result.KindApply, 110, nil, Failed)
	last := old(t, root, result.KindApply, 100, nil, Failed)
	for _, id := range []string{damaged, last} {
		if err := os.WriteFile(filepath.Join(root, "runs", id, "run.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prune(t, root, nothingOpen, expired, failed, interrupted, damaged)
}

// The period is over, so the files must go, or somebody must be told each time.
func TestFilesThatAreHardToDelete(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Failed)
	expired := old(t, root, result.KindPlan, 40, nil, Failed)
	private := filepath.Join(root, "runs", expired, "private", "plans")
	if err := errors.Join(os.MkdirAll(private, 0o700), os.WriteFile(filepath.Join(private, "a.txt"), nil, 0o600),
		os.Chmod(private, 0o500), os.Chmod(filepath.Dir(private), 0)); err != nil {
		t.Fatal(err)
	}
	prune(t, root, nothingOpen, expired)
	if left := names(t, root); len(left) != 1 {
		t.Errorf("left: %v", left)
	}
}

func TestFailedDeletionIsReportedUntilItWorks(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Failed)
	// This run was renamed, but deleting it failed just now.
	expired := old(t, root, result.KindPlan, 40, nil, Failed)
	runs := filepath.Join(root, "runs")
	if err := errors.Join(os.Rename(filepath.Join(runs, expired), filepath.Join(runs, temporaryPrefix+expired)), os.Chmod(runs, 0o500)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(runs, 0o700) })
	h := history(root)
	for range 2 {
		if deleted, err := h.Prune(t.Context(), retention, nothingOpen); deleted != 0 || err == nil {
			t.Errorf("deleted %d, error %v", deleted, err)
		}
	}
	if err := os.Chmod(runs, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Prune(t.Context(), retention, nothingOpen); err != nil || len(names(t, root)) != 1 {
		t.Errorf("left %v, error %v", names(t, root), err)
	}
}

// What is left of a run isn't the plan of a commit.
func TestHalfDeletedPlanIsNotFound(t *testing.T) {
	root := t.TempDir()
	id := old(t, root, result.KindPlan, 40, commit(1, "a"), Succeeded)
	if found, err := FindPlan(root, *commit(1, "a")); err != nil || found == nil {
		t.Fatalf("got %v, %v", found, err)
	}
	if err := os.Rename(filepath.Join(root, "runs", id), filepath.Join(root, "runs", temporaryPrefix+id)); err != nil {
		t.Fatal(err)
	}
	if found, err := FindPlan(root, *commit(1, "a")); err != nil || found != nil {
		t.Errorf("got %v, %v", found, err)
	}
}

func TestPruneStaysInTheResults(t *testing.T) {
	empty := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(empty, "runs")); err != nil {
		t.Fatal(err)
	}
	if _, err := history(empty).Prune(t.Context(), retention, nothingOpen); err == nil {
		t.Error("nothing says that the runs are behind a link")
	}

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
	if deleted, err := history(linked).Prune(t.Context(), retention, nothingOpen); deleted != 0 || err == nil {
		t.Errorf("deleted %d runs behind a link, error %v", deleted, err)
	}
	if _, err := os.Stat(filepath.Join(victim, "run.json")); err != nil {
		t.Errorf("something outside the results is gone: %v", err)
	}
}

func TestPruneWithoutRuns(t *testing.T) {
	if deleted, err := history(t.TempDir()).Prune(t.Context(), retention, nothingOpen); deleted != 0 || err != nil {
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
	old(t, root, result.KindPlan, 0, nil, Failed)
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
		if deleted, err := history(root).Prune(t.Context(), retention, nothingOpen); deleted != 50 || err != nil {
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
