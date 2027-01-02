package forge

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/mirceanton/gruntled/internal/result"
)

// unplanned is what to say about a pull request without units.
type unplanned struct {
	conclusion, title, text string
	// quiet means that it isn't worth a comment.
	quiet bool
	// hasRun means that a run has the details.
	hasRun bool
}

// whyUnplanned holds everything that depends on why nothing was planned. A reason that isn't here is a failure.
var whyUnplanned = map[result.NotPlanned]unplanned{
	result.Fork: {
		conclusion: "neutral", title: "Not planned", quiet: true,
		text: "Pull requests from forks are never planned, because that would run their code with access to the infrastructure.",
	},
	result.NoInfrastructureChanges: {
		conclusion: "success", title: "No infrastructure changes", quiet: true,
		text: "This pull request changes none of the files in `GRUNTLED_INFRA_PATHS`, so there is nothing to plan.",
	},
	result.MergeConflict: {
		conclusion: "failure", title: "Merge conflict", hasRun: true,
		text: "This pull request conflicts with the branch it targets, so nothing was planned. Resolve the conflict and push the result.",
	},
	result.CommittedState: {
		conclusion: "failure", title: "Unsaved state in the commit", hasRun: true,
		text: "This pull request contains an `errored.tfstate`, so nothing was planned. OpenTofu writes that file if it can't save a state. " +
			"Recover the state, remove the file from the pull request and push the result.",
	},
	result.UnsavedState: {
		conclusion: "failure", title: "A state may not be saved", hasRun: true,
		text: "Something that this pull request runs during a plan may have changed resources without saving their state. " +
			"Nothing is applied until an operator has recovered it, and this commit isn't planned again. Don't push another one before that.",
	},
	result.GaveUp: {
		conclusion: "failure", title: "Gave up", hasRun: true,
		text: fmt.Sprintf("gruntled gave up after %d attempts, so nothing was planned. Push a new commit or comment `"+RetryCommand+"` to try again.", result.MaxAttempts),
	},
	result.AppliesBlocked: {
		conclusion: "failure", title: "Applies are blocked", hasRun: true,
		text: "An earlier run may have changed resources without saving their state, so this commit wasn't applied. " +
			"Nothing is applied until an operator has recovered the state.",
	},
	result.KilledEarly: {
		conclusion: "failure", title: "Interrupted", hasRun: true,
		text: "gruntled was stopped before it started to apply any unit. This commit is applied again, unless it was given up or there is a newer commit.",
	},
	result.KilledSafely: {
		conclusion: "failure", title: "Interrupted", hasRun: true,
		text: "gruntled was killed during this apply, so some units may not be applied. Every state is saved. " +
			"This commit is applied again, unless it was given up or there is a newer commit.",
	},
	result.KilledUnsafely: {
		conclusion: "failure", title: "Interrupted, and a state may not be saved", hasRun: true,
		text: "This apply was stopped before its end, and nobody knows whether every state was saved. An operator has to check that first. " +
			"This commit isn't applied again, only the next push.",
	},
	result.KilledLate: {
		conclusion: "success", title: "Applied to every unit", hasRun: true,
		text: "Every unit was applied, but gruntled was stopped before it could save the details.",
	},
	result.ResultLost: {
		conclusion: "failure", title: "The result is lost", hasRun: true,
		text: "gruntled was stopped before it could save how this apply ended, so nothing is known about its units.",
	},
	result.NotConverged: {
		conclusion: "failure", title: "Drift wasn't checked, because the last apply didn't succeed",
		text: "Some of the last apply may be missing, and nobody could tell that from drift. Drift is checked again once an apply has succeeded.",
	},
	// This only replaces a comment that is there from before the pull request got another target.
	result.OtherBranch: {
		conclusion: "neutral", title: "Not planned", quiet: true,
		text: "This pull request targets a branch that gruntled doesn't apply, so there is nothing to plan.",
	},
}

// explain returns what to say about a summary without units, or nil if it has some.
func explain(summary result.PublicSummary) *unplanned {
	if why, known := whyUnplanned[summary.NotPlanned]; known {
		return &why
	}
	if summary.NotPlanned == "" && len(summary.Units) > 0 {
		return nil
	}
	if summary.Kind == result.KindApply {
		return &unplanned{conclusion: "failure", title: "The apply failed", text: "Nothing is known about its units.", hasRun: true}
	}
	if summary.Kind == result.KindDrift {
		return &unplanned{conclusion: "failure", title: "The drift check failed", text: "Nothing is known about its units.", hasRun: true}
	}
	return &unplanned{conclusion: "failure", title: "The run failed", text: "No unit was planned.", hasRun: true}
}

// conclusion returns a check's conclusion, as defined in section 7 of docs/design.md. Anything unrecognised is a failure.
func conclusion(summary result.PublicSummary) string {
	if why := explain(summary); why != nil {
		return why.conclusion
	}
	if summary.Result != result.Complete {
		return "failure"
	}
	if summary.Kind == result.KindApply {
		// What it was going to destroy is destroyed, so there is nothing left to look at first.
		return "success"
	}
	switch summary.Risk {
	case result.None, result.Low, result.Medium:
		return "success"
	case result.High:
		// Every unit was planned, so only a destroy, replace or forget makes the risk high.
		return "neutral"
	default:
		return "failure"
	}
}

