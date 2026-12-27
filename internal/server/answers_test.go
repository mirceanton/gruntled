package server

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mirceanton/gruntled/internal/store"
)

// The comment on an old commit can be posted just after a newer commit was compared.
func TestLatePostKeepsNewerAnswer(t *testing.T) {
	dir := t.TempDir()
	known, err := loadAnswers(dir, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	newer, late := unchanged{"b", "root.hcl", ""}, shown{"a", "run"}
	for _, change := range []func(*record){
		func(a *record) { a.Unchanged = newer },
		func(a *record) { a.Comment = late },
		func(a *record) { a.Check = late },
	} {
		if err := known.update(1, change); err != nil {
			t.Fatal(err)
		}
	}
	if known, err = loadAnswers(dir, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := known.about(1); got != (record{Check: late, Comment: late, Unchanged: newer}) {
		t.Errorf("got %+v", got)
	}
}

// restart is a server that is killed and starts again.
func restart(t *testing.T, dir string) *answers {
	t.Helper()
	known, err := loadAnswers(dir, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := known.endCrashed(); err != nil {
		t.Fatal(err)
	}
	return known
}

func TestAttemptsThatNeverEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		pr, other := store.PullRequest{Number: 1, Head: "a"}, store.PullRequest{Number: 2, Head: "b"}
		known := restart(t, dir)
		// The first attempt isn't one of them, because it was cancelled.
		if err := known.begin(pr); err != nil {
			t.Fatal(err)
		}
		if err := known.cancelAttempt(pr); err != nil {
			t.Fatal(err)
		}
		for n, wait := range []time.Duration{1, 2, 4, 8, 15} {
			known = restart(t, dir)
			if !known.due(pr) || known.attemptsOf(pr).exhausted() || known.lastAttempt(pr) {
				t.Fatalf("no attempt can follow %d others: %+v", n, known.attemptsOf(pr))
			}
			if err := known.begin(pr); err != nil {
				t.Fatal(err)
			}
			if known.lastAttempt(pr) != (n == 4) {
				t.Errorf("attempt %d: last is %t", n+1, known.lastAttempt(pr))
			}
			known = restart(t, dir)
			if got := known.attemptsOf(pr); got.Count != n+1 || !known.crashed(pr) || got.Wait != wait*time.Minute {
				t.Errorf("after %d attempts: got %+v", n+1, got)
			}
			if !known.due(other) || known.crashed(other) {
				t.Error("another pull request has to wait")
			}
			if n == 4 {
				break
			}
			// The wait isn't over just because the server restarts once more.
			time.Sleep(wait*time.Minute - time.Second)
			if known = restart(t, dir); known.due(pr) {
				t.Errorf("attempt %d can start too early", n+2)
			}
			time.Sleep(time.Second)
		}
		// Giving up needs no wait.
		if known = restart(t, dir); !known.attemptsOf(pr).exhausted() || !known.due(pr) {
			t.Errorf("got %+v after the last attempt", known.attemptsOf(pr))
		}
		if next := known.attemptsOf(store.PullRequest{Number: 1, Head: "c"}); next.Count != 0 {
			t.Errorf("a new commit starts with %+v", next)
		}
	})
}

func TestAttemptThatCannotBeSaved(t *testing.T) {
	dir := t.TempDir()
	known, pr := restart(t, dir), store.PullRequest{Number: 1, Head: "a"}
	// Nothing can be renamed to a directory.
	file := filepath.Join(dir, answersFile)
	if err := os.MkdirAll(filepath.Join(file, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 7 {
		if known.begin(pr) == nil {
			t.Fatal("an attempt started that isn't on disk")
		}
	}
	if got := known.attemptsOf(pr); got.Count != 0 || got.Running {
		t.Errorf("got %+v", got)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 1 {
		t.Errorf("left behind: %v %v", left, err)
	}
	if err := os.RemoveAll(file); err != nil {
		t.Fatal(err)
	}
	if err := known.begin(pr); err != nil {
		t.Fatal(err)
	}
	if got := restart(t, dir).attemptsOf(pr); got.Count != 1 {
		t.Errorf("got %+v from the disk", got)
	}
}

// The clock may be set back, for example once it is synchronised after a restart.
func TestWaitAfterTheClockWasSetBack(t *testing.T) {
	known, pr := restart(t, t.TempDir()), store.PullRequest{Number: 1, Head: "a"}
	if err := known.update(1, func(a *record) {
		a.Attempts = attempts{Head: "a", Count: 1, waiting: waiting{Wait: time.Minute, After: time.Now().Add(time.Hour)}}
	}); err != nil {
		t.Fatal(err)
	}
	if !known.due(pr) {
		t.Error("an attempt has to wait longer than its wait")
	}
}

// A problem that the commit can't cause can last for long. Only the waits get longer then.
func TestAttemptsThatDoNotCount(t *testing.T) {
	known, pr := restart(t, t.TempDir()), store.PullRequest{Number: 1, Head: "a"}
	for range 10 {
		if err := errors.Join(known.begin(pr), known.failAttempt(pr, false)); err != nil {
			t.Fatal(err)
		}
	}
	if got := known.attemptsOf(pr); got.Count != 0 || got.Running || got.Wait != maxWait {
		t.Errorf("got %+v", got)
	}
}

func TestDamagedAnswers(t *testing.T) {
	for name, text := range map[string]string{"half": `{"schema": 1, "pull_`, "newer": `{"schema": 2}`} {
		dir := t.TempDir()
		file := filepath.Join(dir, answersFile)
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		known, err := loadAnswers(dir, time.Minute)
		if err == nil {
			t.Errorf("%s: no error", name)
		}
		if err := known.begin(store.PullRequest{Number: 1, Head: "a"}); err != nil {
			t.Fatal(err)
		}
		if kept, err := os.ReadFile(file + damagedSuffix); err != nil || string(kept) != text {
			t.Errorf("%s: the damaged file is gone: %q, %v", name, kept, err)
		}
		if got := restart(t, dir).attemptsOf(store.PullRequest{Number: 1, Head: "a"}); got.Count != 1 {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}
