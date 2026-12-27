package terragrunt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// This is what OpenTofu 1.13.2 prints about a lock in S3.
const heldLock = `
Error: Failed to unlock state: lock id "gruntled-asks" from s3 does not match existing lock
Lock Info:
  ID:        2507a5a7-b038-38a1-d98d-451f58508d03
  Path:      states/dns/terraform.tfstate
  Operation: OperationTypeApply
  Who:       root@runner
  Version:   1.13.2
  Created:   2026-12-27 22:58:42.128985221 +0000 UTC
  Info:      

`

func TestLeftLock(t *testing.T) {
	at := time.Date(2026, 12, 27, 22, 58, 42, 0, time.UTC)
	left := LeftLocks{RunID: "run", Identity: "root@runner", From: at.Add(-time.Minute), Until: at.Add(time.Minute), Units: []string{"dns"}}
	for _, test := range []struct {
		name   string
		text   string
		change func(*LeftLocks)
		ours   bool
	}{
		{"ours", heldLock, nil, true},
		{"nobody holds it", "\nError: Failed to unlock state: failed to retrieve s3 lock info: NoSuchKey\n", nil, false},
		{"someone else", strings.Replace(heldLock, "root@runner", "root@runner-2", 1), nil, false},
		{"a name that isn't known", strings.Replace(heldLock, "root@runner", "", 1), func(l *LeftLocks) { l.Identity = "" }, false},
		{"from before the run", heldLock, func(l *LeftLocks) { l.From = at.Add(time.Second) }, false},
		{"from after the crash", heldLock, func(l *LeftLocks) { l.Until = at }, false},
		{"a unit that the run didn't get to", heldLock, func(l *LeftLocks) { l.Units = []string{"network"} }, false},
		{"another command", strings.Replace(heldLock, "OperationTypeApply", "OperationTypePlan", 1), nil, false},
		{"no time", strings.Replace(heldLock, "2026-12-27 22:58:42.128985221 +0000 UTC", "yesterday", 1), nil, false},
		{"two locks", heldLock + heldLock, nil, false},
		{"an ID that is an argument", strings.Replace(heldLock, "2507a5a7", "-force", 1), nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			left := left
			if test.change != nil {
				test.change(&left)
			}
			id, run := leftLock(test.text, "dns", []LeftLocks{{}, left})
			if ours := id != ""; ours != test.ours || ours && (id != "2507a5a7-b038-38a1-d98d-451f58508d03" || run != "run") {
				t.Errorf("got ID %q of run %q, want it: %t", id, run, test.ours)
			}
		})
	}
}

// Only a backend whose answers are known is asked, and only about a unit that may have a lock.
func TestClearLeftLock(t *testing.T) {
	left := []LeftLocks{{RunID: "run", Identity: "root@runner", From: time.Unix(0, 0), Until: time.Now().Add(100 * 365 * 24 * time.Hour), Units: []string{"dns"}}}
	for _, test := range []struct {
		name, unit, backend string
		calls               string
	}{
		{"ours", "dns", `{"type": "s3", "config": {"use_lockfile": true}}`,
			"force-unlock -no-color -force gruntled-asks\nforce-unlock -no-color -force 2507a5a7-b038-38a1-d98d-451f58508d03\n"},
		{"another unit", "network", `{"type": "s3", "config": {"use_lockfile": true}}`, ""},
		{"another backend", "dns", `{"type": "gcs", "config": {}}`, ""},
		{"no lock", "dns", `{"type": "s3", "config": {}}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("TF_DATA_DIR", "")
			tofu, calls := filepath.Join(dir, "tofu"), filepath.Join(dir, "calls")
			for file, text := range map[string]string{
				filepath.Join(dir, ".terraform", "terraform.tfstate"): `{"backend": ` + test.backend + `}`,
				filepath.Join(dir, "held"):                            heldLock,
				tofu:                                                  "#!/bin/sh\necho \"$@\" >>'" + calls + "'\ncase \"$*\" in *gruntled-asks) cat held >&2; exit 1;; esac\n",
			} {
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(text), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var log strings.Builder
			clearLeftLock(t.Context(), tofu, test.unit, left, &log)
			got, err := os.ReadFile(calls)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if string(got) != test.calls || strings.Contains(log.String(), "cleared the lock") != (test.calls != "") {
				t.Errorf("got calls\n%s\nand log %q", got, log.String())
			}
		})
	}
}