func title(summary result.PublicSummary) string {
	if why := explain(summary); why != nil {
		return why.title
	}
	switch {
	case summary.Kind == result.KindApply && summary.Result != result.Complete:
		return "Not every unit was applied"
	case summary.Kind == result.KindApply:
		return "Applied to " + plural(len(summary.Units), "unit")
	case summary.Kind == result.KindDrift:
		return driftTitle(summary)
	case summary.Result != result.Complete:
		return "Not every unit was planned"
	case summary.Risk == result.None:
		return "No changes"
	default:
		risk := string(summary.Risk)
		return strings.ToUpper(risk[:1]) + risk[1:] + " risk"
	}
}

func driftTitle(summary result.PublicSummary) string {
	drifted := 0
	for _, unit := range summary.Units {
		if unit.Status == result.Changes {
			drifted++
		}
	}
	switch summary.Result {
	case result.Clean:
		return "No drift"
	case result.Drifted:
		return "Drift in " + plural(drifted, "unit")
	}
	return "Not every unit could be checked for drift"
}

// text returns a check's Markdown text. It takes only the public summary, because anyone can read it. link leads to the
// run, if there is one.
func text(summary result.PublicSummary, link string) string {
	if why := explain(summary); why != nil {
		text := why.text + "\n"
		if why.hasRun && link != "" {
			text += "\n" + removed(summary.RemovedUnits) + "Details: " + link + "\n"
		}
		return text
	}
	// GitHub refuses a text of more than 65535 characters. The rest is for everything around the table.
	const most = 50000
	var table strings.Builder
	unchanged, left := 0, 0
	apply := summary.Kind == result.KindApply
	for _, unit := range summary.Units {
		planned := unit.Counts
		if apply {
			planned = unit.PlannedCounts
		}
		if unit.Status == result.NoChanges || unit.Status == result.Applied && planned != nil && *planned == (result.Counts{}) {
			unchanged++
			continue
		}
		counts := "- | - | - | - | "
		if c := planned; c != nil {
			counts = fmt.Sprintf("%d | %d | %d | %d | %s", c.Create, c.Update, c.Replace, c.Destroy, other(*c))
		}
		row := fmt.Sprintf("| %s | %s | %s |\n", code(unit.Name), unit.Status, counts)
		if table.Len()+len(row) > most {
			left++
			continue
		}
		table.WriteString(row)
	}
	var b strings.Builder
	if apply && table.Len() > 0 {
		b.WriteString("The numbers are from the plan just before the apply.\n\n")
	}
	if table.Len() > 0 {
		b.WriteString("| Unit | Status | Create | Update | Replace | Destroy | Other |\n|---|---|--:|--:|--:|--:|---|\n")
		b.WriteString(table.String() + "\n")
	}
	if left > 0 {
		b.WriteString(plural(left, "more unit") + " not shown.\n\n")
	}
	b.WriteString(removed(summary.RemovedUnits))
	if unchanged > 0 {
		verb := "have"
		if unchanged == 1 {
			verb = "has"
		}
		if apply {
			verb = "had"
		}
		b.WriteString(plural(unchanged, "unit") + " " + verb + " no changes.\n\n")
	}
	if apply {
		return b.String() + "Details: " + link + "\n"
	}
	return b.String() + "Full plan: " + link + "\n"
}

// commentMarker starts the comment that shows a summary, so that it can be found again. It is invisible.
func commentMarker(summary result.PublicSummary) string {
	return "<!-- gruntled " + string(summary.Kind) + " -->"
}

// comment returns the Markdown text of a comment, or of the issue about drift.
func comment(summary result.PublicSummary, link string) string {
	heading := title(summary)
	if explain(summary) == nil && summary.Kind != result.KindDrift && summary.Risk != result.None {
		heading = strings.ToUpper(string(summary.Risk)) + " risk"
		if summary.Result != result.Complete {
			heading += ", not every unit was planned"
		}
	}
	return fmt.Sprintf("%s\n**gruntled %s: %s** (commit %s)\n\n%s",
		commentMarker(summary), summary.Kind, heading, code(summary.Commit), text(summary, link))
}

// removed returns the note about units that were removed. No plan shows them, because Terragrunt can't see them any more.
func removed(names []string) string {
	if len(names) == 0 {
		return ""
	}
	const most = 10000
	list, shown := "", 0
	for _, name := range names {
		next := code(name)
		if shown > 0 {
			next = ", " + next
		}
		if len(list)+len(next) > most {
			break
		}
		list += next
		shown++
	}
	if left := len(names) - shown; left > 0 {
		list = strings.TrimSpace(list + fmt.Sprintf(" and %d more", left))
	}
	return "**" + plural(len(names), "unit") + " removed, resources not destroyed:** " + list + "\n\n"
}

// code shows a name as it is, even in a table. The name comes from a directory in the pull request, so nothing in it may
// end the code, where it could mention someone, add a link or pass for something else.
func code(name string) string {
	return "`" + strings.Map(func(r rune) rune {
		if r == '`' || r == '|' || !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, name) + "`"
}

// other lists the counts without a column of their own.
func other(c result.Counts) string {
	var parts []string
	for _, count := range []struct {
		n    int
		noun string
	}{{c.Import, "import"}, {c.Forget, "forget"}, {c.Move, "move"}, {c.Output, "output"}} {
		if count.n > 0 {
			parts = append(parts, plural(count.n, count.noun))
		}
	}
	return strings.Join(parts, ", ")
}

func plural(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}
