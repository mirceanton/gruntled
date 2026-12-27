package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// Only the plan of a pull request can say that nothing was planned or that units were removed. Readers don't believe
// anything else that does.
func TestOnlyPlansSayWhatPullRequestsDo(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, kind := range []result.Kind{result.KindPlan, result.KindDrift, result.KindApply} {
		dir := t.TempDir()
		config := Config{
			Repo: dir, Results: filepath.Join(dir, "results"), Scratch: filepath.Join(dir, "scratch"),
			RemovedUnits: []string{"dns"}, LastAttempt: true,
		}
		if err := Fail(t.Context(), config, kind, result.MergeConflict, "details"); err != nil {
			t.Fatal(err)
		}
		config.Excuse = func(error) error { return errors.New("not the project's fault") }
		if _, err := Execute(t.Context(), config, kind); err == nil {
			t.Fatal("it worked without any tools")
		}
		saved, want := "", 1
		files, err := filepath.Glob(filepath.Join(config.Results, "runs", "*", "*.json"))
		for _, file := range files {
			data, readErr := os.ReadFile(file)
			err = errors.Join(err, readErr)
			saved += string(data)
		}
		if err != nil {
			t.Fatal(err)
		}
		if kind == result.KindPlan {
			// Both runs, and the summary of the last attempt.
			want = 3
		}
		if len(files) != want {
			t.Errorf("%s: got files %v, want %d", kind, files, want)
		}
		for _, field := range []string{`"not_planned"`, `"removed_units"`} {
			if strings.Contains(saved, field) != (kind == result.KindPlan) {
				t.Errorf("%s: wrong about %s:\n%s", kind, field, saved)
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

// Anyone who opens a pull request can make a tool print without end. But an apply can print a state that is nowhere else.
func TestLongLogIsCut(t *testing.T) {
	old := maxLog
	maxLog = 2000
	t.Cleanup(func() { maxLog = old })
	bin := t.TempDir()
	const script = "#!/bin/sh\necho first >&2; i=0; while [ $i -lt 2000 ]; do echo line >&2; i=$((i+1)); done; echo last >&2; exit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "terragrunt"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for _, kind := range []result.Kind{result.KindPlan, result.KindDrift, result.KindApply} {
		dir := t.TempDir()
		config := Config{Repo: dir, Results: filepath.Join(dir, "results"), Scratch: filepath.Join(dir, "scratch")}
		if _, err := Execute(t.Context(), config, kind); err == nil {
			t.Fatal("it worked")
		}
		saved, err := store.OpenRuns(config.Results, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		run := saved.Newest(1)[0]
		text, _, err := run.LogEnd(1 << 20)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(text, "first\n") || !strings.Contains(text, "\nlast\n") {
			t.Errorf("%s: the beginning or the end is missing from:\n%s", kind, text)
		}
		cut := strings.Contains(text, fmt.Sprintf("gruntled cut %d bytes here", run.LogCut))
		if want := kind != result.KindApply; cut != want || (run.LogCut > 0) != want || (len(text) < 2200) != want {
			t.Errorf("%s: %d bytes are left, %d were cut, marked: %t", kind, len(text), run.LogCut, cut)
		}
	}
}

func TestShortLog(t *testing.T) {
	old := maxLog
	maxLog = 10
	t.Cleanup(func() { maxLog = old })
	for _, test := range []struct {
		parts      []string
		start, end string
		cut        int64
	}{
		{nil, "", "", 0},
		{[]string{"0123456789"}, "01234", "56789", 0},
		{[]string{"01", "23456", "789"}, "01234", "56789", 0},
		{[]string{"0123456789a"}, "01234", "6789a", 1},
		{[]string{"0123", "456789abc", "d", "efghijklm", "n"}, "01234", "jklmn", 14},
	} {
		var log shortLog
		for _, part := range test.parts {
			if n, err := log.Write([]byte(part)); n != len(part) || err != nil {
				t.Errorf("got %d, %v", n, err)
			}
		}
		text, cut := log.text()
		if cut != test.cut || !strings.HasPrefix(string(text), test.start) || !strings.HasSuffix(string(text), test.end) ||
			cut == 0 && string(text) != test.start+test.end {
			t.Errorf("%q: got %q, %d", test.parts, text, cut)
		}
	}
}
