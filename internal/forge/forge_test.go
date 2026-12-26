package forge

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/mirceanton/gruntled/internal/result"
)

// A new method must not be able to send anything private. string is allowed for branches, commits and directories.
func TestForgeAcceptsOnlyThePublicSummary(t *testing.T) {
	allowed := map[reflect.Type]bool{
		reflect.TypeFor[context.Context]():      true,
		reflect.TypeFor[string]():               true,
		reflect.TypeFor[result.PublicSummary](): true,
	}
	forge := reflect.TypeFor[Forge]()
	for method := range forge.Methods() {
		for parameter := range method.Type.Ins() {
			if !allowed[parameter] {
				t.Errorf("%s accepts %s", method.Name, parameter)
			}
		}
	}
	// The server gets nothing but the interface, and this is all that the implementation adds to it.
	github := reflect.TypeFor[*GitHub]()
	if !github.Implements(forge) || github.NumMethod() != forge.NumMethod() {
		t.Errorf("GitHub has %d public methods, want the %d of Forge", github.NumMethod(), forge.NumMethod())
	}
}

func TestCheckText(t *testing.T) {
	summary := result.PublicSummary{Result: result.Incomplete, Risk: result.High, Units: []result.PublicUnit{
		{Name: "app/api", Status: result.Changes, Counts: &result.Counts{Create: 1, Update: 2, Replace: 3, Destroy: 4, Import: 1, Forget: 2, Output: 5}},
		{Name: "a|b`c", Status: result.Failed},
		{Name: "network", Status: result.NoChanges, Counts: &result.Counts{}},
		{Name: "secrets", Status: result.NoChanges, Counts: &result.Counts{}},
	}}
	const want = "| Unit | Status | Create | Update | Replace | Destroy | Other |\n" +
		"|---|---|--:|--:|--:|--:|---|\n" +
		"| `app/api` | changes | 1 | 2 | 3 | 4 | 1 import, 2 forgets, 5 outputs |\n" +
		"| `abc` | failed | - | - | - | - |  |\n" +
		"\n2 units have no changes.\n\nFull plan: https://example.invalid/runs/1\n"
	if got := text(summary, "https://example.invalid/runs/1"); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLongCheckTextIsShortened(t *testing.T) {
	summary := result.PublicSummary{Result: result.Incomplete, Risk: result.High}
	for range 2000 {
		summary.Units = append(summary.Units, result.PublicUnit{Name: strings.Repeat("x", 50), Status: result.Blocked})
	}
	got := text(summary, "https://example.invalid/runs/1")
	if len(got) > 65535 || !strings.Contains(got, " more units not shown.") || !strings.Contains(got, "/runs/1") {
		t.Errorf("got %d characters ending in %q", len(got), got[len(got)-200:])
	}
}

func TestConclusion(t *testing.T) {
	for _, test := range []struct {
		result result.Completion
		risk   result.Risk
		want   string
	}{
		{result.Complete, result.None, "success"},
		{result.Complete, result.Low, "success"},
		{result.Complete, result.Medium, "success"},
		{result.Complete, result.High, "neutral"},
		{result.Incomplete, result.High, "failure"},
		{result.Incomplete, result.None, "failure"},
		{"", result.None, "failure"},
		{result.Complete, "", "failure"},
	} {
		if got := conclusion(result.PublicSummary{Result: test.result, Risk: test.risk}); got != test.want {
			t.Errorf("%q with risk %q: got %s, want %s", test.result, test.risk, got, test.want)
		}
	}
}
