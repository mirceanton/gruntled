package forge

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
)

// A new method must not be able to send anything private. string is allowed for branches, commits, directories and users.
func TestForgeAcceptsOnlyThePublicSummary(t *testing.T) {
	allowed := map[reflect.Type]bool{
		reflect.TypeFor[context.Context]():      true,
		reflect.TypeFor[string]():               true,
		reflect.TypeFor[result.PublicSummary](): true,
		reflect.TypeFor[time.Time]():            true,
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
		"| `a?b?c` | failed | - | - | - | - |  |\n" +
		"\n2 units have no changes.\n\nFull plan: https://example.invalid/runs/1\n"
	if got := text(summary, "https://example.invalid/runs/1"); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestCheckOfAnApply(t *testing.T) {
	link := "https://example.invalid/runs/1"
	units := []result.PublicUnit{
		{Name: "app", Status: result.Applied, PlannedCounts: &result.Counts{Create: 1, Destroy: 2}},
		{Name: "dns", Status: result.Applied},
		{Name: "network", Status: result.Applied, PlannedCounts: &result.Counts{}},
	}
	failed := append([]result.PublicUnit{{Name: "a", Status: result.Failed, PlannedCounts: &result.Counts{}}}, units...)
	const intro = "The numbers are from the plan just before the apply.\n\n" +
		"| Unit | Status | Create | Update | Replace | Destroy | Other |\n|---|---|--:|--:|--:|--:|---|\n"
	const rows = "| `app` | applied | 1 | 0 | 0 | 2 |  |\n| `dns` | applied | - | - | - | - |  |\n"
	for name, test := range map[string]struct {
		summary                 result.PublicSummary
		conclusion, title, text string
	}{
		"applied": {result.PublicSummary{Result: result.Complete, Risk: result.High, Units: units},
			"success", "Applied to 3 units", intro + rows + "\n1 unit had no changes.\n\nDetails: " + link + "\n"},
		"failed": {result.PublicSummary{Result: result.Incomplete, Risk: result.High, Units: failed},
			"failure", "Not every unit was applied", intro + "| `a` | failed | 0 | 0 | 0 | 0 |  |\n" + rows + "\n1 unit had no changes.\n\nDetails: " + link + "\n"},
		"without units": {result.PublicSummary{Result: result.Incomplete, Risk: result.High},
			"failure", "The apply failed", "Nothing is known about its units.\n\nDetails: " + link + "\n"},
		"blocked": {result.PublicSummary{Result: result.Incomplete, Risk: result.High, NotPlanned: result.AppliesBlocked},
			"failure", "Applies are blocked", whyUnplanned[result.AppliesBlocked].text + "\n\nDetails: " + link + "\n"},
	} {
		test.summary.Kind = result.KindApply
		if got := conclusion(test.summary); got != test.conclusion {
			t.Errorf("%s: got conclusion %s", name, got)
		}
		if got := title(test.summary); got != test.title {
			t.Errorf("%s: got title %s", name, got)
		}
		if got := text(test.summary, link); got != test.text {
			t.Errorf("%s: got text\n%s\nwant\n%s", name, got, test.text)
		}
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

// A directory in a pull request can have any name.
func TestNamesStayCode(t *testing.T) {
	names := []string{"`@someone`", "a|b", "x\n# heading", "\u202e[link](https://example.invalid)", "<!-- x", "``", "@org/team"}
	summary := result.PublicSummary{Kind: result.KindPlan, Commit: "c15c54e", Result: result.Incomplete, Risk: result.High, RemovedUnits: names}
	for _, name := range names {
		summary.Units = append(summary.Units, result.PublicUnit{Name: name, Status: result.Failed})
	}
	got := comment(summary, "https://example.invalid/runs/1")
	for _, want := range []string{
		"| `?@someone?` | failed |", "| `a?b` | failed |", "| `x?# heading` | failed |", "| `?[link](https://example.invalid)` | failed |", "| `??` | failed |",
		"**7 units removed, resources not destroyed:** `?@someone?`, `a?b`, `x?# heading`, `?[link](https://example.invalid)`, `<!-- x`, `??`, `@org/team`\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing from:\n%s", want, got)
		}
	}
	// Without an odd number of backticks in any line, every name is inside a pair.
	for line := range strings.Lines(got) {
		if strings.Count(line, "`")%2 != 0 {
			t.Errorf("unbalanced code in %q", line)
		}
	}
}

func TestLongListOfRemovedUnits(t *testing.T) {
	summary := result.PublicSummary{Result: result.Incomplete, Risk: result.High}
	for range 3000 {
		name := strings.Repeat("x", 50)
		summary.Units = append(summary.Units, result.PublicUnit{Name: name, Status: result.Blocked})
		summary.RemovedUnits = append(summary.RemovedUnits, name)
	}
	got := comment(summary, "https://example.invalid/runs/1")
	if len(got) > 65535 || !strings.Contains(got, "**3000 units removed") || !strings.Contains(got, "` and 28") || !strings.Contains(got, "/runs/1") {
		t.Errorf("got %d characters ending in %q", len(got), got[len(got)-200:])
	}
}

func TestCommentHeading(t *testing.T) {
	unit := []result.PublicUnit{{Name: "app", Status: result.Changes}}
	for _, test := range []struct {
		summary result.PublicSummary
		want    string
	}{
		{result.PublicSummary{Units: unit, Result: result.Complete, Risk: result.High}, "HIGH risk"},
		{result.PublicSummary{Units: unit, Result: result.Complete, Risk: result.Low}, "LOW risk"},
		{result.PublicSummary{Units: unit, Result: result.Incomplete, Risk: result.High}, "HIGH risk, not every unit was planned"},
		{result.PublicSummary{Units: unit, Result: result.Complete, Risk: result.None}, "No changes"},
		{result.PublicSummary{Result: result.Incomplete, Risk: result.High}, "The run failed"},
		{result.PublicSummary{NotPlanned: result.MergeConflict}, "Merge conflict"},
		{result.PublicSummary{NotPlanned: result.NoInfrastructureChanges}, "No infrastructure changes"},
	} {
		test.summary.Kind, test.summary.Commit = result.KindPlan, "c15c54e"
		want := "<!-- gruntled plan -->\n**gruntled plan: " + test.want + "** (commit `c15c54e`)\n\n"
		if got := comment(test.summary, ""); !strings.HasPrefix(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestConclusionWithoutPlan(t *testing.T) {
	for why, want := range map[result.NotPlanned]string{
		result.Fork: "neutral", result.NoInfrastructureChanges: "success", result.MergeConflict: "failure", result.CommittedState: "failure", result.UnsavedState: "failure", "new": "failure",
	} {
		if why == "new" {
			// Units and a good result must not hide a reason that this version doesn't know.
			summary := result.PublicSummary{Result: result.Complete, Units: []result.PublicUnit{{Name: "app", Status: result.NoChanges}}, NotPlanned: why}
			if title(summary) != "The run failed" || !strings.HasPrefix(text(summary, ""), "No unit was planned.") || explain(summary).quiet {
				t.Errorf("got title %q and text %q", title(summary), text(summary, ""))
			}
		}
		if got := conclusion(result.PublicSummary{Result: result.Complete, Risk: result.None, NotPlanned: why}); got != want {
			t.Errorf("%q: got %s, want %s", why, got, want)
		}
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
		if got := conclusion(result.PublicSummary{Result: test.result, Risk: test.risk, Units: []result.PublicUnit{{Name: "app"}}}); got != test.want {
			t.Errorf("%q with risk %q: got %s, want %s", test.result, test.risk, got, test.want)
		}
	}
}

func TestDriftWithoutUnits(t *testing.T) {
	for _, test := range []struct {
		why         result.NotPlanned
		title, text string
	}{
		{"", "The drift check failed", "Nothing is known about its units.\n\nDetails: https://example.invalid/runs/1\n"},
		{result.NotConverged, "Drift wasn't checked, because the last apply didn't succeed", whyUnplanned[result.NotConverged].text + "\n"},
	} {
		summary := result.PublicSummary{Kind: result.KindDrift, Result: result.Incomplete, Risk: result.High, NotPlanned: test.why}
		if got := title(summary); got != test.title {
			t.Errorf("got title %q", got)
		}
		if got := text(summary, "https://example.invalid/runs/1"); got != test.text {
			t.Errorf("got text\n%s", got)
		}
	}
}
