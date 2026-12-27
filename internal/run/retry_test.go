package run

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

func TestRetryFromEnv(t *testing.T) {
	const attempts, first, longest = "GRUNTLED_RETRY_MAX_ATTEMPTS", "GRUNTLED_RETRY_INITIAL_BACKOFF", "GRUNTLED_RETRY_MAX_BACKOFF"
	for _, test := range []struct {
		name string
		env  map[string]string
		want Retry
		// wantErr is the variable that the error must name.
		wantErr string
	}{
		{"defaults", nil, Retry{3, time.Minute, 15 * time.Minute}, ""},
		{"all set", map[string]string{attempts: "5", first: "2s", longest: "1h"}, Retry{5, 2 * time.Second, time.Hour}, ""},
		{"no retry", map[string]string{attempts: "1"}, Retry{1, time.Minute, 15 * time.Minute}, ""},
		{"no attempt", map[string]string{attempts: "0"}, Retry{}, attempts},
		{"not a number", map[string]string{attempts: "many"}, Retry{}, attempts},
		{"no unit", map[string]string{first: "5"}, Retry{}, first},
		{"no wait", map[string]string{first: "0s"}, Retry{}, first},
		{"negative", map[string]string{longest: "-1m"}, Retry{}, longest},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, name := range []string{attempts, first, longest} {
				t.Setenv(name, test.env[name])
			}
			got, err := RetryFromEnv()
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Errorf("got error %v, want one about %s", err, test.wantErr)
				}
			} else if err != nil || got != test.want {
				t.Errorf("got %v and error %v, want %v", got, err, test.want)
			}
		})
	}
}

// project is a repo with one unit and stand-ins for the tools.
type project struct {
	config Config
	// calls has one file for each apply.
	calls string
}

// newProject returns a project whose applies run a shell script. $downloads, $out and $report are what Terragrunt was given,
// and $call is the number of the apply.
func newProject(t *testing.T, apply string) project {
	t.Helper()
	dir := t.TempDir()
	bin, calls := filepath.Join(dir, "bin"), filepath.Join(dir, "calls")
	for _, path := range []string{bin, calls, filepath.Join(dir, "repo", "dns")} {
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
        --download-dir) downloads=$2 ;;
        --out-dir) out=$2 ;;
        --report-file) report=$2 ;;
      esac
      shift
    done
    call=$(($(ls '` + calls + `' | wc -l) + 1))
    touch '` + calls + `'/$call
    ` + apply + `
    ;;
