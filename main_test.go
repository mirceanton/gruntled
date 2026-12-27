package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/creack/pty"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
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
