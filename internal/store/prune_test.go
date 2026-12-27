package store

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/clock"
	"github.com/mirceanton/gruntled/internal/reason"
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

// at is a clock that stands still.
func at(now time.Time) clock.Clock {
	return func() (time.Time, time.Duration) { return now, 0 }
}

// history is that of a server which has just started.
func history(root string) *History { return NewHistory(root, at(start)) }

// clean prunes and joins the problems.
func (h *History) clean(t *testing.T, keep Retention, open OpenPullRequests) (int, error) {
	t.Helper()
	deleted, problems, _ := h.Prune(t.Context(), keep, open)
	var errs []error
	for _, p := range problems {
		errs = append(errs, p.Err)
	}
	return deleted, errors.Join(errs...)
}

// prune deletes old runs and checks which ones that were.
func prune(t *testing.T, root string, open OpenPullRequests, want ...string) {
	t.Helper()
	before := names(t, root)
	deleted, err := history(root).clean(t, retention, open)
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
		old(t, root, result.KindPlan, 32, commit(7, "a"), Succeeded))
}

// The UI and the metrics need these, however long ago they were.
func TestLastRunOfEachKindIsKept(t *testing.T) {
	root := t.TempDir()
	for _, kind := range []result.Kind{result.KindApply, result.KindDrift, result.KindPlan} {
		old(t, root, kind, 200, nil, Failed)
	}
	// While this one runs, the last apply is still the one before it.
	old(t, root, result.KindApply, 80, nil, Running)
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
	if deleted, err := history(root).clean(t, retention, open); deleted != 0 || err == nil {
		t.Errorf("deleted %d, error %v", deleted, err)
	}
}

