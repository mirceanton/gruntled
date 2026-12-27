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
	"github.com/mirceanton/gruntled/internal/store"
)

// Every kind of run can be excused, and then leaves nothing. Without the tools, each of them fails.
func TestExcuse(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	problem := errors.New("not the project's fault")
	for _, kind := range []result.Kind{result.KindPlan, result.KindDrift, result.KindApply} {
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

// An apply that has started may have changed something, so nothing can excuse it. Its record stays, and so do its downloads,
// which can hold the only copy of a state.
func TestStartedApplyIsNotExcused(t *testing.T) {
	dir := t.TempDir()
	bin, calls := filepath.Join(dir, "bin"), filepath.Join(dir, "calls")
	for _, path := range []string{bin, calls, filepath.Join(dir, "repo", "dns")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, text := range map[string]string{
		filepath.Join(dir, "repo", "dns", "terragrunt.hcl"): "",
		filepath.Join(bin, "tofu"):                          "#!/bin/sh\nenv >'" + calls + "'/$$\necho OpenTofu v1.13.2\n",
		// Its apply leaves a state that couldn't be saved.
		filepath.Join(bin, "terragrunt"): "#!/bin/sh\nenv >'" + calls + `'/$$
case "$*" in
  --version) echo "terragrunt version v1.2.0" ;;
  find*) echo '[{"type": "unit", "path": "dns"}]' ;;
  *" apply "*)
    while [ "$1" != --download-dir ]; do shift; done
    echo state >"$2/errored.tfstate"
    ;;
esac
`,
	} {
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("ONLY_IN_PROCESS", "1")
	config := Config{
		Repo: filepath.Join(dir, "repo"), Results: filepath.Join(dir, "results"), Scratch: filepath.Join(dir, "scratch"),
		Env:    []string{"PATH=" + os.Getenv("PATH"), "GIVEN=1"},
		Excuse: func(error) error { return errors.New("not the project's fault") },
	}
	outcome, err := Execute(t.Context(), config, result.KindApply)
	if outcome == nil {
		t.Fatal(err)
	}
	// Nobody knows which unit the state belongs to, so it is the run's problem.
	if err == nil || !strings.Contains(err.Error(), "a state couldn't be saved") || len(outcome.Unsaved.Files) != 1 {
		t.Errorf("got error %v and unsaved states %q", err, outcome.Unsaved.Files)
	}
	if outcome.Status != store.Failed || len(outcome.Units) != 1 {
		t.Errorf("got status %s and units %v, want one unit that failed", outcome.Status, outcome.Units)
	}
	if _, err := os.Stat(filepath.Join(outcome.Dir, "summary.json")); err != nil {
		t.Error(err)
	}
	kept, _ := filepath.Glob(filepath.Join(config.Repo, ".terragrunt-cache", "gruntled-apply-*", "errored.tfstate"))
	if len(kept) != 1 {
		t.Errorf("got %d unsaved states, want 1", len(kept))
	}

	envs, _ := filepath.Glob(filepath.Join(calls, "*"))
	if len(envs) < 5 {
		t.Errorf("got %d calls of the tools, want versions, plan, find, apply and find", len(envs))
	}
	for _, file := range envs {
		env, err := os.ReadFile(file)
		if err != nil || !strings.Contains(string(env), "GIVEN=1") || strings.Contains(string(env), "ONLY_IN_PROCESS") {
			t.Errorf("a tool didn't get the given environment (error %v):\n%s", err, env)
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

// A problem with the cleanup makes the run fail, but it doesn't change that every unit was applied.
func TestCleanupFailureAfterFullApply(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can delete everything")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	for _, path := range []string{bin, filepath.Join(dir, "repo", "dns")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, text := range map[string]string{
		filepath.Join(dir, "repo", "dns", "terragrunt.hcl"): "",
		filepath.Join(bin, "tofu"):                          "#!/bin/sh\necho OpenTofu v1.13.2\n",
		filepath.Join(bin, "terragrunt"): `#!/bin/sh
case "$*" in
  --version) echo "terragrunt version v1.2.0" ;;
  find*) echo '[{"type": "unit", "path": "dns"}]' ;;
  *" apply "*)
    while [ $# -gt 0 ]; do
      case "$1" in
        --out-dir) out=$2 ;;
        --report-file) echo '[{"Name": "dns", "Result": "succeeded"}]' >"$2" ;;
      esac
      shift
    done
    mkdir -p "$out/dns" "$out/kept"
    printf ok >"$out/dns/tfplan.tfplan.apply"
    touch "$out/kept/file"
    chmod 500 "$out/kept"
    ;;
esac
`,
	} {
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	config := Config{Repo: filepath.Join(dir, "repo"), Results: filepath.Join(dir, "results"), Scratch: filepath.Join(dir, "scratch")}
	t.Cleanup(func() {
		kept, _ := filepath.Glob(filepath.Join(config.Scratch, "*/apply/applies/kept"))
		for _, path := range kept {
			_ = os.Chmod(path, 0o700)
		}
	})
	outcome, err := Execute(t.Context(), config, result.KindApply)
	if outcome == nil || err == nil {
		t.Fatalf("got outcome %v and error %v", outcome, err)
	}
	if outcome.Status != store.Failed || outcome.Summary.Result != result.Complete {
		t.Errorf("got status %s and result %s", outcome.Status, outcome.Summary.Result)
	}
	summary, err := os.ReadFile(filepath.Join(outcome.Dir, "summary.json"))
	if err != nil || !strings.Contains(string(summary), `"result": "complete"`) {
		t.Errorf("got summary %s and error %v", summary, err)
	}
}

// These errors are printed in public, so they name the setting instead of its path.
func TestUnusableDirectories(t *testing.T) {
	for _, setting := range []string{resultsSetting, scratchSetting} {
		for _, kind := range []result.Kind{result.KindPlan, result.KindApply} {
			p := newProject(t, succeed)
			private := filepath.Join(t.TempDir(), "private")
			if err := os.WriteFile(private, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if setting == resultsSetting {
				p.config.Results = filepath.Join(private, "results")
			} else {
				p.config.Scratch = filepath.Join(private, "scratch")
			}
			_, err := Execute(t.Context(), p.config, kind)
			if err == nil || !strings.HasPrefix(err.Error(), setting+" can't be used: not a directory") || strings.Contains(err.Error(), private) {
				t.Errorf("%s: got error %v", setting, err)
			}
			if setting == resultsSetting {
				continue
			}
			logs, err := filepath.Glob(filepath.Join(p.config.Results, "runs", "*", "private", "log.txt"))
			if err != nil || len(logs) != 1 {
				t.Fatalf("got logs %q and error %v", logs, err)
			}
			if text, err := os.ReadFile(logs[0]); err != nil || !strings.Contains(string(text), private) {
				t.Errorf("the private log doesn't name the directory: %v\n%s", err, text)
			}
		}
	}
}
