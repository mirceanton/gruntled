package run

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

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
