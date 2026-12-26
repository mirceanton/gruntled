package result

import "testing"

func TestRunRisk(t *testing.T) {
	changed := func(counts Counts) Unit { return Unit{Status: Changes, Counts: counts} }
	unchanged := Unit{Status: NoChanges}
	for _, test := range []struct {
		name  string
		units []Unit
		want  Risk
	}{
		{"no changes", []Unit{unchanged, unchanged}, None},
		{"create", []Unit{changed(Counts{Create: 1})}, Low},
		{"output", []Unit{changed(Counts{Output: 1})}, Low},
		{"update", []Unit{changed(Counts{Update: 1})}, Medium},
		{"import", []Unit{changed(Counts{Import: 1})}, Medium},
		{"move", []Unit{changed(Counts{Move: 1})}, Medium},
		{"replace", []Unit{changed(Counts{Replace: 1})}, High},
		{"destroy", []Unit{changed(Counts{Destroy: 1})}, High},
		{"forget", []Unit{changed(Counts{Forget: 1})}, High},
		{"forget and create", []Unit{changed(Counts{Create: 1, Forget: 1})}, High},
		{"failed", []Unit{{Status: Failed}}, High},
		{"blocked", []Unit{{Status: Blocked}}, High},
		{"unknown", []Unit{{Status: Unknown}}, High},
		{"no status", []Unit{{}}, High},
		// This is what a kind of change that RunRisk doesn't know about looks like.
		{"changes without a known kind", []Unit{unchanged, changed(Counts{})}, Low},
		{"riskiest change of a unit", []Unit{changed(Counts{Create: 5, Update: 1, Output: 1})}, Medium},
		{"riskiest unit first", []Unit{changed(Counts{Destroy: 1}), changed(Counts{Update: 1}), unchanged}, High},
		{"riskiest unit last", []Unit{unchanged, changed(Counts{Create: 1}), {Status: Failed}}, High},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := RunRisk(test.units); got != test.want {
				t.Errorf("got %s, want %s", got, test.want)
			}
		})
	}
}
