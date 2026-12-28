package block

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
)

// journal starts the journal of the run "run". Each step is what a stand-in does.
func journal(t *testing.T, steps ...func(j *Journal) error) (state string) {
	t.Helper()
	state = t.TempDir()
	if err := StartJournal(state, "run", false); err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		if err := step(OpenJournal(state, "run")); err != nil {
			t.Fatal(err)
		}
	}
	return state
}

const aLock, anotherLock = "2507a5a7-b038-38a1-d98d-451f58508d03", "a5ad480f-dcda-154f-6273-610f36d577a6"

func holds(unit, id string) func(*Journal) error {
	return func(j *Journal) error { return j.Locked(Lock{unit, id}) }
}

func applies(j *Journal) error { return j.Applies() }

func saved(j *Journal) error { return errorsOf(j.Applies(), j.Saved()) }

func errorsOf(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// Only a complete journal of the right run, in which every apply that began has saved its state, proves that none is lost.
func TestCloseJournal(t *testing.T) {
	edit := func(change func(text []byte) []byte) func(t *testing.T, file string) {
		return func(t *testing.T, file string) {
			t.Helper()
			text, err := os.ReadFile(file)
			if err == nil {
				err = os.WriteFile(file, change(text), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, test := range []struct {
		name  string
		steps []func(*Journal) error
		// damage happens before the journal is closed.
		damage func(t *testing.T, file string)
		run    string
		safe   bool
		left   []Lock
	}{
		{name: "nothing began", safe: true},
		{name: "one waited for approval", steps: []func(*Journal) error{holds("a b/dns", aLock)}, safe: true, left: []Lock{{"a b/dns", aLock}}},
		{name: "every state was saved", steps: []func(*Journal) error{saved, saved}, safe: true},
		{name: "one that held a lock was saved", steps: []func(*Journal) error{
			func(j *Journal) error { return errorsOf(j.Locked(Lock{"dns", aLock}), j.Applies(), j.Saved()) }}, safe: true},
		{name: "one that never began is over", steps: []func(*Journal) error{func(j *Journal) error { return j.Saved() }}, safe: true},
		{name: "hooks", damage: edit(func(text []byte) []byte { return append(text, "hidden\n"...) })},
		{name: "one state wasn't saved", steps: []func(*Journal) error{saved, applies}},
		{name: "another run", run: "run-2"},
		{name: "missing", damage: func(t *testing.T, file string) {
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "empty", damage: edit(func([]byte) []byte { return nil })},
		{name: "a line that was cut", steps: []func(*Journal) error{saved}, damage: edit(func(text []byte) []byte { return append(text, "app"...) })},
		{name: "a line that nobody knows", damage: edit(func(text []byte) []byte { return append(text, "x y\n"...) })},
		// The volume was full for a moment, and then another unit went on.
		{name: "a cut line and one of another unit", steps: []func(*Journal) error{saved}, damage: edit(func(text []byte) []byte {
			return append(text[:len(text)-5], "applies ABCDEFGHIJKLMNOPQRSTUVWXYZ\n"...)
		})},
		{name: "something was saved that never began", steps: []func(*Journal) error{saved}, damage: edit(func(text []byte) []byte {
			return append(text, "saved ABCDEFGHIJKLMNOPQRSTUVWXYZ\n"...)
		})},
		{name: "a cut lock and one of another unit", steps: []func(*Journal) error{holds("dns", aLock)}, damage: edit(func(text []byte) []byte {
			return append(text[:len(text)-5], "applies ABCDEFGHIJKLMNOPQRSTUVWXYZ\n"...)
		})},
		{name: "read-only", damage: func(t *testing.T, file string) {
			if os.Getuid() == 0 {
				t.Skip("root can write everywhere")
			}
			if err := os.Chmod(file, 0o400); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := journal(t, test.steps...)
			if test.damage != nil {
				test.damage(t, filepath.Join(state, journalName))
			}
			if test.run == "" {
				test.run = "run"
			}
			left, err := CloseJournal(state, test.run)
			if safe := err == nil; safe != test.safe || !slices.Equal(left, test.left) {
				t.Errorf("got locks %q and error %v, want %q and no loss: %t", left, err, test.left, test.safe)
			}
		})
	}
}

// What outlived the server that was killed must not apply anything any more.
func TestNothingBeginsAfterTheJournalIsClosed(t *testing.T) {
	state := journal(t, saved)
	late := OpenJournal(state, "run")
	if _, err := CloseJournal(state, "run"); err != nil {
		t.Fatal(err)
	}
	if late.Applies() == nil || late.Locked(Lock{"dns", aLock}) == nil {
		t.Error("an apply can still begin")
	}
	// A server that was killed right after that asks again.
	if _, err := CloseJournal(state, "run"); err != nil {
		t.Errorf("got error %v the second time", err)
	}
	if err := StartJournal(state, "next", false); err != nil {
		t.Fatal(err)
	}
	if late.Applies() == nil {
		t.Error("an apply of the old run began in the journal of the next")
	}
	if _, err := CloseJournal(state, "next"); err != nil {
		t.Errorf("got error %v for the next run", err)
	}
}

// Units are applied in parallel, by processes that know nothing of each other.
func TestJournalOfUnitsInParallel(t *testing.T) {
	state := journal(t)
	var wait sync.WaitGroup
	for i := range 50 {
		wait.Go(func() {
			// Every other one is still waiting for its approval at the end, and holds a lock.
			j := OpenJournal(state, "run")
			err := j.Locked(Lock{strconv.Itoa(i), aLock})
			if i%2 == 0 {
				err = errorsOf(err, j.Applies(), j.Saved())
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	wait.Wait()
	if Unsaved(state, "run") {
		t.Error("something isn't saved")
	}
	if left, err := CloseJournal(state, "run"); err != nil || len(left) != 25 {
		t.Errorf("got %d locks and error %v, want 25", len(left), err)
	}
	state = journal(t, saved, applies, holds("dns", anotherLock), saved)
	if left, err := CloseJournal(state, "run"); err == nil || left != nil || !Unsaved(state, "run") {
		t.Errorf("got %v and error %v, although one isn't saved", left, err)
	}
}
