package terragrunt

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mirceanton/gruntled/internal/block"
)

// The stand-in for OpenTofu is this test's own binary under another name.
func TestMain(m *testing.M) {
	if IsStandIn(os.Args) {
		fmt.Fprintln(os.Stderr, StandIn(os.Args))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// Whatever kills the stand-in, the journal must say that something may be lost from the moment OpenTofu may change something until its
// state is saved, and at no other time. It must also know the lock that OpenTofu then leaves, but only if it is certain whose it is.
func TestStandInKeepsTheJournal(t *testing.T) {
	const asks = "echo \"Only 'yes' will be accepted to approve.\"; echo 'Enter a value:'; read -r answer; [ \"$answer\" = yes ] || exit 1; "
	const killed = "kill -9 $PPID; sleep 0.2; "
	const hook = "apply -auto-approve"
	for _, test := range []struct {
		name string
		// tofu is what OpenTofu does.
		tofu string
		// args replaces the arguments of a unit's apply.
		args string
		// onPath runs it like a script does, and planning does that during the plan.
		onPath, planning bool
		env              string
		// lock is what is known about the state's lock while OpenTofu waits for approval.
		lock string
		// stop is when gruntled stops the applies while the stand-in asks about the lock.
		stop bool
		safe bool
		left bool
		// unproven means that the state is saved, although the journal can't say so.
		unproven bool
	}{
		{name: "a unit that is applied", tofu: asks, lock: aboutLock, safe: true},
		{name: "a unit that fails", tofu: asks + "exit 1", lock: aboutLock, safe: true},
		{name: "a unit without changes", safe: true},
		{name: "a unit whose state isn't saved", tofu: asks + "echo 'Error: Failed to save state' >&2; exit 1"},
		{name: "a unit that is applied without a journal at the end", tofu: asks + "rm \"$JOURNAL\"", unproven: true},
		{name: "OpenTofu is killed", tofu: asks + "kill -9 $$"},
		{name: "the stand-in is killed", tofu: asks + killed},
		// OpenTofu has no lock before the question. Someone else can have it.
		{name: "the stand-in is killed before the question", tofu: "sleep 1; " + killed, lock: aboutLock, safe: true},
		{name: "the stand-in is killed before it answers", tofu: strings.Replace(asks, "read", "while ! grep -q locked \"$JOURNAL\"; do sleep 0.01; done; "+killed+"read", 1), lock: aboutLock, safe: true, left: true},
		{name: "a script during the plan", args: hook, onPath: true, planning: true, safe: true},
		{name: "a script is killed during the plan", tofu: killed, args: hook, onPath: true, planning: true},
		{name: "a script that fails during the plan", tofu: "exit 1", args: hook, onPath: true, planning: true, safe: true},
		{name: "a script that can't save its state during the plan", tofu: "echo 'Error: Failed to save state' >&2; exit 1", args: hook, onPath: true, planning: true},
		{name: "a script whose OpenTofu is killed during the plan", tofu: "kill -9 $$", args: hook, onPath: true, planning: true},
		{name: "a workspace that exists already", tofu: "exit 1", args: "workspace new default", onPath: true, planning: true, safe: true},
		{name: "a state that can't be edited", tofu: "exit 1", args: "state rm a.b", onPath: true, safe: true},
		{name: "a command that fails and isn't known", tofu: "exit 1", args: "refactor", onPath: true, planning: true},
		{name: "a test that fails", tofu: "exit 1", args: "test", onPath: true, planning: true},
		{name: "a stop before the answer", tofu: asks + "touch approved", lock: aboutLock, stop: true, safe: true},
		{name: "a script is killed during the apply", tofu: killed, args: hook, onPath: true},
		{name: "an apply inside of another", args: hook, onPath: true, env: standInMarker + "=1", safe: true},
		{name: "an apply inside of another is killed", tofu: killed, args: hook, onPath: true, env: standInMarker + "=1"},
		{name: "an apply of a hook", args: hook, safe: true},
		{name: "an apply of a hook is killed", tofu: killed, args: hook},
		{name: "an import", tofu: killed, args: "import a.b c"},
		{name: "a changed state", tofu: killed, args: "-chdir=. state rm a.b"},
		{name: "a moved state", tofu: killed, args: "init -migrate-state"},
		{name: "a state moved by a variable", tofu: killed, args: "init", env: "TF_CLI_ARGS_init=-force-copy"},
		{name: "a deleted workspace", tofu: killed, args: "workspace delete old"},
		{name: "a new workspace", tofu: killed, args: "workspace new new"},
		{name: "a test", tofu: killed, args: "test"},
		{name: "a command that doesn't exist yet", tofu: killed, args: "refactor"},
		{name: "a normal init", tofu: "exit 1", args: "init -input=false", safe: true},
		{name: "a selected workspace", tofu: "exit 1", args: "workspace select old", safe: true},
		{name: "a state that is only read", tofu: "exit 1", args: "state pull", safe: true},
		{name: "an output", tofu: "exit 1", args: "output -json", safe: true},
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
			remove := filepath.Join(dir, "nothing")
			if test.stop {
				remove = filepath.Join(scratch, permitFile)
			}
			files := map[string]string{
				filepath.Join(bin, "tofu"): "#!/bin/sh\n[ \"$1\" != force-unlock ] || { rm -f '" + remove + "'; cat '" + dir + "/lock' >&2; exit 1; }\n" +
					"[ \"$1\" != apply ] || { now=$(date -u '+%Y-%m-%d %H:%M:%S'); sed -i.bak \"s/CREATED/$now.999999999 +0000 UTC/\" '" + dir + "/lock'; sleep 1; }\nJOURNAL='" + filepath.Join(state, "apply-journal") + "'\n" + test.tofu,
				filepath.Join(bin, "terragrunt"):                      "#!/bin/sh\nwhile [ \"$1\" != --out ]; do shift; done\necho '{}' >\"$2\"\n",
				filepath.Join(cwd, ".terraform", "terraform.tfstate"): `{"backend": {"type": "s3", "config": {"use_lockfile": true}}}`,
				filepath.Join(cwd, unitFile):                          "",
				filepath.Join(dir, "lock"):                            strings.Replace(test.lock, "2026-12-27 22:58:42.128985221 +0000 UTC", "CREATED", 1),
			}
			if !test.planning {
				files[filepath.Join(scratch, runningFile)], files[filepath.Join(scratch, permitFile)] = "", ""
			}
			for file, text := range files {
				if err := os.WriteFile(file, []byte(text), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			t.Setenv("TF_DATA_DIR", "")
			blocks := Blocks{State: state, RunID: "run", Journal: true, Identity: "root@runner"}
			if err := block.StartJournal(state, "run", false); err != nil {
				t.Fatal(err)
			}
			if err := saveApplyContext(scratch, filepath.Dir(cwd), "", blocks, exec.Command("terragrunt")); err != nil {
				t.Fatal(err)
			}
			tofu, err := createStandIn(scratch)
			if err != nil {
				t.Fatal(err)
			}
			env, err := putStandInFirst(os.Environ(), tofu)
			if err != nil {
				t.Fatal(err)
			}
			if test.left {
				// The stand-in waits for this before it answers.
				other, err := block.Prepare(state, block.Block{RunID: "other", Unit: "dns", Dir: dir})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = other.Finish(true, false) }()
				if err := other.Start(); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"apply", "-auto-approve", plan}
			if test.args != "" {
				args = strings.Fields(test.args)
			}
			cmd := exec.Command(tofu, args...)
			if test.onPath {
				cmd.Args[0] = "tofu"
			}
			cmd.Dir = cwd
			cmd.Env = append(handOver(env), test.env)
			output, _ := cmd.CombinedOutput()
			if _, err := os.Stat(filepath.Join(cwd, "approved")); test.stop && err == nil {
				t.Errorf("it was approved after the stop:\n%s", output)
			}
			blocked, err := block.List(state)
			if err != nil || !test.left && (len(blocked) == 0) != (test.safe || test.unproven) {
				t.Errorf("got blocks %v and error %v, want some: %t", blocked, err, !test.safe)
			}
			if says := strings.Contains(string(output), "gruntled couldn't record that this state is saved"); says != test.unproven {
				t.Errorf("reported: %t, want %t. It printed:\n%s", says, test.unproven, output)
			}
			left, err := block.CloseJournal(state, "run")
			if (err == nil) != test.safe || test.left != (len(left) == 1 && left[0] == block.Lock{Unit: "dns", ID: aLock}) || !test.left && len(left) > 0 {
				t.Errorf("got locks %q and error %v, want no loss: %t, and a lock: %t. It printed:\n%s", left, err, test.safe, test.left, output)
			}
		})
	}
}

// Scripts can call OpenTofu by its old name too, but only where that exists.
func TestStandInUnderTheOldName(t *testing.T) {
	for _, exists := range []bool{true, false} {
		dir := t.TempDir()
		tofu, err := createStandIn(dir)
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			if err := os.WriteFile(filepath.Join(dir, otherName), []byte("#!/bin/sh\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		env, err := putStandInFirst([]string{"PATH=" + dir}, tofu)
		if err != nil {
			t.Fatal(err)
		}
		found, err := lookPath(otherName, getenv(env, "PATH"), "")
		if exists && found != filepath.Join(filepath.Dir(tofu), otherName) || !exists && err == nil {
			t.Errorf("with a real one: %t, got %q and error %v", exists, found, err)
		}
	}
}
