package server

import (
	"testing"
)

// The comment on an old commit can be posted just after a newer commit was compared.
func TestLatePostKeepsNewerAnswer(t *testing.T) {
	dir := t.TempDir()
	known, err := loadAnswers(dir)
	if err != nil {
		t.Fatal(err)
	}
	newer, late := unchanged{"b", "root.hcl"}, shown{"a", "run"}
	for _, change := range []func(*answered){
		func(a *answered) { a.Unchanged = newer },
		func(a *answered) { a.Comment = late },
		func(a *answered) { a.Check = late },
	} {
		if err := known.update(1, change); err != nil {
			t.Fatal(err)
		}
	}
	if known, err = loadAnswers(dir); err != nil {
		t.Fatal(err)
	}
	if got := known.about(1); got != (answered{Check: late, Comment: late, Unchanged: newer}) {
		t.Errorf("got %+v", got)
	}
}
