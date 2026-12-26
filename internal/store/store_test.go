package store

import (
	"bytes"
	"encoding/json"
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
	go func() { saved <- run.SaveLog(data) }()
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
