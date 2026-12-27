package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/creack/pty"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// The exit codes are in section 10 of docs/design.md.
func TestExitCode(t *testing.T) {
	for _, test := range []struct {
		status store.Status
		result result.Completion
		want   int
	}{
		{store.Succeeded, result.Complete, 0},
		{store.Succeeded, result.Clean, 0},
		{store.Succeeded, result.Drifted, 2},
		{store.Failed, result.Incomplete, 1},
		{store.Interrupted, result.Incomplete, 1},
		// The run's status decides, whatever its result says.
		{store.Failed, result.Clean, 1},
		{store.Failed, result.Drifted, 1},
		{store.Interrupted, result.Drifted, 1},
		{"", result.Complete, 1},
	} {
		outcome := &run.Outcome{Status: test.status, Summary: result.PublicSummary{Result: test.result}}
		if got := exitCode(outcome); got != test.want {
			t.Errorf("%q and %q: got %d, want %d", test.status, test.result, got, test.want)
		}
	}
}

func TestPrintsFullByDefault(t *testing.T) {
	pseudo, terminal, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	reader, pipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(t.TempDir(), "output"))
	if err != nil {
		t.Fatal(err)
	}
	// A character device, like a terminal, but nobody is looking at it.
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*os.File{pseudo, terminal, reader, pipe, file, null} {
		defer func() { _ = f.Close() }()
	}

	for _, test := range []struct {
		name   string
		stdout *os.File
		ci     string
		want   bool
	}{
		{"terminal", terminal, "", true},
		{"terminal, CI=false", terminal, "false", true},
		{"terminal, CI=true", terminal, "true", false},
		{"terminal, CI=1", terminal, "1", false},
		{"pipe", pipe, "", false},
		{"pipe, CI=false", pipe, "false", false},
		{"file", file, "", false},
		{"/dev/null", null, "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("CI", test.ci)
			if got := printsFullByDefault(test.stdout); got != test.want {
				t.Errorf("got %t, want %t", got, test.want)
			}
		})
	}
}

// captureStderr returns what is printed to stderr while do runs.
func captureStderr(t *testing.T, do func()) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = file
	defer func() { os.Stderr = old }()
	do()
	text, err := os.ReadFile(file.Name())
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// The user must not rely on a block that isn't there.
func TestUnrecordedBlock(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		got := captureStderr(t, func() {
			if err := printOutcome(io.Discard, &run.Outcome{Unsaved: terragrunt.Unsaved{Possible: true, Recorded: recorded}}, false); err != nil {
				t.Error(err)
			}
		})
		if strings.Contains(got, "Nothing can be applied until") != recorded || strings.Contains(got, "it may not stop the next apply") == recorded {
			t.Errorf("recorded: %t, printed %q", recorded, got)
		}
	}
}

// failOnce is an output that breaks during the first attempt.
type failOnce struct{ failed bool }

func (w *failOnce) Write(data []byte) (int, error) {
	if !w.failed {
		w.failed = true
		return 0, errors.New("the output is broken")
	}
	return len(data), nil
}

// The exit code is that of the last attempt, so a problem with printing an earlier one doesn't count.
func TestOutputErrorOfEarlierAttempt(t *testing.T) {
	dir := t.TempDir()
	for file, text := range map[string]string{
		"repo/infrastructure/dns/terragrunt.hcl": "",
		"bin/tofu":                               "#!/bin/sh\necho OpenTofu v1.13.2\n",
		"bin/terragrunt": `#!/bin/sh
case "$*" in
  --version) echo "terragrunt version v1.2.0" ;;
  find*) echo '[{"type": "unit", "path": "dns"}]' ;;
  *" apply "*)
    while [ $# -gt 0 ]; do
      case "$1" in --out-dir) out=$2 ;; --report-file) report=$2 ;; esac
      shift
    done
    if ! [ -e '` + dir + `/tried' ]; then touch '` + dir + `/tried'; exit 1; fi
    echo '[{"Name": "dns", "Result": "succeeded"}]' >"$report"
    mkdir -p "$out/dns"
    printf ok >"$out/dns/tfplan.tfplan.apply"
    ;;
esac
`,
	} {
		path := filepath.Join(dir, file)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(text), 0o700)); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range map[string]string{
		"PATH": filepath.Join(dir, "bin") + ":" + os.Getenv("PATH"), "GRUNTLED_RESULTS_DIR": filepath.Join(dir, "results"),
		"GRUNTLED_SCRATCH_DIR": filepath.Join(dir, "scratch"), "GRUNTLED_STATE_DIR": filepath.Join(dir, "state"),
		"GRUNTLED_RETRY_MAX_ATTEMPTS": "2", "GRUNTLED_RETRY_INITIAL_BACKOFF": "1ms",
	} {
		t.Setenv(name, value)
	}
	t.Chdir(filepath.Join(dir, "repo"))
	output := &failOnce{}
	got := captureStderr(t, func() {
		outcome, err := execute(t.Context(), output, result.KindApply, false, new(atomic.Bool))
		if err != nil || exitCode(outcome) != 0 {
			t.Errorf("got outcome %+v and error %v", outcome, err)
		}
	})
	if !output.failed || !strings.Contains(got, "the output is broken") {
		t.Errorf("printed %q", got)
	}
}
