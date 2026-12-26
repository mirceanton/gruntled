package run

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
)

// Every kind of run can be excused, and then leaves nothing. Without the tools, each of them fails.
func TestExcuse(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	problem := errors.New("not the project's fault")
	for _, kind := range []result.Kind{result.KindPlan, result.KindDrift} {
		for _, excused := range []error{nil, problem} {
			var asked error
			dir := t.TempDir()
			config := Config{
				Repo: dir, Results: filepath.Join(dir, "results"), Scratch: filepath.Join(dir, "scratch"),
				Excuse: func(failure error) error {
					asked = failure
					return excused
				},
			}
			_, err := Execute(t.Context(), config, kind)
			if err == nil || asked == nil || errors.Is(err, problem) != (excused != nil) {
				t.Errorf("%s: got error %v after an excuse for %v", kind, err, asked)
			}
			runs, err := os.ReadDir(filepath.Join(config.Results, "runs"))
			if err != nil || (len(runs) == 0) != (excused != nil) {
				t.Errorf("%s, excused: %v: got runs %v and error %v", kind, excused, runs, err)
			}
		}
	}
}

// A run that was stopped from outside is worth repeating. One that took too long would take too long again, and nothing
// excuses it.
func TestStoppedRuns(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	late, cancel := context.WithDeadline(t.Context(), time.Now())
	defer cancel()
	for _, test := range []struct {
		ctx     context.Context
		status  string
		tooLong bool
	}{{cancelled, "interrupted", false}, {late, "failed", true}} {
		dir := t.TempDir()
		config := Config{
			Repo: dir, Results: filepath.Join(dir, "results"), Scratch: filepath.Join(dir, "scratch"),
			Excuse: func(error) error { return errors.New("not the project's fault") },
		}
		if _, err := Execute(test.ctx, config, result.KindPlan); err == nil || errors.Is(err, ErrTimeLimit) != test.tooLong {
			t.Errorf("%s: got error %v", test.status, err)
		}
		files, err := filepath.Glob(filepath.Join(config.Results, "runs", "*", "run.json"))
		if err != nil || len(files) != 1 {
			t.Fatalf("%s: got runs %v and error %v", test.status, files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		var record struct{ Status string }
		if err := json.Unmarshal(data, &record); err != nil || record.Status != test.status {
			t.Errorf("got status %q, want %q: %v", record.Status, test.status, err)
		}
		log, err := os.ReadFile(filepath.Join(filepath.Dir(files[0]), "private", "log.txt"))
		if err != nil || strings.Contains(string(log), ErrTimeLimit.Error()) != test.tooLong {
			t.Errorf("%s: got log %q and error %v", test.status, log, err)
		}
	}
}