func TestMissingPeriodDeletesNothing(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 0, nil, Failed)
	old(t, root, result.KindPlan, 9000, nil, Failed)
	for _, retention := range []Retention{{Applies: day}, {Others: day}} {
		if deleted, err := history(root).clean(t, retention, nothingOpen); deleted != 0 || err == nil {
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
		if deleted, err := h.clean(t, retention, nothingOpen); deleted != 0 || err == nil {
			t.Errorf("deleted %d, error %v", deleted, err)
		}
	}
	if err := os.Chmod(runs, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.clean(t, retention, nothingOpen); err != nil || len(names(t, root)) != 1 {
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
	if _, err := history(empty).clean(t, retention, nothingOpen); err == nil {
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
	if deleted, err := history(linked).clean(t, retention, nothingOpen); deleted != 0 || err == nil {
		t.Errorf("deleted %d runs behind a link, error %v", deleted, err)
	}
	if _, err := os.Stat(filepath.Join(victim, "run.json")); err != nil {
		t.Errorf("something outside the results is gone: %v", err)
	}
}

func TestPruneWithoutRuns(t *testing.T) {
	if deleted, err := history(t.TempDir()).clean(t, retention, nothingOpen); deleted != 0 || err != nil {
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

// edit changes a file of a run.
func edit(t *testing.T, root, id, name string, change func(string) string) {
	t.Helper()
	file := filepath.Join(root, "runs", id, name)
	data, err := os.ReadFile(file)
	if err == nil {
		err = os.WriteFile(file, []byte(change(string(data))), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// These may be the last good runs, to a server that can read them.
func TestRunsThatMayBeFineAreKept(t *testing.T) {
	replace := func(old, new string) func(string) string {
		return func(text string) string {
			if !strings.Contains(text, old) {
				t.Fatalf("%q is missing from %s", old, text)
			}
			return strings.Replace(text, old, new, 1)
		}
	}
	for name, test := range map[string]struct {
		change func(t *testing.T, root, id string)
		kept   bool
	}{
		"record of another version": {func(t *testing.T, root, id string) { edit(t, root, id, "run.json", replace(`"succeeded"`, `"new"`)) }, true},
		"record with another type": {func(t *testing.T, root, id string) {
			edit(t, root, id, "run.json", replace(`"attempt": 1`, `"attempt": "1"`))
		}, true},
		"summary of another version": {func(t *testing.T, root, id string) {
			edit(t, root, id, "summary.json", replace(`"schema": 1`, `"schema": 2`))
		}, true},
		"unknown unit status": {func(t *testing.T, root, id string) {
			edit(t, root, id, "summary.json", replace(`"status": "applied"`, `"status": "new"`))
		}, true},
		"file that can't be read": {func(t *testing.T, root, id string) {
			if os.Geteuid() == 0 {
				t.Skip("root can read anything")
			}
			if err := os.Chmod(filepath.Join(root, "runs", id, "run.json"), 0); err != nil {
				t.Fatal(err)
			}
		}, true},
		"directory that can't be read": {func(t *testing.T, root, id string) {
			if os.Geteuid() == 0 {
				t.Skip("root can read anything")
			}
			if err := os.Chmod(filepath.Join(root, "runs", id), 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "runs", id), 0o700) })
		}, true},
		"damaged record": {func(t *testing.T, root, id string) { edit(t, root, id, "run.json", func(string) string { return "{" }) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			id := good(t, root, result.KindApply, 200, result.Applied)
			test.change(t, root, id)
			// A newer one that can't be used takes the only place for those.
			newer := old(t, root, result.KindApply, 100, nil, Failed)
			edit(t, root, newer, "run.json", func(string) string { return "{" })
			deleted, err := history(root).clean(t, retention, nothingOpen)
			if kept := slices.Contains(names(t, root), id); kept != test.kept || (err != nil) != test.kept || (deleted == 0) != test.kept {
				t.Errorf("kept: %t, want %t, deleted %d, problems %v", kept, test.kept, deleted, err)
			}
		})
	}
}

// Somebody has to deal with each of them, so none may hide another.
func TestEachProblemIsReturned(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	root := t.TempDir()
	for number := range 2 {
		damaged := old(t, root, result.KindPlan, 50, commit(number+1, "a"), Failed)
		edit(t, root, damaged, "run.json", func(string) string { return "{" })
	}
	old(t, root, result.KindPlan, 0, nil, Failed)
	old(t, root, result.KindPlan, 40, nil, Failed)
	old(t, root, result.KindPlan, 41, nil, Failed)
	runs := filepath.Join(root, "runs")
	if err := os.Chmod(runs, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(runs, 0o700) })
	_, problems, _ := history(root).Prune(t.Context(), retention, OpenPullRequests{Known: true, Commits: []PullRequest{*commit(1, "a"), *commit(2, "a")}})
	keys, reasons := make(map[string]bool), make(map[string]int)
	for _, p := range problems {
		keys[p.Key] = true
		reasons[reason.Of(p.Err)]++
	}
	if len(keys) != 3 || reasons["some files in GRUNTLED_RESULTS_DIR can't be deleted"] != 1 ||
		reasons["a saved plan can't be used, so no run of its pull request is deleted"] != 2 {
		t.Errorf("got %v", reasons)
	}
}

func TestPruneStopsWhenCancelled(t *testing.T) {
	root := t.TempDir()
	for days := range 5 {
		old(t, root, result.KindPlan, 40+days, nil, Failed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	h := history(root)
	h.clock = func() (time.Time, time.Duration) {
		// This is while the first run is read.
		cancel()
		return start, 0
	}
	if deleted, _, _ := h.Prune(ctx, retention, nothingOpen); deleted != 0 || len(h.known) > 1 {
		t.Errorf("deleted %d and read %d runs", deleted, len(h.known))
	}
}

// Whatever else keeps these runs, nobody would ever hear of them otherwise.
func TestKeptRunsAreReported(t *testing.T) {
	const unended, undecided = "saved applies never said how they ended, so they aren't deleted",
		"saved runs can't be read or are from another version of gruntled, so they aren't deleted"
	otherVersion := func(t *testing.T, root, id string) {
		edit(t, root, id, "run.json", func(text string) string { return strings.Replace(text, `"attempt": 1`, `"attempt": "1"`, 1) })
	}
	for name, test := range map[string]struct {
		save func(t *testing.T, h *History, root string)
		open OpenPullRequests
		want string
	}{
		"the only killed apply": {func(t *testing.T, _ *History, root string) { old(t, root, result.KindApply, 100, nil, Running) }, nothingOpen, unended},
		"a killed apply within its period": {func(t *testing.T, _ *History, root string) {
			old(t, root, result.KindApply, 80, nil, Running)
		}, nothingOpen, ""},
		"the apply that this server is running": {func(t *testing.T, h *History, root string) {
			h.SetRunning(old(t, root, result.KindApply, 100, nil, Running))
		}, nothingOpen, ""},
		"the run that this server is running, from another version": {func(t *testing.T, h *History, root string) {
			id := old(t, root, result.KindPlan, 100, nil, Succeeded)
			otherVersion(t, root, id)
			h.SetRunning(id)
		}, nothingOpen, ""},
		"the only run from another version": {func(t *testing.T, _ *History, root string) {
			otherVersion(t, root, old(t, root, result.KindDrift, 100, nil, Succeeded))
		}, nothingOpen, undecided},
		"while GitHub is away": {func(t *testing.T, _ *History, root string) {
			otherVersion(t, root, old(t, root, result.KindPlan, 100, commit(1, "a"), Succeeded))
		}, OpenPullRequests{}, undecided},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			h := history(root)
			test.save(t, h, root)
			// The second time, a run that isn't this server's counts as killed.
			for range 2 {
				deleted, problems, complete := h.Prune(t.Context(), retention, test.open)
				var got string
				for _, p := range problems {
					got += reason.Of(p.Err)
				}
				if deleted != 0 || got != test.want || complete != test.open.Known {
					t.Errorf("deleted %d, got %q, want %q, complete: %t", deleted, got, test.want, complete)
				}
			}
		})
	}
}

// Ages of runs that ended in the same second differ a little, and the older run is read last.
func TestRunsThatEndTogether(t *testing.T) {
	root := t.TempDir()
	run := func(ended time.Duration) string {
		id := old(t, root, result.KindPlan, 40, nil, Failed)
		if err := (&Run{ID: id, Dir: filepath.Join(root, "runs", id), record: record{
			RunID: id, Kind: result.KindPlan, Attempt: 1, StartedAt: start.Add(-40 * day),
		}}).Finish(Failed, start.Add(-40*day+ended)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	run(time.Minute)
	newest := run(time.Minute)
	var running time.Duration
	h := NewHistory(root, func() (time.Time, time.Duration) { running += 100; return start, running })
	if deleted, err := h.clean(t, retention, nothingOpen); deleted != 1 || err != nil || !slices.Equal(names(t, root), []string{newest}) {
		t.Errorf("deleted %d, %v, left %v, want %s", deleted, err, names(t, root), newest)
	}
}

// The clock is a year behind when the server starts. The run looks new until that is corrected.
func TestPeriodsWhenTheClockIsCorrected(t *testing.T) {
	root := t.TempDir()
	for _, days := range []int{0, 40} {
		at := start.Add(-time.Duration(days) * day)
		run, err := Start(root, result.KindPlan, "c15c54e", nil, at)
		if err != nil {
			t.Fatal(err)
		}
		// It ends in the second in which it started, so its time never differs.
		if err := run.Finish(Failed, at); err != nil {
			t.Fatal(err)
		}
	}
	c := &movable{now: start.Add(-365 * day)}
	h := NewHistory(root, c.clock)
	if deleted, err := h.clean(t, retention, nothingOpen); deleted != 0 || err != nil {
		t.Fatalf("deleted %d, %v", deleted, err)
	}
	c.pass(10 * time.Minute)
	c.now = start.Add(time.Minute)
	if deleted, err := h.clean(t, retention, nothingOpen); deleted != 1 || err != nil {
		t.Errorf("deleted %d, %v, left %v", deleted, err, names(t, root))
	}
}

// movable is a clock that a test can change.
type movable struct {
	now     time.Time
	running time.Duration
}

func (c *movable) clock() (time.Time, time.Duration) { return c.now, c.running }

func (c *movable) pass(d time.Duration) { c.now, c.running = c.now.Add(d), c.running+d }

// The plan starts while the clock is far behind, and a run with a newer ID was killed before.
func TestTheRunThatIsRunningIsKept(t *testing.T) {
	root := t.TempDir()
	c := &movable{now: start.Add(-365 * day)}
	h := NewHistory(root, c.clock)
	killed := old(t, root, result.KindPlan, 0, nil, Running)
	own := old(t, root, result.KindPlan, 365, nil, Running)
	h.SetRunning(own)
	for range 3 {
		if deleted, err := h.clean(t, retention, nothingOpen); deleted != 0 || err != nil {
			t.Fatalf("deleted %d, %v", deleted, err)
		}
		c.pass(day)
		c.now = start.Add(day)
	}
	// Even if it takes longer than its period.
	c.pass(100 * day)
	if deleted, err := h.clean(t, retention, nothingOpen); deleted != 0 || err != nil {
		t.Fatalf("deleted %d, %v", deleted, err)
	}
	digests, err := h.Of(result.KindPlan)
	if err != nil {
		t.Fatal(err)
	}
	for _, digest := range digests {
		if want := map[string]Outcome{own: IsRunning, killed: NotFinished}[digest.ID]; digest.Outcome != want {
			t.Errorf("%s is %s, want %s", digest.ID, digest.Outcome, want)
		}
	}
}

// The clock being set forward by mistake doesn't make runs older.
func TestPeriodsWhenTheClockIsChanged(t *testing.T) {
	root := t.TempDir()
	old(t, root, result.KindPlan, 1, nil, Failed)
	expiring := old(t, root, result.KindPlan, 20, nil, Failed)
	c := &movable{now: start}
	h := NewHistory(root, c.clock)
	for _, change := range []time.Duration{0, 365 * day, -365 * day} {
		c.now = start.Add(change)
		if deleted, err := h.clean(t, retention, nothingOpen); deleted != 0 || err != nil {
			t.Errorf("changed by %v: deleted %d, %v", change, deleted, err)
		}
	}
	c.pass(11 * day)
	if deleted, err := h.clean(t, retention, nothingOpen); deleted != 1 || err != nil || slices.Contains(names(t, root), expiring) {
		t.Errorf("deleted %d, %v", deleted, err)
	}
}

func TestPlansOfOtherPullRequests(t *testing.T) {
	root := t.TempDir()
	id := old(t, root, result.KindPlan, 40, commit(1, "a"), Succeeded)
	damaged := old(t, root, result.KindPlan, 30, commit(12, "a"), Succeeded)
	edit(t, root, damaged, "run.json", func(string) string { return "{" })
	if found, err := FindPlan(root, *commit(1, "a")); err != nil || found == nil || found.ID != id {
		t.Errorf("got %v, %v", found, err)
	}
	if _, err := FindPlan(root, *commit(12, "a")); err == nil {
		t.Error("the damaged plan was skipped")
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
		if deleted, err := history(root).clean(t, retention, nothingOpen); deleted != 50 || err != nil {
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

// The UI goes by the ID, and the metrics by when a run ended.
func TestBothLastRunsAreKept(t *testing.T) {
	root := t.TempDir()
	save := func(started, ended int) string {
		run, err := Start(root, result.KindPlan, "c15c54e", nil, start.Add(-time.Duration(started)*day))
		if err != nil {
			t.Fatal(err)
		}
		if err := run.Finish(Failed, start.Add(-time.Duration(ended)*day)); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	newestID := save(50, 49)
	save(51, 45)
	save(52, 40)
	endedLast := save(53, 35)
	if deleted, err := history(root).clean(t, retention, nothingOpen); deleted != 2 || err != nil {
		t.Errorf("deleted %d, %v", deleted, err)
	}
	if left := names(t, root); !slices.Contains(left, newestID) || !slices.Contains(left, endedLast) {
		t.Errorf("only %v are left", left)
	}
}

// Its files can be damaged while it runs, but it still needs its directory.
func TestTheRunThatIsRunningIsKeptWhenDamaged(t *testing.T) {
	root := t.TempDir()
	own := old(t, root, result.KindPlan, 100, nil, Running)
	other := old(t, root, result.KindPlan, 99, nil, Running)
	for _, id := range []string{own, other, old(t, root, result.KindPlan, 40, nil, Running)} {
		edit(t, root, id, "run.json", func(string) string { return "{" })
	}
	h := history(root)
	h.SetRunning(own)
	if deleted, err := h.clean(t, retention, nothingOpen); deleted != 1 || err != nil || slices.Contains(names(t, root), other) {
		t.Errorf("deleted %d, %v, left %v", deleted, err, names(t, root))
	}
}

func TestRunThatCannotBeLookedUpExists(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can look up anything")
	}
	root := t.TempDir()
	id := old(t, root, result.KindPlan, 1, nil, Failed)
	runs := filepath.Join(root, "runs")
	run := &SavedRun{ID: id, dir: filepath.Join(runs, id)}
	if err := os.Chmod(runs, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(runs, 0o700) })
	if !run.Exists() {
		t.Error("it counts as deleted")
	}
}

// The log can be the only copy of a state, or say where that is. Nothing else about the run matters then.
func TestRunsWithUnsavedStateAreKept(t *testing.T) {
	root := t.TempDir()
	unsaved := func(kind result.Kind, status Status, pr *PullRequest) string {
		t.Helper()
		at := start.Add(-300 * day)
		run, err := Start(root, kind, "c15c54e", pr, at)
		if err != nil {
			t.Fatal(err)
		}
		run.MarkUnsaved()
		if err := run.Finish(status, at.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		return run.ID
	}
	unsaved(result.KindApply, Failed, nil)
	unsaved(result.KindApply, Interrupted, nil)
	unsaved(result.KindPlan, Failed, commit(7, "a"))
	damaged := unsaved(result.KindApply, Failed, nil)
	if err := os.WriteFile(filepath.Join(root, "runs", damaged, "summary.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	// These are the last ones, so only their state keeps those above.
	for _, status := range []Status{Failed, Interrupted, RunBlocked} {
		old(t, root, result.KindApply, 1, nil, status)
	}
	old(t, root, result.KindPlan, 1, nil, Failed)
	prune(t, root, nothingOpen, old(t, root, result.KindApply, 200, nil, Failed), old(t, root, result.KindApply, 200, nil, RunBlocked))
}
