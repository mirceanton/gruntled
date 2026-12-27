package terragrunt

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A plan that isn't saved in full can't be reviewed, so its unit must not count as planned.
func TestPlanThatIsTooLong(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tofu"), []byte("#!/bin/sh\necho 0123456789\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	var used atomic.Int64
	for i, want := range []bool{true, true, false} {
		unit := Unit{Result: Succeeded, Plan: &Plan{}}
		// Two of them fit.
		show(t.Context(), bin, nil, "file", &used, 25, &unit)
		if (unit.Plan != nil) != want || (unit.PlanText != "") != want || strings.Contains(unit.ErrorText, errPlanTooLong.Error()) == want {
			t.Errorf("%d: got %+v", i, unit)
		}
	}
	var none atomic.Int64
	unit := Unit{Result: Succeeded, Plan: &Plan{}}
	show(t.Context(), bin, nil, "file", &none, 5, &unit)
	if unit.Plan != nil || unit.PlanText != "" || unit.ErrorText == "" {
		t.Errorf("got %+v", unit)
	}
}

func TestLongErrors(t *testing.T) {
	oldOne, oldAll := maxErrorText, maxErrorTexts
	maxErrorText, maxErrorTexts = 100, 350
	t.Cleanup(func() { maxErrorText, maxErrorTexts = oldOne, oldAll })
	units := []Unit{{ErrorText: "short"}, {}}
	for range 4 {
		units = append(units, Unit{ErrorText: "first" + strings.Repeat("x", 1000) + "last"})
	}
	limitErrors(units)
	if units[0].ErrorText != "short" || units[1].ErrorText != "" {
		t.Errorf("got %+v", units[:2])
	}
	if text := units[2].ErrorText; !strings.HasPrefix(text, "first") || !strings.HasSuffix(text, "last") || !strings.Contains(text, "gruntled cut 909 bytes") {
		t.Errorf("got %q", text)
	}
	for _, unit := range units[2:] {
		if len(unit.ErrorText) > 200 || !strings.Contains(unit.ErrorText, "gruntled cut") {
			t.Errorf("got %q", unit.ErrorText)
		}
	}
	if text := units[5].ErrorText; strings.Contains(text, "x") {
		t.Errorf("all errors together are too long: %q", text)
	}
}

// Something that a hook started can go on writing after Terragrunt has ended. It must not hold up the run.
func TestLogOfAProcessThatStays(t *testing.T) {
	const leave = "GRUNTLED_TEST_LEAVE_A_PROCESS"
	if os.Getenv(leave) != "" {
		// This is the command below.
		stays := exec.Command("sleep", "10")
		stays.Stdout, stays.SysProcAttr = os.Stdout, &syscall.SysProcAttr{Setpgid: true}
		fmt.Println("before")
		if err := stays.Start(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	var log bytes.Buffer
	start := time.Now()
	cmd := exec.Command(os.Args[0], "-test.run", "^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), leave+"=1")
	if err := runWithLog(cmd, &log); err != nil {
		t.Errorf("got error %v", err)
	}
	if took := time.Since(start); took > 5*time.Second || log.String() != "before\n" {
		t.Errorf("got %q after %v", &log, took)
	}
	if err := runWithLog(exec.Command("sh", "-c", "exit 3"), &log); err == nil {
		t.Error("the exit code is lost")
	}
}
