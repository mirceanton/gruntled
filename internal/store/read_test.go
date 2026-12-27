package store_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

func get(root, id string) (*store.SavedRun, error) {
	runs, err := store.OpenRuns(root, clock)
	if err != nil {
		return nil, err
	}
	return runs.Get(id)
}

var start = time.Date(2026, 12, 26, 14, 3, 12, 0, time.UTC)

// clock is when the runs are read.
func clock() time.Time { return start.Add(2 * time.Hour) }

// planned saves a run of two units, one with a plan that destroys something.
func planned(t *testing.T, root string, kind result.Kind, status store.Status) *store.Run {
	t.Helper()
	run, err := store.Start(root, kind, "c15c54e", nil, start)
	if err != nil {
		t.Fatal(err)
	}
	destroy, err := terragrunt.ParsePlan([]byte(`{"format_version": "1.2", "resource_changes": [{"change": {"actions": ["delete"]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	units := []terragrunt.Unit{
		{Name: "app/api", Result: terragrunt.Succeeded, Plan: destroy, PlanText: "the plan"},
		{Name: "network", Result: terragrunt.Succeeded, Plan: &terragrunt.Plan{}, PlanText: "No changes."},
	}
	summary := result.Summarise(run.ID, kind, 0, "c15c54e", terragrunt.Versions{}, result.Classify(units))
	if err := errors.Join(run.SaveResults(units, summary), run.Finish(status, start.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	return run
}

// Only a run whose files all agree that it is complete may look like one.
func TestOutcome(t *testing.T) {
	replace := func(file, old, new string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			path := filepath.Join(dir, file)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.ReplaceAll(string(data), old, new)
			if changed == string(data) {
				t.Fatalf("%q isn't in %s:\n%s", old, file, data)
			}
			if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove := func(file string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			if err := os.Remove(filepath.Join(dir, file)); err != nil {
				t.Fatal(err)
			}
		}
	}
	both := func(changes ...func(*testing.T, string)) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			for _, change := range changes {
				change(t, dir)
			}
		}
	}
	asApply := both(replace("summary.json", `"changes"`, `"applied"`), replace("summary.json", `"incomplete"`, `"complete"`),
		replace("summary.json", `"no_changes"`, `"applied"`))
	for name, test := range map[string]struct {
		kind   result.Kind
		status store.Status
		change func(*testing.T, string)
		want   store.Outcome
	}{
		"plan":                     {result.KindPlan, store.Succeeded, nil, store.Planned},
		"drift":                    {result.KindDrift, store.Succeeded, nil, store.Drifted},
		"apply":                    {result.KindApply, store.Succeeded, asApply, store.Applied},
		"failed":                   {result.KindPlan, store.Failed, nil, store.DidFail},
		"failed, no summary":       {result.KindPlan, store.Failed, remove("summary.json"), store.DidFail},
		"interrupted":              {result.KindPlan, store.Interrupted, nil, store.WasInterrupted},
		"running":                  {result.KindPlan, store.Running, nil, store.IsRunning},
		"blocked":                  {result.KindPlan, "blocked", nil, store.WasBlocked},
		"no record":                {result.KindPlan, store.Succeeded, remove("run.json"), store.Unknown},
		"half a record":            {result.KindPlan, store.Succeeded, replace("run.json", "\n}", ""), store.Unknown},
		"new status":               {result.KindPlan, "superseded", nil, store.Unknown},
		"new kind":                 {result.KindPlan, store.Succeeded, replace("run.json", `"plan"`, `"import"`), store.Unknown},
		"another run's record":     {result.KindPlan, store.Succeeded, replace("run.json", "20261226T140312Z-plan", "20261226T140312Z-plan-2"), store.Unknown},
		"no end":                   {result.KindPlan, store.Succeeded, replace("run.json", `"ended_at"`, `"other"`), store.Unknown},
		"no summary":               {result.KindPlan, store.Succeeded, remove("summary.json"), store.Unknown},
		"half a summary":           {result.KindPlan, store.Succeeded, replace("summary.json", "\n}", ""), store.Unknown},
		"newer summary":            {result.KindPlan, store.Succeeded, replace("summary.json", `"schema": 1`, `"schema": 2`), store.Unknown},
		"another run's":            {result.KindPlan, store.Succeeded, replace("summary.json", "20261226T140312Z-plan", "20261226T140312Z-plan-2"), store.Unknown},
		"incomplete":               {result.KindPlan, store.Succeeded, replace("summary.json", `"complete"`, `"incomplete"`), store.Unknown},
		"new result":               {result.KindPlan, store.Succeeded, replace("summary.json", `"complete"`, `"mostly"`), store.Unknown},
		"new unit status":          {result.KindPlan, store.Succeeded, replace("summary.json", `"changes"`, `"skipped"`), store.Unknown},
		"failed unit":              {result.KindPlan, store.Succeeded, replace("summary.json", `"changes"`, `"failed"`), store.Unknown},
		"changes not counted":      {result.KindPlan, store.Succeeded, replace("summary.json", `"destroy": 1`, `"destroy": 0`), store.Unknown},
		"counts missing":           {result.KindPlan, store.Succeeded, replace("summary.json", `"counts"`, `"other"`), store.Unknown},
		"negative counts":          {result.KindPlan, store.Succeeded, replace("summary.json", `"destroy": 1`, `"destroy": -1`), store.Unknown},
		"count missing":            {result.KindDrift, store.Succeeded, replace("summary.json", `"destroy": 0,`, ``), store.Unknown},
		"count null":               {result.KindDrift, store.Succeeded, replace("summary.json", `"create": 0`, `"create": null`), store.Unknown},
		"new kind of change":       {result.KindDrift, store.Succeeded, replace("summary.json", `"create": 0`, `"defer": 3, "create": 0`), store.Unknown},
		"provisional missing":      {result.KindPlan, store.Succeeded, replace("summary.json", `"provisional": false,`, ``), store.Unknown},
		"provisional null":         {result.KindPlan, store.Succeeded, replace("summary.json", `"provisional": false`, `"provisional": null`), store.Unknown},
		"unit twice":               {result.KindPlan, store.Succeeded, replace("summary.json", `"network"`, `"app/api"`), store.Unknown},
		"counts of an apply":       {result.KindPlan, store.Succeeded, replace("summary.json", `"counts": {`, `"planned_counts": {}, "counts": {`), store.Unknown},
		"risk missing":             {result.KindPlan, store.Succeeded, replace("summary.json", `"risk"`, `"other"`), store.Unknown},
		"risk too low":             {result.KindPlan, store.Succeeded, replace("summary.json", `"high"`, `"low"`), store.Unknown},
		"another commit":           {result.KindPlan, store.Succeeded, replace("summary.json", "c15c54e", "0000000"), store.Unknown},
		"huge counts":              {result.KindPlan, store.Succeeded, replace("summary.json", `"destroy": 1`, `"destroy": 4611686018427387904`), store.Unknown},
		"started later":            {result.KindPlan, store.Succeeded, replace("run.json", "T14:03:12Z", "T14:03:52Z"), store.Unknown},
		"no start":                 {result.KindPlan, store.Succeeded, replace("run.json", `"started_at"`, `"other"`), store.Unknown},
		"ended before":             {result.KindPlan, store.Succeeded, replace("run.json", "T14:04:12Z", "T13:04:12Z"), store.Unknown},
		"clock was corrected":      {result.KindPlan, store.Succeeded, replace("run.json", "T14:04:12Z", "T14:03:10Z"), store.Planned},
		"ends in the future":       {result.KindPlan, store.Succeeded, replace("run.json", "2026-12-26T14:04:12Z", "2099-12-26T14:04:12Z"), store.Unknown},
		"another PR":               {result.KindPlan, store.Succeeded, replace("summary.json", `"kind"`, `"pr": 7, "kind"`), store.Unknown},
		"PR not in the ID":         {result.KindPlan, store.Succeeded, replace("run.json", `"attempt"`, `"pr": 7, "head": "abc", "attempt"`), store.Unknown},
		"clean with changes":       {result.KindDrift, store.Succeeded, replace("summary.json", `"drifted"`, `"clean"`), store.Unknown},
		"drift not drifted":        {result.KindDrift, store.Succeeded, replace("summary.json", `"drifted"`, `"complete"`), store.Unknown},
		"removed units":            {result.KindPlan, store.Succeeded, both(replace("run.json", `"attempt"`, `"removed_units": ["dns"], "attempt"`), replace("summary.json", `"kind"`, `"removed_units": ["dns"], "kind"`)), store.Planned},
		"removed unit missing":     {result.KindPlan, store.Succeeded, replace("run.json", `"attempt"`, `"removed_units": ["dns"], "attempt"`), store.Unknown},
		"apply that removes units": {result.KindApply, store.Succeeded, both(asApply, replace("run.json", `"attempt"`, `"removed_units": ["dns"], "attempt"`), replace("summary.json", `"kind"`, `"removed_units": ["dns"], "kind"`)), store.Unknown},
		"conflict but planned":     {result.KindPlan, store.Succeeded, replace("run.json", `"attempt"`, `"not_planned": "merge_conflict", "attempt"`), store.Unknown},
		"not planned":              {result.KindPlan, store.Succeeded, replace("summary.json", `"kind"`, `"not_planned": "fork", "kind"`), store.Unknown},
		"no units":                 {result.KindPlan, store.Succeeded, replace("summary.json", `"units"`, `"other"`), store.Unknown},
		"apply not applied": {result.KindApply, store.Succeeded, both(asApply, replace("summary.json", `"applied"`, `"no_changes"`)),
			store.Unknown},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			run := planned(t, root, test.kind, test.status)
			if test.change != nil {
				test.change(t, run.Dir)
			}
			saved, err := store.OpenRuns(root, clock)
			if err != nil {
				t.Fatal(err)
			}
			runs := saved.Newest(10)
			if saved.Len() != 1 || len(runs) != 1 || saved.Unreadable() != "" {
				t.Fatalf("got %v, %d, %v", runs, saved.Len(), saved.Unreadable())
			}
			if got := runs[0].Outcome(); got != test.want {
				t.Errorf("got %s, want %s (%s)", got, test.want, runs[0].Problem)
			}
			if (test.want == store.Unknown) != (runs[0].Problem != "") {
				t.Errorf("got problem %q", runs[0].Problem)
			}
			// Nothing can be sorted or shown without a time.
			if !runs[0].StartedAt.Equal(start) {
				t.Errorf("started at %v", runs[0].StartedAt)
			}
			if one, err := get(root, run.ID); err != nil || one.Outcome() != test.want {
				t.Errorf("got %v, %v", one, err)
			}
		})
	}
}

// Only a run that failed can say why nothing was planned. A reason that this version doesn't know isn't shown as one.
func TestNotPlanned(t *testing.T) {
	for _, test := range []struct {
		status store.Status
		why    result.NotPlanned
		want   store.Outcome
		usable bool
	}{
		{store.Failed, result.MergeConflict, store.DidFail, true},
		{store.Failed, result.CommittedState, store.DidFail, true},
		{store.Failed, result.UnsavedState, store.DidFail, true},
		{store.Failed, result.GaveUp, store.DidFail, true},
		{store.Failed, "new", store.DidFail, false},
		{store.Succeeded, result.MergeConflict, store.Unknown, false},
	} {
		root := t.TempDir()
		run, err := store.Start(root, result.KindPlan, "aaaaaaa", &store.PullRequest{Number: 7, Head: strings.Repeat("a", 40)}, start)
		if err != nil {
			t.Fatal(err)
		}
		run.SetNotPlanned(test.why)
		if err := run.Finish(test.status, start); err != nil {
			t.Fatal(err)
		}
		saved, err := get(root, run.ID)
		if err != nil || saved.Outcome() != test.want || (saved.Problem == "") != test.usable || (saved.NotPlanned != "") != test.usable {
			t.Errorf("%s, %s: got %+v, %v", test.status, test.why, saved, err)
		}
	}
}

// The record of a pull request's run names its commit twice.
func TestCommitOfPullRequest(t *testing.T) {
	for commit, want := range map[string]store.Outcome{"aaaaaaa": store.Planned, "deadbee": store.Unknown, "": store.Unknown} {
		root := t.TempDir()
		run, err := store.Start(root, result.KindPlan, commit, &store.PullRequest{Number: 7, Head: strings.Repeat("a", 40)}, start)
		if err != nil {
			t.Fatal(err)
		}
		units := []terragrunt.Unit{{Name: "network", Result: terragrunt.Succeeded, Plan: &terragrunt.Plan{}}}
		summary := result.Summarise(run.ID, result.KindPlan, 7, commit, terragrunt.Versions{}, result.Classify(units))
		if err := errors.Join(run.SaveResults(units, summary), run.Finish(store.Succeeded, start)); err != nil {
			t.Fatal(err)
		}
		saved, err := get(root, run.ID)
		if err != nil || saved.Outcome() != want {
			t.Errorf("%q: got %+v, %v", commit, saved, err)
		} else if want == store.Unknown && saved.Head+saved.Commit != "" {
			t.Errorf("%q: it claims to know the commit: %+v", commit, saved)
		}
	}
}

// The clock may differ a little between two machines.
func TestRunsFromTheFuture(t *testing.T) {
	root := t.TempDir()
	run := planned(t, root, result.KindPlan, store.Succeeded)
	for before, want := range map[time.Duration]store.Outcome{time.Minute: store.Planned, time.Hour: store.Unknown} {
		runs, err := store.OpenRuns(root, func() time.Time { return start.Add(-before) })
		if err != nil {
			t.Fatal(err)
		}
		if saved, err := runs.Get(run.ID); err != nil || saved.Outcome() != want {
			t.Errorf("%v before it started: got %+v, %v", before, saved, err)
		}
	}
}

func TestListRunsNewestFirst(t *testing.T) {
	root := t.TempDir()
	if runs, err := store.OpenRuns(root, clock); err != nil || len(runs.Newest(10)) != 0 || runs.Len() != 0 {
		t.Errorf("before the first run: %v, %v", runs, err)
	}
	if _, err := store.OpenRuns(filepath.Join(root, "missing"), clock); err == nil {
		t.Error("a missing results directory looks like one without runs")
	}
	for i := range 11 {
		if _, err := store.Start(root, result.KindPlan, "", nil, start.Add(time.Duration(i/10)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	// Neither is a run.
	for _, name := range []string{"lost+found", "20261226T140312Z-<b>"} {
		if err := os.Mkdir(filepath.Join(root, "runs", name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := store.OpenRuns(root, clock)
	if err != nil || runs.Len() != 11 {
		t.Fatalf("got %v, %v", runs, err)
	}
	var ids []string
	for i, run := range runs.Newest(3) {
		ids = append(ids, run.ID)
		// Only one runs at a time, so an older one was killed.
		if want := []store.Outcome{store.IsRunning, store.NotFinished, store.NotFinished}[i]; run.Outcome() != want {
			t.Errorf("%s: got %s", run.ID, run.Outcome())
		}
	}
	if got := strings.Join(ids, " "); got != "20261226T150312Z-plan 20261226T140312Z-plan-10 20261226T140312Z-plan-9" {
		t.Errorf("got %s", got)
	}
}

// Run IDs and unit names can come from a URL and from a pull request.
func TestReadStaysInRun(t *testing.T) {
	root := t.TempDir()
	run := planned(t, root, result.KindPlan, store.Succeeded)
	secret := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", ".", "..", "../runs/" + run.ID, run.ID + "/", run.ID + "/private", "/etc", run.ID + "\x00",
		"20261226T140312Z-plan-9", strings.Repeat("x", 5000)} {
		if _, err := get(root, id); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%q: got %v", id, err)
		}
	}
	saved, err := get(root, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if text, cut, err := saved.PlanText("app/api", 100); text != "the plan" || cut || err != nil {
		t.Errorf("got %q, %v, %v", text, cut, err)
	}
	if text, cut, err := saved.PlanText("app/api", 3); text != "the" || !cut || err != nil {
		t.Errorf("got %q, %v, %v", text, cut, err)
	}
	if err := os.Symlink(secret, filepath.Join(run.Dir, "private/plans/link.txt")); err != nil {
		t.Fatal(err)
	}
	for _, unit := range []string{"", "..", "../../../../secret", "/etc/passwd", "../plans/network", "link", "missing", "a\x00b"} {
		if text, _, err := saved.PlanText(unit, 100); err == nil {
			t.Errorf("%q: got %q", unit, text)
		}
	}
	if err := run.Discard(); err != nil {
		t.Fatal(err)
	}
	if _, err := get(root, run.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a deleted run: got %v", err)
	}
	if saved.Exists() {
		t.Error("a deleted run exists")
	}
}

func TestServerStatus(t *testing.T) {
	root := filepath.Join(t.TempDir(), "results")
	if status, err := store.ReadServerStatus(root); status != nil || err != nil {
		t.Errorf("without a server: %v, %v", status, err)
	}
	want := store.ServerStatus{Repo: "example/infrastructure", Branch: "main", PolledAt: start, PollInterval: 90, RetainApplies: 7776000, RetainRuns: 3600,
		PullRequests: []store.OpenPullRequest{{Number: 7, Title: "Add <b>", Head: "abc"}, {Number: 8, Title: "Fork", Head: "def", Skipped: "fork"}}}
	if err := store.SaveServerStatus(root, want); err != nil {
		t.Fatal(err)
	}
	got, err := store.ReadServerStatus(root)
	if err != nil || got.Repo != want.Repo || !got.PolledAt.Equal(start) || got.PollInterval != 90 || got.RetainApplies != 7776000 || got.RetainRuns != 3600 || len(got.PullRequests) != 2 || got.PullRequests[0] != want.PullRequests[0] {
		t.Errorf("got %+v, %v", got, err)
	}
	for _, damaged := range []string{"{", `{"schema": 2}`, `{"schema": 1, "polled_at": "2026-12-26T14:03:12Z"}`, `{"schema": 1, "pull_requests": []}`,
		`{"schema": 1, "polled_at": "2026-12-26T14:03:12Z", "pull_requests": null}`,
		`{"schema": 1, "polled_at": "2026-12-26T14:03:12Z", "pull_requests": [{"title": "No number", "head": "abc"}]}`,
		`{"schema": 1, "polled_at": "2026-12-26T14:03:12Z", "pull_requests": [null]}`,
		`{"schema": 1, "polled_at": "2026-12-26T14:03:12Z", "pull_requests": [{"number": -7, "head": "abc"}]}`,
		`{"schema": 1, "polled_at": "2026-12-26T14:03:12Z", "pull_requests": [{"number": 7}]}`,
		`{"schema": 1, "polled_at": "2026-12-26T14:03:12Z", "pull_requests": [], "poll_interval": -1}`,
		`{"schema": 1, "polled_at": "2026-12-26T14:03:12Z", "pull_requests": [], "retain_applies": -1}`,
		`{"schema": 1, "polled_at": "2026-12-26T14:03:12Z", "pull_requests": [], "retain_runs": 9223372036854775807}`} {
		if err := os.WriteFile(filepath.Join(root, "status.json"), []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		if status, err := store.ReadServerStatus(root); status != nil || err == nil {
			t.Errorf("%s: got %v, %v", damaged, status, err)
		}
	}
}

// A failed apply may only claim that every unit was applied if the summary's result says so too. Otherwise it may have units
// that aren't listed.
func TestAllApplied(t *testing.T) {
	for _, test := range []struct {
		status             store.Status
		completion, second string
		want               bool
	}{
		{store.Failed, "complete", "applied", true},
		{store.Failed, "incomplete", "applied", false},
		{store.Failed, "complete", "failed", false},
		{store.Interrupted, "complete", "applied", false},
		{store.Succeeded, "complete", "applied", false},
	} {
		root := t.TempDir()
		run := planned(t, root, result.KindApply, test.status)
		summary := `{"schema": 1, "run_id": "` + run.ID + `", "kind": "apply", "commit": "` + run.Commit() + `", "result": "` + test.completion +
			`", "risk": "high", "units": [{"name": "a", "status": "applied", "provisional": false}, {"name": "b", "status": "` + test.second + `", "provisional": false}]}`
		if err := os.WriteFile(filepath.Join(run.Dir, "summary.json"), []byte(summary), 0o600); err != nil {
			t.Fatal(err)
		}
		runs, err := store.OpenRuns(root, clock)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := runs.Get(run.ID)
		if err != nil || saved.Problem != "" || saved.AllApplied != test.want {
			t.Errorf("%+v: got %+v, %v", test, saved, err)
		}
	}
}
