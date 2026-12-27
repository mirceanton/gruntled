package terragrunt

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mirceanton/gruntled/internal/block"
)

// The stand-in for OpenTofu is this test's own binary under another name.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == StandInName {
		fmt.Fprintln(os.Stderr, StandIn(os.Args))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// Whatever kills the stand-in, the journal must say that something may be lost from the moment OpenTofu may change something until its
// state is saved, and at no other time.
func TestStandInKeepsTheJournal(t *testing.T) {
	const asks = "echo \"Only 'yes' will be accepted to approve.\"; echo 'Enter a value:'; read -r answer; [ \"$answer\" = yes ] || exit 1; "
	for _, test := range []struct {
		name string
		// apply is what OpenTofu does.
		apply string
		// args replaces the arguments of a unit's apply.
		args []string
		safe bool
	}{
		{name: "a unit that is applied", apply: asks, safe: true},
		{name: "a unit that fails", apply: asks + "exit 1", safe: true},
		{name: "a unit without changes", safe: true},
		{name: "a unit whose state isn't saved", apply: asks + "echo 'Error: Failed to save state' >&2; exit 1"},
		{name: "OpenTofu is killed", apply: asks + "kill -9 $$"},
		{name: "the stand-in is killed", apply: asks + "kill -9 $PPID; sleep 0.2"},
		{name: "the stand-in is killed before it answers", apply: "kill -9 $PPID; sleep 0.2", safe: true},
		{name: "an apply of a hook", args: []string{"apply", "-auto-approve"}, safe: true},
		{name: "an apply of a hook is killed", apply: "kill -9 $PPID", args: []string{"apply", "-auto-approve"}},
		{name: "an import", args: []string{"import", "a.b", "c"}},
		{name: "a changed state", args: []string{"-chdir=.", "state", "rm", "a.b"}},
		{name: "a state that is only read", args: []string{"state", "pull"}, safe: true},
		{name: "an output", args: []string{"output", "-json"}, safe: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			bin, scratch, state := filepath.Join(dir, "path"), filepath.Join(dir, "scratch"), filepath.Join(dir, "state")
			cwd := filepath.Join(dir, "repo", "dns")
			plan := filepath.Join(scratch, appliesDir, "dns", planFile)
			for _, dir := range []string{bin, filepath.Join(cwd, ".terraform"), filepath.Dir(plan)} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for file, text := range map[string]string{
				filepath.Join(bin, "tofu"):                            "#!/bin/sh\n[ \"$1\" = apply ] || exit 0\n" + test.apply,
				filepath.Join(bin, "terragrunt"):                      "#!/bin/sh\nwhile [ \"$1\" != --out ]; do shift; done\necho '{}' >\"$2\"\n",
				filepath.Join(cwd, ".terraform", "terraform.tfstate"): `{"backend": {"type": "s3", "config": {"use_lockfile": true}}}`,
				filepath.Join(scratch, runningFile):                   "",
				filepath.Join(scratch, permitFile):                    "",
			} {
				if err := os.WriteFile(file, []byte(text), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			t.Setenv("TF_DATA_DIR", "")
			blocks := Blocks{State: state, RunID: "run", Journal: true}
			if err := block.StartJournal(state, "run"); err != nil {
				t.Fatal(err)
			}
			if err := saveApplyContext(scratch, filepath.Dir(cwd), "", blocks, exec.Command("terragrunt")); err != nil {
				t.Fatal(err)
			}
			tofu, err := createStandIn(scratch)
			if err != nil {
				t.Fatal(err)
			}
			args, unit := test.args, false
			if args == nil {
				args, unit = []string{"apply", "-auto-approve", plan}, true
			}
			cmd := exec.Command(tofu, args...)
			cmd.Dir = cwd
			cmd.Env = handOver(os.Environ())
			output, _ := cmd.CombinedOutput()
			units, err := block.CloseJournal(state, "run")
			if (err == nil) != test.safe || test.safe && unit != (len(units) == 1 && units[0] == "dns") {
				t.Errorf("got units %q and error %v, want no loss: %t. It printed:\n%s", units, err, test.safe, output)
			}
		})
	}
}
