package run

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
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
	// startApply leaves a block like the stand-in does before OpenTofu changes anything. $block is its name.
	startApply = `
		context="$(dirname "$out")/context.json"
		value() { sed -nE "s/.*\"$1\":\"([^\"]*)\".*/\1/p" "$context"; }
		block="$(value State)/blocked/$(value RunID)_1"
		mkdir -p "$(value State)/blocked"
		echo "{\"schema\": 1, \"run_id\": \"$(value RunID)\", \"unit\": \"dns\", \"dir\": \"$(value Dir)\", \"checkout\": \"any\"}" >"$block.json"
		echo THE-OUTPUT >"$block.stdout"
	`
)

// unblock calls Unblock and leaves out where it looked.
func unblock(config Config) error {
	_, err := Unblock(config)
	return err
}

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
	if outcome == nil || outcome.Status != store.Failed || len(outcome.Unsaved.Files) != 1 || p.applies(t) != 1 {
		t.Fatalf("got outcome %+v and error %v after %d applies, want one that failed", outcome, err, p.applies(t))
	}
	file := outcome.Unsaved.Files[0]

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

	if err := unblock(p.config); !errors.As(err, new(*StillUnsavedError)) {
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
	if err := unblock(p.config); err != nil {
		t.Errorf("got error %v although the file is gone", err)
	}
	if err := unblock(p.config); !errors.Is(err, ErrNotBlocked) {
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
	if err := unblock(p.config); !errors.As(err, new(*StillUnsavedError)) {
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

// OpenTofu can fail to write even the recovery file, or something can kill it. Then only the block is left, and what OpenTofu
// printed must stay with it.
func TestStateThatMayBeLostBlocksApplies(t *testing.T) {
	p := newProject(t, fail+`; `+startApply)
	outcome, err := Apply(t.Context(), p.config, quick, func(Attempt) {})
	if outcome == nil || !outcome.Unsaved.Possible || !outcome.Unsaved.Recorded || len(outcome.Unsaved.Files) != 0 || p.applies(t) != 1 {
		t.Fatalf("got outcome %+v and error %v after %d applies", outcome, err, p.applies(t))
	}
	blocks, err := block.List(p.config.State)
	if err != nil || len(blocks) != 1 {
		t.Fatalf("got blocks %+v and error %v, want only that of the apply", blocks, err)
	}
	output := blocks[0].Outputs()[0]
	if text := outcome.Units[0].ErrorText; !strings.Contains(text, "may not have been saved") || !strings.Contains(text, output) {
		t.Errorf("got error text %q, want one that names %s", text, output)
	}
	if log, err := os.ReadFile(outcome.LogFile); err != nil || !strings.Contains(string(log), "THE-OUTPUT") {
		t.Errorf("the log lacks the output that nobody forwarded: %v\n%s", err, log)
	}
	if text, err := os.ReadFile(output); err != nil || string(text) != "THE-OUTPUT\n" {
		t.Errorf("got output %q and error %v", text, err)
	}
	if _, err := Apply(t.Context(), p.config, quick, func(Attempt) {}); !errors.Is(err, ErrBlocked) || p.applies(t) != 1 {
		t.Errorf("got error %v after %d applies", err, p.applies(t))
	}

	// This can be the only copy, so only the user may delete it.
	if err := os.WriteFile(output, []byte("Error: Failed to create local state file\n{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := unblock(p.config); !errors.As(err, new(*StillUnsavedError)) {
		t.Errorf("got error %v although OpenTofu printed a state", err)
	}
	if err := os.Remove(output); err != nil {
		t.Fatal(err)
	}
	if err := unblock(p.config); err != nil {
		t.Error(err)
	}
}

// Something can kill gruntled and OpenTofu at the same time. Nothing but the block is left then.
func TestBlockOfKilledRun(t *testing.T) {
	p := newProject(t, succeed)
	dir := p.config.Repo
	if err := block.Add(p.config.State, block.Block{RunID: "killed", Unit: "dns", Dir: dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(t.Context(), p.config, quick, func(Attempt) {}); !errors.Is(err, ErrBlocked) || p.applies(t) != 0 {
		t.Errorf("got error %v after %d applies", err, p.applies(t))
	}
	if err := unblock(p.config); err != nil {
		t.Error(err)
	}
	if outcome, err := Apply(t.Context(), p.config, quick, func(Attempt) {}); err != nil || outcome.Status != store.Succeeded {
		t.Errorf("got outcome %+v and error %v after gruntled unblock", outcome, err)
	}
}

// Each block has its own checkout. One that isn't resolved keeps applies from starting.
func TestUnblockChecksEveryBlock(t *testing.T) {
	p := newProject(t, succeed)
	other := t.TempDir()
	file := filepath.Join(other, "errored.tfstate")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{other, p.config.Repo} {
		if err := block.Add(p.config.State, block.Block{Dir: dir}); err != nil {
			t.Fatal(err)
		}
	}
	if err := unblock(p.config); !errors.As(err, new(*StillUnsavedError)) {
		t.Errorf("got error %v although a checkout has unsaved state", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}

	running, err := block.Prepare(p.config.State, block.Block{Unit: "dns", Dir: other})
	if err != nil {
		t.Fatal(err)
	}
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	if err := unblock(p.config); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Errorf("got error %v during an apply", err)
	}
	if err := running.Finish(true, false); err != nil {
		t.Fatal(err)
	}
	if err := unblock(p.config); err != nil {
		t.Error(err)
	}
}

// In the server's container nothing says where its state is.
func TestUnblockLooksWhereTheServerDoes(t *testing.T) {
	p := newProject(t, succeed)
	p.config.serverState = t.TempDir()
	if err := block.Add(p.config.serverState, block.Block{Dir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	p.config.Repo = filepath.Join(t.TempDir(), "no-project-here")
	looked, err := Unblock(p.config)
	if err != nil || !slices.Equal(looked, []string{p.config.State, p.config.serverState}) {
		t.Errorf("looked in %q and got error %v", looked, err)
	}
	if err := unblock(p.config); !errors.Is(err, ErrNotBlocked) {
		t.Errorf("got error %v, want one that says that nothing is blocked", err)
	}
}

// The first attempt can leave files that aren't committed. The commit is still the same.
func TestEveryAttemptHasTheCommit(t *testing.T) {
	p := newProject(t, `touch leftover; `+fail)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", p.config.Repo, "-c", "user.name=a", "-c", "user.email=a@localhost"}, args...)...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, output)
		}
	}
	git("init", "--quiet")
	git("add", ".")
	git("commit", "--quiet", "--message=test")
	var commits []string
	_, _ = Apply(t.Context(), p.config, quick, func(a Attempt) { commits = append(commits, a.Outcome.Summary.Commit) })
	if len(commits) != 3 || commits[0] == "" || commits[1] != commits[0] || commits[2] != commits[0] {
		t.Errorf("got commits %q", commits)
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
	// What can't be read could say that applies are blocked. Where it is only belongs in the private log.
	if _, err := Execute(t.Context(), p.config, result.KindApply); !errors.Is(err, ErrBlocked) || strings.Contains(err.Error(), filepath.Dir(p.config.State)) || p.applies(t) != 1 {
		t.Errorf("got error %v after %d applies", err, p.applies(t))
	}
	if err := unblock(p.config); err == nil || errors.Is(err, ErrNotBlocked) {
		t.Errorf("got error %v", err)
	}
	logs, err := filepath.Glob(filepath.Join(p.config.Results, "runs", "*", "private", "log.txt"))
	if err != nil || len(logs) != 2 {
		t.Fatalf("got logs %q and error %v", logs, err)
	}
	if text, err := os.ReadFile(logs[1]); err != nil || !strings.Contains(string(text), "not a directory") {
		t.Errorf("the log doesn't say what is wrong: %v\n%s", err, text)
	}
}

// The state can be gone with the old checkout, so nothing in a new one says that it was recovered.
func TestUnblockInNewCheckout(t *testing.T) {
	p := newProject(t, loseState)
	_, _ = Execute(t.Context(), p.config, result.KindApply)
	old := p.config.Repo + "-old"
	if err := errors.Join(os.Rename(p.config.Repo, old), os.MkdirAll(filepath.Join(p.config.Repo, "dns"), 0o700)); err != nil {
		t.Fatal(err)
	}
	if err := unblock(p.config); !errors.As(err, new(*UnresolvableError)) {
		t.Errorf("got error %v, want one about the checkout", err)
	}
	// The old one can have another path, like in a container.
	moved := p.config
	moved.Repo = old
	files, err := terragrunt.UnsavedState(old)
	if err != nil || len(files) != 1 {
		t.Fatalf("got files %q and error %v", files, err)
	}
	if err := unblock(moved); !errors.As(err, new(*StillUnsavedError)) {
		t.Errorf("got error %v although the state is still there", err)
	}
	if err := errors.Join(os.Remove(files[0]), unblock(moved)); err != nil {
		t.Error(err)
	}
}

// A hook of any plan can leave a state too, and nothing about that is temporary.
func TestUnsavedStateOfAHookBlocksApplies(t *testing.T) {
	old := maxLog
	maxLog = 2000
	t.Cleanup(func() { maxLog = old })
	const long = `i=0; while [ $i -lt 200 ]; do echo "a line that is long enough"; i=$((i+1)); done; `
	for name, test := range map[string]struct {
		hook  string
		kinds []result.Kind
	}{
		"found":         {`echo state >"$downloads/errored.tfstate"`, []result.Kind{result.KindPlan, result.KindApply}},
		"search failed": {`mkdir "$downloads/closed"; chmod 0 "$downloads/closed"`, []result.Kind{result.KindApply}},
		// Other plans can't tell it from an old one, and the next apply finds it.
		"in the source": {`echo state >errored.tfstate`, []result.Kind{result.KindApply}},
		"no file":       {long + `echo "Error: Failed to persist state to backend"; ` + long, []result.Kind{result.KindPlan, result.KindApply}},
		"printed": {long + `printf "Error: Failed to create local"; sleep 0.2; echo " state file"; ` + long,
			[]result.Kind{result.KindPlan, result.KindDrift, result.KindApply}},
	} {
		for _, kind := range test.kinds {
			t.Run(name+" "+string(kind), func(t *testing.T) {
				if os.Getuid() == 0 && name == "search failed" {
					t.Skip("root can search everything")
				}
				p := newProject(t, succeed)
				replace(t, filepath.Join(filepath.Dir(p.config.Repo), "bin", "terragrunt"), "  *\" apply \"*)", `  *" plan "*)
    while [ "$1" != --download-dir ]; do shift; done
    downloads=$2
    `+test.hook+` ;;
  *" apply "*)`)
				excused := false
				p.config.Excuse = func(error) error { excused = true; return errors.New("excused") }
				attempts := 1
				var err error
				if kind == result.KindApply {
					attempts = 0
					_, err = Apply(t.Context(), p.config, quick, func(Attempt) { attempts++ })
				} else {
					_, err = Execute(t.Context(), p.config, kind)
				}
				if !errors.Is(err, terragrunt.ErrUnsavedByHook) || attempts != 1 || p.applies(t) != 0 || excused {
					t.Errorf("got error %v after %d attempts, excused: %t", err, attempts, excused)
				}
				if blocks, err := block.List(p.config.State); err != nil || len(blocks) != 1 {
					t.Errorf("got blocks %+v and error %v, want one", blocks, err)
				}
				_ = exec.Command("chmod", "-R", "700", p.config.Repo).Run()
				if _, err := Execute(t.Context(), p.config, result.KindApply); !errors.Is(err, ErrBlocked) {
					t.Errorf("got error %v from the next apply", err)
				}
			})
		}
	}
}

// If a hook of the apply itself loses a state without leaving a file, only the log says so.
func TestLostStateOfAnApplysHook(t *testing.T) {
	p := newProject(t, succeed)
	replace(t, filepath.Join(filepath.Dir(p.config.Repo), "bin", "terragrunt"), "  *\" apply \"*)", `  *" apply "*)
    echo "Error: Failed to save state"`)
	outcome, err := Execute(t.Context(), p.config, result.KindApply)
	if outcome == nil || err == nil || !outcome.Unsaved.Possible || !outcome.Unsaved.Recorded || outcome.Status != store.Failed {
		t.Errorf("got outcome %+v and error %v", outcome, err)
	}
	if _, err := Execute(t.Context(), p.config, result.KindApply); !errors.Is(err, ErrBlocked) {
		t.Errorf("got error %v from the next apply", err)
	}
}

// Without a record, gruntled unblock must not say that applies aren't blocked.
func TestUnblockFindsUnrecordedStateOfAServer(t *testing.T) {
	work := t.TempDir()
	t.Setenv("GRUNTLED_WORK_DIR", work)
	config, err := ConfigFromEnv(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config.serverState = ""
	file := filepath.Join(work, "plan", "infrastructure", "errored.tfstate")
	if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := unblock(config); !errors.As(err, new(*StillUnsavedError)) {
		t.Errorf("got error %v", err)
	}
}

// A server can be killed before it has a record of what a plan left.
func TestStateInTheWorkDirectoryBlocksApplies(t *testing.T) {
	p := newProject(t, succeed)
	p.config.WorkDir = filepath.Dir(p.config.Repo)
	file := filepath.Join(p.config.WorkDir, "unsaved-state", "pr-1", "hash", "errored.tfstate")
	if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	if _, err := Execute(t.Context(), p.config, result.KindApply); !errors.Is(err, ErrBlocked) || p.applies(t) != 0 {
		t.Errorf("got error %v", err)
	}
	if blocks, err := block.List(p.config.State); err != nil || len(blocks) != 1 || !blocks[0].IsHere(p.config.WorkDir) {
		t.Errorf("got blocks %+v and error %v", blocks, err)
	}
}

func replace(t *testing.T, file, old, with string) {
	t.Helper()
	text, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(text), old) {
		t.Fatalf("%s lacks %q: %v", file, old, err)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(string(text), old, with, 1)), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestUnblockNeedsTheCheckout(t *testing.T) {
	p := newProject(t, loseState)
	_, _ = Execute(t.Context(), p.config, result.KindApply)
	elsewhere := p.config
	elsewhere.Repo = t.TempDir()
	// The block says where to look, so this works from anywhere.
	if err := unblock(elsewhere); !errors.As(err, new(*StillUnsavedError)) {
		t.Errorf("got error %v in another directory", err)
	}
	if err := os.Rename(p.config.Repo, p.config.Repo+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := unblock(elsewhere); err == nil {
		t.Error("it cleared the block although it couldn't look into the checkout")
	}
	elsewhere.Repo = filepath.Join(elsewhere.Repo, "missing")
	elsewhere.State = t.TempDir()
	if err := unblock(elsewhere); err == nil || errors.Is(err, ErrNotBlocked) {
		t.Errorf("got error %v without a project", err)
	}
}

func TestSignals(t *testing.T) {
	for _, when := range []string{"during the attempt", "during the wait"} {
		p := newProject(t, fail)
		ctx, cancel := context.WithCancel(t.Context())
		if when == "during the attempt" {
			p.config.Applying = func() error { cancel(); return nil }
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

// Whoever recovers the state needs the logs of these runs, however long that takes.
func TestCleanupKeepsWhatABlockNeeds(t *testing.T) {
	p := newProject(t, loseState)
	kept := make(map[string]bool)
	for range 2 {
		// The second one is only blocked.
		_, _ = Apply(t.Context(), p.config, quick, func(Attempt) {})
	}
	// Someone deletes the block, so the next run finds the file by itself.
	if err := os.RemoveAll(p.config.State); err != nil {
		t.Fatal(err)
	}
	_, _ = Apply(t.Context(), p.config, quick, func(Attempt) {})
	runs, err := store.OpenRuns(p.config.Results, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	for run := range runs.Of(0) {
		log, _, err := run.LogEnd(1 << 20)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(log, "Applies are blocked since run") {
			kept[run.ID] = true
		}
	}
	if len(kept) != 2 {
		t.Fatalf("got runs %v, want the one that lost the state and the one that found it", kept)
	}
	// These are the last ones with their outcome.
	for _, status := range []store.Status{store.Failed, store.RunBlocked} {
		run, err := store.Start(p.config.Results, result.KindApply, "", nil, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := run.Finish(status, time.Now().Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	const later = 1000 * 24 * time.Hour
	history := store.NewHistory(p.config.Results, func() (time.Time, time.Duration) { return time.Now().Add(later), later })
	if deleted, problems, _ := history.Prune(t.Context(), store.Retention{Applies: time.Hour, Others: time.Hour}, store.OpenPullRequests{Known: true}); deleted != 1 {
		t.Errorf("deleted %d runs with problems %v, want only the one that was blocked", deleted, problems)
	}
	for id := range kept {
		if _, err := os.Stat(filepath.Join(p.config.Results, "runs", id, "private", "log.txt")); err != nil {
			t.Error(err)
		}
	}
	if blocks, err := block.List(p.config.State); err != nil || len(blocks) != 1 {
		t.Errorf("got blocks %+v and error %v", blocks, err)
	}
}

// On a full volume, the end of an apply can only be saved once something was deleted.
func TestSpaceIsMadeBeforeTheEndIsSaved(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write everywhere")
	}
	p := newProject(t, succeed)
	runs := filepath.Join(p.config.Results, "runs")
	var dir string
	p.config.Started = func(id string) { dir = filepath.Join(runs, id) }
	p.config.Applying = func() error { return os.Chmod(dir, 0o500) }
	p.config.MakeSpace = func() { _ = os.Chmod(dir, 0o700) }
	p.config.Unsaved = func(*store.Run) { t.Error("something wasn't saved") }
	outcome, err := Execute(t.Context(), p.config, result.KindApply)
	if err != nil || outcome.Status != store.Succeeded {
		t.Errorf("got outcome %+v and error %v", outcome, err)
	}
}

// Otherwise a crash couldn't be told from one before the apply.
func TestNothingIsAppliedIfThatCannotBeRecorded(t *testing.T) {
	p := newProject(t, succeed)
	p.config.Applying = func() error { return errors.New("full") }
	if _, err := Execute(t.Context(), p.config, result.KindApply); err == nil || p.applies(t) != 0 {
		t.Errorf("got error %v after %d applies", err, p.applies(t))
	}
}

// Without the directory, nobody knows what was in it.
func TestRiskOfAMissingDirectory(t *testing.T) {
	if risk, err := FindRisk(t.TempDir(), filepath.Join(t.TempDir(), "gone")); err == nil {
		t.Errorf("got %+v without an error", risk)
	}
}

// The server deletes the checkout of a plan whenever it likes, also right after Unblock has seen that it exists.
func TestUnblockWhileACheckoutIsDeleted(t *testing.T) {
	t.Cleanup(func() { searchToUnblock = terragrunt.UnsavedState })
	for _, test := range []struct {
		name string
		// during changes the checkout before it is searched.
		during func(checkout string) error
		want   string
	}{
		{"deleted", os.RemoveAll, ""},
		{"unreadable", func(checkout string) error { return os.Chmod(checkout, 0) }, "not every directory can be searched"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "unreadable" && os.Getuid() == 0 {
				t.Skip("root can read everything")
			}
			p := newProject(t, succeed)
			work := t.TempDir()
			checkout := filepath.Join(work, "plan")
			if err := os.Mkdir(checkout, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(checkout, 0o700) })
			p.config.Repo, p.config.WorkingDir = checkout, "."
			if err := block.Add(p.config.State, block.Block{Dir: work, Checkout: block.AnyCheckout}); err != nil {
				t.Fatal(err)
			}
			searchToUnblock = func(dir string) ([]string, error) {
				if dir == checkout {
					if err := test.during(checkout); err != nil {
						t.Fatal(err)
					}
				}
				return terragrunt.UnsavedState(dir)
			}
			err := unblock(p.config)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Errorf("got error %v, want %q", err, test.want)
			}
		})
	}
}
