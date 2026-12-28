package terragrunt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
)

// This is what OpenTofu 1.13.2 prints about a lock in S3.
const aboutLock = `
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

const aLock = "2507a5a7-b038-38a1-d98d-451f58508d03"

func TestHeldLock(t *testing.T) {
	at := time.Date(2026, 12, 27, 22, 58, 42, 0, time.UTC)
	later := at.Add(time.Second)
	for _, test := range []struct {
		name, text, identity string
		started, had         time.Time
		want                 string
	}{
		{"ours", aboutLock, "root@runner", at, later, aLock},
		{"nobody holds it", "\nError: Failed to unlock state: failed to retrieve s3 lock info: NoSuchKey\n", "root@runner", at, later, ""},
		{"someone else", aboutLock, "root@runner-2", at, later, ""},
		{"a name that isn't known", strings.Replace(aboutLock, "root@runner", "", 1), "", at, later, ""},
		{"from before OpenTofu started", aboutLock, "root@runner", at.Add(time.Second), later, ""},
		{"another command", strings.Replace(aboutLock, "OperationTypeApply", "OperationTypePlan", 1), "root@runner", at, later, ""},
		{"no time", strings.Replace(aboutLock, "2026-12-27 22:58:42.128985221 +0000 UTC", "yesterday", 1), "root@runner", at, later, ""},
		{"two locks", aboutLock + aboutLock, "root@runner", at, later, ""},
		{"taken from OpenTofu while it planned", aboutLock, "root@runner", at, at.Add(100 * time.Millisecond), ""},
		{"OpenTofu printed nothing", aboutLock, "root@runner", at, time.Time{}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := heldLock(test.text, test.identity, test.started, test.had); got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

// OpenTofu itself checks the ID. So only the exact lock that a killed apply left can go, whoever has the state locked now.
func TestClearLeftLocks(t *testing.T) {
	left := []LeftLocks{{RunID: "run", Locks: []block.Lock{{Unit: "network", ID: "a5ad480f-dcda-154f-6273-610f36d577a6"}, {Unit: "dns", ID: aLock}}}}
	const s3 = `{"type": "s3", "config": {"use_lockfile": true}}`
	for _, test := range []struct {
		name, unit, backend, held string
		cleared                   bool
		calls                     string
	}{
		{"ours", "dns", s3, aLock, true, "force-unlock -no-color -force " + aLock + "\n"},
		{"someone else's", "dns", s3, "another", false, "force-unlock -no-color -force " + aLock + "\n"},
		{"another unit", "mail", s3, aLock, false, ""},
		{"another backend", "dns", `{"type": "gcs", "config": {}}`, aLock, false, ""},
		{"a table too", "dns", `{"type": "s3", "config": {"use_lockfile": true, "dynamodb_table": "locks"}}`, aLock, false, ""},
		{"no lock", "dns", `{"type": "s3", "config": {}}`, aLock, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("TF_DATA_DIR", "")
			tofu, calls := filepath.Join(dir, "tofu"), filepath.Join(dir, "calls")
			for file, text := range map[string]string{
				filepath.Join(dir, ".terraform", "terraform.tfstate"): `{"backend": ` + test.backend + `}`,
				tofu: "#!/bin/sh\necho \"$@\" >>'" + calls + "'\n[ \"$4\" = " + test.held + " ]\n",
			} {
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(text), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var log strings.Builder
			clearLeftLocks(t.Context(), tofu, test.unit, left, &log)
			got, err := os.ReadFile(calls)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if string(got) != test.calls || strings.Contains(log.String(), "cleared the lock") != test.cleared {
				t.Errorf("got calls\n%s\nand log %q", got, log.String())
			}
		})
	}
}
