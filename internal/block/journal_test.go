package block

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// journal starts the journal of the run "run". Each step is what a stand-in does.
func journal(t *testing.T, steps ...func(j *Journal) error) (state string) {
	t.Helper()
	state = t.TempDir()
	if err := StartJournal(state, "run"); err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		if err := step(OpenJournal(state, "run")); err != nil {
			t.Fatal(err)
		}
	}
	return state
}

func opened(unit string) func(*Journal) error {
	return func(j *Journal) error { return j.Opened(unit) }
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
		units  []string
	}{
		{name: "nothing began", safe: true},
		{name: "one only planned", steps: []func(*Journal) error{opened("a b/dns")}, safe: true, units: []string{"a b/dns"}},
		{name: "every state was saved", steps: []func(*Journal) error{opened("dns"), saved, saved}, safe: true, units: []string{"dns"}},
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
			units, err := CloseJournal(state, test.run)
			if safe := err == nil; safe != test.safe || !slices.Equal(units, test.units) {
				t.Errorf("got units %q and error %v, want %q and no loss: %t", units, err, test.units, test.safe)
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
	if late.Applies() == nil || late.Opened("dns") == nil {
		t.Error("an apply can still begin")
	}
	// A server that was killed right after that asks again.
	if _, err := CloseJournal(state, "run"); err != nil {
		t.Errorf("got error %v the second time", err)
	}
	if err := StartJournal(state, "next"); err != nil {
		t.Fatal(err)
	}
	if late.Applies() == nil {
		t.Error("an apply of the old run began in the journal of the next")
	}
	if _, err := CloseJournal(state, "next"); err != nil {
		t.Errorf("got error %v for the next run", err)
	}
}
