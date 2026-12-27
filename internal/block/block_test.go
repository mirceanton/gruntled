package block

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func list(t *testing.T, state string) []Block {
	t.Helper()
	blocks, err := List(state)
	if err != nil {
		t.Fatal(err)
	}
	return blocks
}

func prepare(t *testing.T, state string) *Pending {
	t.Helper()
	p, err := Prepare(state, Block{RunID: "run", Unit: "dns", Dir: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func files(t *testing.T, state string) int {
	t.Helper()
	found, err := os.ReadDir(filepath.Join(state, dirName))
	if err != nil {
		t.Fatal(err)
	}
	return len(found)
}

func TestApplyThatSavesItsState(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if blocks := list(t, state); len(blocks) != 0 {
		t.Errorf("got %+v without a directory", blocks)
	}
	p := prepare(t, state)
	if blocks := list(t, state); len(blocks) != 0 {
		t.Errorf("got %+v before the apply has started", blocks)
	}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	if blocks := list(t, state); len(blocks) != 1 || !blocks[0].Running || blocks[0].Unit != "dns" || blocks[0].RunID != "run" || blocks[0].Dir != "/repo" {
		t.Errorf("got %+v during the apply", blocks)
	}
	if err := p.Finish(true, false); err != nil {
		t.Fatal(err)
	}
	if blocks := list(t, state); len(blocks) != 0 || files(t, state) != 0 {
		t.Errorf("got %+v and %d files after the apply", blocks, files(t, state))
	}
}

func TestApplyThatLosesItsState(t *testing.T) {
	for _, started := range []bool{true, false} {
		state := t.TempDir()
		p := prepare(t, state)
		if started {
			if err := p.Start(); err != nil {
				t.Fatal(err)
			}
			// Someone clears the block too early.
			if err := os.Remove(p.File()); err != nil {
				t.Fatal(err)
			}
		}
		if err := p.Finish(false, false); err != nil {
			t.Fatal(err)
		}
		if blocks := list(t, state); len(blocks) != 1 || blocks[0].Running || files(t, state) != 3 {
			t.Errorf("got %+v and %d files", blocks, files(t, state))
		}
	}
}

// Without the process that watches it, OpenTofu still holds the block. Once both are gone, the block stays.
func TestProcessThatOutlivesItsWatcher(t *testing.T) {
	state := t.TempDir()
	p := prepare(t, state)
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "60")
	cmd.Stdout = p.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := p.Stdout.Close(); err != nil {
		t.Fatal(err)
	}
	if blocks := list(t, state); len(blocks) != 1 || !blocks[0].Running {
		t.Errorf("got %+v while OpenTofu runs", blocks)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if blocks := list(t, state); len(blocks) != 1 || blocks[0].Running {
		t.Errorf("got %+v after OpenTofu was killed", blocks)
	}
}

func TestDamagedRecord(t *testing.T) {
	for _, text := range []string{"", "{}", `{"schema": 2, "dir": "/repo"}`, `{"schema": 1}`} {
		state := t.TempDir()
		if err := Add(state, Block{Dir: "/repo"}); err != nil {
			t.Fatal(err)
		}
		file := list(t, state)[0].File()
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := List(state)
		if damaged := new(DamagedError); !errors.As(err, &damaged) || damaged.File != file {
			t.Errorf("%q: got error %v", text, err)
		}
	}
}

// Only what nobody needs any more may go.
func TestClean(t *testing.T) {
	state := t.TempDir()
	orphan, running, blocked := prepare(t, state), prepare(t, state), prepare(t, state)
	if err := errors.Join(orphan.Stdout.Close(), blocked.Finish(false, false)); err != nil {
		t.Fatal(err)
	}
	if err := Clean(state); err != nil || files(t, state) != 7 {
		t.Errorf("%d files are left and error %v, but all are new", files(t, state), err)
	}
	old := time.Now().Add(-time.Hour)
	for _, p := range []*Pending{orphan, running, blocked} {
		for _, file := range p.Outputs() {
			if err := os.Chtimes(file, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := Clean(state); err != nil || files(t, state) != 5 {
		t.Errorf("%d files are left and error %v, want 5", files(t, state), err)
	}
	if _, err := os.Stat(orphan.Stderr.Name()); err == nil {
		t.Error("the output of an apply that never started is still there")
	}
}

func TestOwnDirectoryIsIgnored(t *testing.T) {
	repo := t.TempDir()
	for name, ignored := range map[string]bool{OwnDir: true, "chosen": false} {
		state := filepath.Join(repo, name)
		if err := Add(state, Block{Dir: "/repo"}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(state, ".gitignore")); (err == nil) != ignored {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestLeftovers(t *testing.T) {
	state := t.TempDir()
	// One run ID can be the start of another.
	for _, run := range []string{"run", "run-2"} {
		if _, err := Prepare(state, Block{RunID: run, Dir: "/repo"}); err != nil {
			t.Fatal(err)
		}
	}
	if found, err := Leftovers(state, "run"); err != nil || len(found) != 1 {
		t.Errorf("got %+v and %v", found, err)
	}
}

// If OpenTofu could write an errored.tfstate, that is the copy to recover. Its output then isn't needed.
func TestPrintedState(t *testing.T) {
	for text, printed := range map[string]bool{
		"Error: Failed to save state\n\nError: Failed to persist state to backend\n":                                                   false,
		"{}\n\nError: Failed to save state\n\nError: Failed to create local state file\n\nError: Failed to persist state to backend\n": true,
	} {
		p := prepare(t, t.TempDir())
		if _, err := p.Stderr.WriteString(text); err != nil {
			t.Fatal(err)
		}
		if files, err := p.PrintedState(); err != nil || (len(files) == 1) != printed {
			t.Errorf("%q: got %q and %v", text, files, err)
		}
	}
}
