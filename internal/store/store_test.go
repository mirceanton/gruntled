package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

var start = time.Date(2026, 12, 26, 14, 3, 12, 0, time.UTC)

func TestRunRecord(t *testing.T) {
	run := newRun(t, t.TempDir())
	if run.ID != "20261226T140312Z-plan" || filepath.Base(run.Dir) != run.ID {
		t.Errorf("got ID %s in %s", run.ID, run.Dir)
	}
	checkRecord(t, run, `{"run_id":"20261226T140312Z-plan","kind":"plan","commit":"c15c54e","attempt":1,`+
		`"status":"running","started_at":"2026-12-26T14:03:12Z"}`)

	if err := run.Finish(Interrupted, start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	checkRecord(t, run, `{"run_id":"20261226T140312Z-plan","kind":"plan","commit":"c15c54e","attempt":1,`+
		`"status":"interrupted","started_at":"2026-12-26T14:03:12Z","ended_at":"2026-12-26T14:04:12Z"}`)
}

func TestRunIDTaken(t *testing.T) {
	root := t.TempDir()
	for _, want := range []string{"20261226T140312Z-plan", "20261226T140312Z-plan-2", "20261226T140312Z-plan-3"} {
		if run := newRun(t, root); run.ID != want {
			t.Errorf("got ID %s, want %s", run.ID, want)
		}
	}
}

func TestOnlyTheOwnerCanRead(t *testing.T) {
	root := filepath.Join(t.TempDir(), "new", "results")
	run := newRun(t, root)
	if err := run.SaveResults([]terragrunt.Unit{{Name: "app/api", PlanText: "plan", ErrorText: "error"}}, result.PublicSummary{}); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if entry.IsDir() {
			want = 0o700
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %v, want %v", path, info.Mode().Perm(), want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A unit's name comes from Terragrunt and becomes part of a path.
func TestSaveStaysInRunDirectory(t *testing.T) {
	root := t.TempDir()
	run := newRun(t, root)
	if err := run.SaveResults([]terragrunt.Unit{{Name: "../../../../escaped", PlanText: "plan"}}, result.PublicSummary{}); err == nil {
		t.Error("saved a file outside the run directory")
	}
	if _, err := os.Stat(filepath.Join(root, "escaped.txt")); err == nil {
		t.Error("the file exists")
	}
}

// Readers must never find a run without its record, or with only a part of what it saved.
func TestRunsComeAndGoWhole(t *testing.T) {
	root := t.TempDir()
	pr := PullRequest{Number: 7, Head: "abc"}
	good, err := Start(root, result.KindPlan, "abc", &pr, start)
	if err != nil {
		t.Fatal(err)
	}
	if err := good.Finish(Failed, start); err != nil {
		t.Fatal(err)
	}
	stop, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-stop:
				return
			default:
			}
			runs, err := OpenRuns(root, func() time.Time { return start })
			if err != nil {
				t.Error(err)
				return
			}
			for _, run := range runs.Newest(10) {
				if run.Problem != "" {
					t.Errorf("%s looks damaged: %s", run.ID, run.Problem)
					return
				}
			}
			if found, err := FindPlan(root, pr); err != nil || found == nil || found.ID != good.ID {
				t.Errorf("found %v, %v", found, err)
				return
			}
		}
	}()
	for range 300 {
		run, err := Start(root, result.KindPlan, "abc", &pr, start)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(run.SaveLog([]byte("log"), 0), run.Discard()); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	<-watched
	if entries, err := os.ReadDir(filepath.Join(root, "runs")); err != nil || len(entries) != 1 {
		t.Errorf("got %v, %v", entries, err)
	}
}

// Being killed while creating or deleting a run leaves a directory that nobody takes for a run.
func TestLeftoversAreIgnoredAndDeleted(t *testing.T) {
	root := t.TempDir()
	run := newRun(t, root)
	leftover, recent := filepath.Join(root, "runs", ".tmp-1"), filepath.Join(root, "runs", ".tmp-2")
	for _, dir := range []string{leftover, recent} {
		if err := os.CopyFS(dir, os.DirFS(run.Dir)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(leftover, time.Time{}, time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if runs, err := OpenRuns(root, func() time.Time { return start }); err != nil || runs.Len() != 1 {
		t.Errorf("got %v, %v", runs, err)
	}
	newRun(t, root)
	if _, err := os.Stat(leftover); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the leftover is still there: %v", err)
	}
	// Another process could be using this one.
	if _, err := os.Stat(recent); err != nil {
		t.Error(err)
	}
}

// The title is only for readers, so nothing may fail because of it.
func TestTitleIsSavedLaterIfNecessary(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write anywhere")
	}
	run := newRun(t, t.TempDir())
	if err := os.Chmod(run.Dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(run.Dir, 0o700) })
	run.SetTitle("A title")
	if err := os.Chmod(run.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := run.Finish(Failed, start); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(run.Dir, "run.json"))
	if err != nil || !strings.Contains(string(data), `"A title"`) {
		t.Errorf("got %s, %v", data, err)
	}
}

// A reader that opened the old file must still get all of it, so the file must be replaced and not rewritten.
func TestFilesAreReplacedWhole(t *testing.T) {
	run := newRun(t, t.TempDir())
	file, err := os.Open(filepath.Join(run.Dir, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if err := run.Finish(Succeeded, start); err != nil {
		t.Fatal(err)
	}
	old, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(old) || !strings.Contains(string(old), `"running"`) {
		t.Errorf("the open file changed to %q", old)
	}
}

func TestNewFilesAppearWhole(t *testing.T) {
	run := newRun(t, t.TempDir())
	data := bytes.Repeat([]byte("x"), 32<<20)
	saved := make(chan error)
	go func() { saved <- run.SaveLog(data, 0) }()
	for {
		if info, err := os.Stat(filepath.Join(run.Dir, "private/log.txt")); err == nil {
			if info.Size() != int64(len(data)) {
				t.Errorf("the file appeared with %d of %d bytes", info.Size(), len(data))
			}
			break
		}
	}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(filepath.Join(run.Dir, "private")); len(entries) != 1 {
		t.Errorf("temporary files were left: %v", entries)
	}
}

func newRun(t *testing.T, root string) *Run {
	t.Helper()
	run, err := Start(root, result.KindPlan, "c15c54e", nil, start)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func checkRecord(t *testing.T, run *Run, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(run.Dir, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := json.Compact(&got, data); err != nil {
		t.Fatal(err)
	}
	if got.String() != want {
		t.Errorf("got  %s\nwant %s", &got, want)
	}
}

// What a server that was killed left must get an end that readers accept, and nothing else may.
func TestEndOfKilledRuns(t *testing.T) {
	root, now, head := t.TempDir(), time.Now(), strings.Repeat("a", 40)
	start := func(kind result.Kind, pr *PullRequest) *Run {
		t.Helper()
		run, err := Start(root, kind, head[:7], pr, now)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	start(result.KindApply, nil)
	if err := start(result.KindApply, &PullRequest{Head: head}).Finish(Failed, now); err != nil {
		t.Fatal(err)
	}
	plan := start(result.KindPlan, &PullRequest{Number: 1, Head: head})
	complete := start(result.KindApply, &PullRequest{Head: head})
	units := []result.Unit{{Name: "dns", Status: result.Applied}}
	if err := complete.SaveResults(nil, result.Summarise(complete.ID, result.KindApply, 0, head[:7], terragrunt.Versions{}, units)); err != nil {
		t.Fatal(err)
	}
	unended, err := Unended(root)
	if err != nil || len(unended) != 2 {
		t.Fatalf("got %v and error %v, want the plan and the last apply", unended, err)
	}
	for _, run := range unended {
		if err := run.End(result.KilledLate); err != nil {
			t.Fatal(err)
		}
	}
	// Everything was applied and saved, but then it turned out that a state may be lost.
	unsafe := start(result.KindApply, &PullRequest{Head: head})
	if err := unsafe.SaveResults(nil, result.Summarise(unsafe.ID, result.KindApply, 0, head[:7], terragrunt.Versions{}, units)); err != nil {
		t.Fatal(err)
	}
	if err := unsafe.End(result.KilledUnsafely); err != nil {
		t.Fatal(err)
	}
	if summary, err := unsafe.Summary(); err != nil || summary.NotPlanned != result.KilledUnsafely || len(summary.Units) != 1 {
		t.Errorf("got summary %+v and error %v", summary, err)
	}
	if saved := readSaved(t, root, unsafe.ID); saved.Outcome() != WasInterrupted || saved.NotPlanned != result.KilledUnsafely || !saved.unsaved || len(saved.Units) != 1 {
		t.Errorf("got %+v", saved)
	}
	for _, why := range result.ApplyEnds {
		run := start(result.KindApply, &PullRequest{Head: head})
		if err := run.End(why); err != nil {
			t.Fatal(err)
		}
		if saved := readSaved(t, root, run.ID); saved.Outcome() != WasInterrupted || saved.NotPlanned != why || saved.unsaved != (why == result.KilledUnsafely) {
			t.Errorf("%s: got %+v", why, saved)
		}
	}
	// One that was stopped at its time limit has failed.
	tooLong := start(result.KindApply, &PullRequest{Head: head})
	tooLong.MarkUnsaved()
	tooLong.SetNotPlanned(result.KilledUnsafely)
	if err := tooLong.Finish(Failed, now); err != nil {
		t.Fatal(err)
	}
	if saved := readSaved(t, root, tooLong.ID); saved.Outcome() != DidFail || saved.NotPlanned != result.KilledUnsafely || !saved.unsaved {
		t.Errorf("got %+v", saved)
	}
	if saved := readSaved(t, root, plan.ID); saved.Outcome() != WasInterrupted || saved.NotPlanned != "" {
		t.Errorf("got plan %+v", saved)
	}
	if saved := readSaved(t, root, complete.ID); saved.Outcome() != Applied {
		t.Errorf("got apply %+v", saved)
	}
	if left, err := Unended(root); err != nil || len(left) != 0 {
		t.Errorf("got %v and error %v at the end", left, err)
	}
}

func readSaved(t *testing.T, root, id string) *SavedRun {
	t.Helper()
	runs, err := OpenRuns(root, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	run, err := runs.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Problem != "" {
		t.Errorf("%s: %s", id, run.Problem)
	}
	return run
}
