package forge

import (
	"fmt"
	"strings"

	"github.com/mirceanton/gruntled/internal/result"
)

// conclusion returns a check's conclusion, as defined in section 7 of docs/design.md. Anything unrecognised is a failure.
func conclusion(summary result.PublicSummary) string {
	if summary.Result != result.Complete {
		return "failure"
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
	switch {
	case len(summary.Units) == 0:
		return "The run failed"
	case summary.Result != result.Complete:
		return "Not every unit was planned"
	case summary.Risk == result.None:
		return "No changes"
	default:
		risk := string(summary.Risk)
		return strings.ToUpper(risk[:1]) + risk[1:] + " risk"
	}
}

// text returns a check's Markdown text. It takes only the public summary, because anyone can read it.
func text(summary result.PublicSummary, link string) string {
	// GitHub refuses a text of more than 65535 characters.
	const most = 60000
	details := "Full plan: " + link + "\n"
	if len(summary.Units) == 0 {
		return "No unit was planned.\n\n" + details
	}
	var table strings.Builder
	unchanged, left := 0, 0
	for _, unit := range summary.Units {
		if unit.Status == result.NoChanges {
			unchanged++
			continue
		}
		counts := "- | - | - | - | "
		if c := unit.Counts; c != nil {
			counts = fmt.Sprintf("%d | %d | %d | %d | %s", c.Create, c.Update, c.Replace, c.Destroy, other(*c))
		}
		row := fmt.Sprintf("| `%s` | %s | %s |\n", cell.Replace(unit.Name), unit.Status, counts)
		if table.Len()+len(row) > most {
			left++
			continue
		}
		table.WriteString(row)
	}
	var b strings.Builder
	if table.Len() > 0 {
		b.WriteString("| Unit | Status | Create | Update | Replace | Destroy | Other |\n|---|---|--:|--:|--:|--:|---|\n")
		b.WriteString(table.String() + "\n")
	}
	if left > 0 {
		b.WriteString(plural(left, "more unit") + " not shown.\n\n")
	}
	if unchanged > 0 {
		verb := "have"
		if unchanged == 1 {
			verb = "has"
		}
		b.WriteString(plural(unchanged, "unit") + " " + verb + " no changes.\n\n")
	}
	return b.String() + details
}

// cell keeps a unit's name inside its table cell. The name comes from a directory in the pull request.
var cell = strings.NewReplacer("|", "", "`", "", "\n", " ", "\r", " ")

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