esac
`,
	} {
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	return project{calls: calls, config: Config{
		Repo: filepath.Join(dir, "repo"), Results: filepath.Join(dir, "results"), Scratch: filepath.Join(dir, "scratch"),
		State: filepath.Join(dir, "state"),
	}}
}

func (p project) applies(t *testing.T) int {
	t.Helper()
	calls, err := os.ReadDir(p.calls)
	if err != nil {
		t.Fatal(err)
	}
	return len(calls)
}

const (
	succeed = `echo '[{"Name": "dns", "Result": "succeeded"}]' >"$report"; mkdir -p "$out/dns"; printf ok >"$out/dns/tfplan.tfplan.apply"`
	fail    = `echo '[{"Name": "dns", "Result": "failed"}]' >"$report"`
	// loseState leaves state that couldn't be saved.
	loseState = fail + `; mkdir "$downloads/dns"; echo state >"$downloads/dns/errored.tfstate"`
)

// quick waits so little that nobody notices.
var quick = Retry{Attempts: 3, First: time.Millisecond, Longest: time.Millisecond}

// The waits come from section 9 of docs/design.md.
func TestWaits(t *testing.T) {
	for _, test := range []struct {
		retry Retry
		want  []time.Duration
	}{
		{Retry{3, time.Minute, 15 * time.Minute}, []time.Duration{time.Minute, 2 * time.Minute, 0}},
		{Retry{7, time.Minute, 15 * time.Minute}, []time.Duration{
			time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute, 0}},
		{Retry{3, time.Hour, time.Minute}, []time.Duration{time.Minute, time.Minute, 0}},
		{Retry{1, time.Minute, time.Hour}, []time.Duration{0}},
	} {
		// The run fails before it starts, because there is no directory to save it in.
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		synctest.Test(t, func(t *testing.T) {
			var waits []time.Duration
			start := time.Now()
			_, err := Apply(t.Context(), Config{Repo: filepath.Dir(file), Results: file}, test.retry, func(a Attempt) {
				if a.Number != len(waits)+1 {
					t.Errorf("attempt %d has number %d", len(waits)+1, a.Number)
				}
				waits = append(waits, a.Wait)
			})
			if err == nil || !slices.Equal(waits, test.want) {
				t.Errorf("got waits %v and error %v, want %v", waits, err, test.want)
			}
			var total time.Duration
			for _, wait := range test.want {
				total += wait
			}
			if took := time.Since(start); took != total {
				t.Errorf("it took %v, want %v", took, total)
			}
		})
	}
}

func TestApplyIsRetried(t *testing.T) {
	p := newProject(t, `if [ $call -lt 2 ]; then `+fail+`; else `+succeed+`; fi`)
	outcome, err := Apply(t.Context(), p.config, quick, func(Attempt) {})
	if err != nil || outcome.Status != store.Succeeded || p.applies(t) != 2 {
		t.Fatalf("got outcome %+v and error %v after %d applies", outcome, err, p.applies(t))
	}
	runs, err := store.OpenRuns(p.config.Results, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for run := range runs.Of(0) {
		got = append(got, string(run.Outcome())+" "+string(rune('0'+run.Attempt)))
	}
	if want := []string{"Applied 2", "Failed 1"}; !slices.Equal(got, want) {
		t.Errorf("got runs %q, want %q", got, want)
	}
}

// Another attempt with a state that wasn't saved would create resources a second time.
func TestUnsavedStateBlocksApplies(t *testing.T) {
	p := newProject(t, loseState)
	outcome, err := Apply(t.Context(), p.config, quick, func(Attempt) {})
	if outcome == nil || outcome.Status != store.Failed || len(outcome.Unsaved) != 1 || p.applies(t) != 1 {
		t.Fatalf("got outcome %+v and error %v after %d applies, want one that failed", outcome, err, p.applies(t))
	}
	file := outcome.Unsaved[0]

	for range 2 {
		if _, err := Apply(t.Context(), p.config, quick, func(Attempt) {}); !errors.Is(err, ErrBlocked) || strings.Contains(err.Error(), file) {
			t.Errorf("got error %v, want one that says that applies are blocked, without the file", err)
		}
	}
	if p.applies(t) != 1 {
		t.Error("it applied although a state wasn't saved")
	}
	runs, err := store.OpenRuns(p.config.Results, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	newest := runs.Newest(1)[0]
	if log, _, err := newest.LogEnd(1000); newest.Outcome() != store.WasBlocked || !strings.Contains(log, file) {
		t.Errorf("got outcome %s and log %q with error %v", newest.Outcome(), log, err)
	}
	if _, err := Execute(t.Context(), p.config, result.KindDrift); errors.Is(err, ErrBlocked) {
		t.Error("a drift check changes nothing, so it must not be blocked")
	}

	if err := Unblock(p.config); !errors.As(err, new(*StillUnsavedError)) {
		t.Errorf("got error %v although the file still exists", err)
	}
	if text, err := os.ReadFile(file); err != nil || string(text) != "state\n" {
		t.Errorf("the recovery file is gone: %q %v", text, err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	// Someone has to say that the state was recovered. That the file is gone doesn't prove it.
	if _, err := Apply(t.Context(), p.config, quick, func(Attempt) {}); !errors.Is(err, ErrBlocked) {
		t.Errorf("got error %v before gruntled unblock", err)
	}
	if err := Unblock(p.config); err != nil {
		t.Errorf("got error %v although the file is gone", err)
	}
	if err := Unblock(p.config); !errors.Is(err, ErrNotBlocked) {
		t.Errorf("got error %v, want one that says that nothing is blocked", err)
	}
	_, _ = Execute(t.Context(), p.config, result.KindApply)
	if p.applies(t) != 2 {
		t.Error("applies are still blocked")
	}
}

// If gruntled is killed before it has saved the block, the file itself must be enough.
func TestRecoveryFileBlocksWithoutBlock(t *testing.T) {
	p := newProject(t, succeed)
	dir := filepath.Join(p.config.Repo, ".terragrunt-cache", "gruntled-apply-1", "dns")
	file := filepath.Join(dir, "errored.tfstate")
	if err := errors.Join(os.MkdirAll(dir, 0o700), os.WriteFile(file, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := Unblock(p.config); !errors.As(err, new(*StillUnsavedError)) {
		t.Errorf("got error %v, want one about the file", err)
	}
	if _, err := Apply(t.Context(), p.config, quick, func(Attempt) {}); !errors.Is(err, ErrBlocked) || p.applies(t) != 0 {
		t.Errorf("got error %v after %d applies", err, p.applies(t))
	}
	// Now it is recorded, so deleting the file doesn't clear it.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(t.Context(), p.config, quick, func(Attempt) {}); !errors.Is(err, ErrBlocked) || p.applies(t) != 0 {
		t.Errorf("got error %v after %d applies", err, p.applies(t))
	}
}

// OpenTofu can fail to write even the recovery file, or something can kill it. The stand-in leaves a marker then.
func TestStateThatMayBeLostBlocksApplies(t *testing.T) {
	p := newProject(t, fail+`; mkdir -p "$out/dns"; touch "$out/dns/tfplan.tfplan.unsaved"`)
	outcome, err := Apply(t.Context(), p.config, quick, func(Attempt) {})
	if outcome == nil || !outcome.MayBeUnsaved || len(outcome.Unsaved) != 0 || p.applies(t) != 1 {
		t.Fatalf("got outcome %+v and error %v after %d applies", outcome, err, p.applies(t))
	}
	if !strings.Contains(outcome.Units[0].ErrorText, "may not have been saved") {
		t.Errorf("got error text %q", outcome.Units[0].ErrorText)
	}
	if _, err := Apply(t.Context(), p.config, quick, func(Attempt) {}); !errors.Is(err, ErrBlocked) || p.applies(t) != 1 {
		t.Errorf("got error %v after %d applies", err, p.applies(t))
	}
	if err := Unblock(p.config); err != nil {
		t.Error(err)
	}
}

// Without the block, only the file could stop the next apply. So nothing is retried, and the user must know.
func TestBlockThatCannotBeSaved(t *testing.T) {
	p := newProject(t, loseState+`; touch "$TEST_STATE"`)
	t.Setenv("TEST_STATE", p.config.State)
	_, err := Apply(t.Context(), p.config, quick, func(Attempt) {})
	if err == nil || !strings.Contains(err.Error(), "can't record that applies are blocked") || p.applies(t) != 1 {
		t.Errorf("got error %v after %d applies", err, p.applies(t))
	}
	// What can't be read could say that applies are blocked.
	if _, err := Execute(t.Context(), p.config, result.KindApply); !errors.Is(err, ErrBlocked) || p.applies(t) != 1 {
		t.Errorf("got error %v after %d applies", err, p.applies(t))
	}
	if err := Unblock(p.config); err == nil || errors.Is(err, ErrNotBlocked) {
		t.Errorf("got error %v", err)
	}
}

// OpenTofu prints a state that it can't save anywhere, so the log can be the only copy.
func TestLogWithStateIsKept(t *testing.T) {
	for _, unsaved := range []bool{true, false} {
		mark := ""
		if unsaved {
			mark = `mkdir -p "$out/dns"; touch "$out/dns/tfplan.tfplan.unsaved"; `
		}
		p := newProject(t, fail+`; `+mark+`echo THE-STATE; rm -r "$TEST_RESULTS/runs"; touch "$TEST_RESULTS/runs"`)
		t.Setenv("TEST_RESULTS", p.config.Results)
		if _, err := Execute(t.Context(), p.config, result.KindApply); err == nil {
			t.Error("got no error although the log couldn't be saved")
		}
		logs, _ := filepath.Glob(filepath.Join(p.config.Scratch, "*", "log.txt"))
		if (len(logs) == 1) != unsaved {
			t.Errorf("got logs %q, unsaved state: %t", logs, unsaved)
		}
		if unsaved && len(logs) == 1 {
			if text, err := os.ReadFile(logs[0]); err != nil || !strings.Contains(string(text), "THE-STATE") {
				t.Errorf("got log %q and error %v", text, err)
			}
		}
	}
}

func TestUnblockNeedsTheCheckout(t *testing.T) {
	p := newProject(t, loseState)
	_, _ = Execute(t.Context(), p.config, result.KindApply)
	elsewhere := p.config
	elsewhere.Repo = t.TempDir()
	// The block says where to look, so this works from anywhere.
	if err := Unblock(elsewhere); !errors.As(err, new(*StillUnsavedError)) {
		t.Errorf("got error %v in another directory", err)
	}
	if err := os.Rename(p.config.Repo, p.config.Repo+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := Unblock(elsewhere); err == nil {
		t.Error("it cleared the block although it couldn't look into the checkout")
	}
	elsewhere.Repo = filepath.Join(elsewhere.Repo, "missing")
	elsewhere.State = t.TempDir()
	if err := Unblock(elsewhere); err == nil || errors.Is(err, ErrNotBlocked) {
		t.Errorf("got error %v without a project", err)
	}
}

func TestSignals(t *testing.T) {
	for _, when := range []string{"during the attempt", "during the wait"} {
		p := newProject(t, fail)
		ctx, cancel := context.WithCancel(t.Context())
		if when == "during the attempt" {
			p.config.Applying = cancel
		}
		start := time.Now()
		_, err := Apply(ctx, p.config, Retry{Attempts: 3, First: time.Hour, Longest: time.Hour}, func(a Attempt) {
			if (a.Wait == 0) != (when == "during the attempt") {
				t.Errorf("%s: got wait %v", when, a.Wait)
			}
			cancel()
		})
		if err == nil || !strings.Contains(err.Error(), "interrupted") || time.Since(start) > time.Minute || p.applies(t) > 1 {
			t.Errorf("%s: got error %v after %d applies", when, err, p.applies(t))
		}
	}
}

// Nothing is left to apply, so another attempt couldn't repair anything.
func TestNoRetryAfterFullApply(t *testing.T) {
	p := newProject(t, succeed+`; mkdir -p "$downloads"; chmod 500 "$(dirname "$downloads")"`)
	if os.Getuid() == 0 {
		t.Skip("root can delete everything")
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(p.config.Repo, ".terragrunt-cache"), 0o700) })
	outcome, err := Apply(t.Context(), p.config, quick, func(Attempt) {})
	if outcome == nil || err == nil || outcome.Summary.Result != result.Complete || p.applies(t) != 1 {
		t.Errorf("got outcome %+v and error %v after %d applies", outcome, err, p.applies(t))
	}
}
