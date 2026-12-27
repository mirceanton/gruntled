package ui

import (
	"fmt"
	"slices"

	"github.com/mirceanton/gruntled/internal/store"
)

// maxRuns is how many runs the history lists. Links to older ones still work.
const maxRuns = 1000

// Names of the kinds of run and the outcomes, in the order in which the filters offer them.
var (
	kindNames   = []string{"PR plan", "Plan", "Apply", "Drift check"}
	resultNames = []store.Outcome{store.Planned, store.Applied, store.Clean, store.Drifted, store.DidFail,
		store.IsRunning, store.NotFinished, store.WasInterrupted, store.WasBlocked, store.Unknown}
)

type filter struct {
	Name, Label string
	Options     []option
}

type option struct {
	Text     string
	Selected bool
}

type historyBody struct {
	Text, Shown string
	Filters     []filter
	Rows        []row
	NoRuns      empty
}

// retention says how long the server keeps runs, or nothing if that isn't known. Without a server, nothing deletes them.
func (v *view) retention() string {
	if v.server == nil || v.server.RetainApplies == 0 || v.server.RetainRuns == 0 {
		return ""
	}
	applies, unit := longestUnit(v.server.RetainApplies)
	others, otherUnit := longestUnit(v.server.RetainRuns)
	text := fmt.Sprintf("Applies are kept for %s, and other runs for ", amount(applies, unit))
	if unit == otherUnit {
		return text + fmt.Sprint(others) + "."
	}
	return text + amount(others, otherUnit) + "."
}

// longestUnit returns a number of seconds in the longest unit in which it is a whole number.
func longestUnit(seconds int64) (int, string) {
	for _, unit := range []struct {
		name    string
		seconds int64
	}{{"day", 24 * 60 * 60}, {"hour", 60 * 60}, {"minute", 60}} {
		if seconds%unit.seconds == 0 {
			return int(seconds / unit.seconds), unit.name
		}
	}
	return int(seconds), "second"
}

func (v *view) history(kind, outcome string) historyBody {
	body := historyBody{Text: "Newest first.", NoRuns: noRuns}
	if inAll := v.runs.Len(); inAll > maxRuns {
		body.Text = fmt.Sprintf("Newest first. Only the newest %d of %d are listed.", maxRuns, inAll)
	}
	if kept := v.retention(); kept != "" {
		if body.Text == "Newest first." {
			body.Text = kept
		} else {
			body.Text += " " + kept
		}
	}
	kinds, outcomes := make(map[string]bool), make(map[string]bool)
	for _, run := range v.runs.Newest(maxRuns) {
		body.Rows = append(body.Rows, v.row(run))
		kinds[kindName(run)], outcomes[string(run.Outcome())] = true, true
	}
	// The usual ones are always offered, and the others only when there is something to find.
	usual := func(name string) bool {
		return slices.Contains([]string{"PR plan", "Apply", "Drift check", "Planned", "Applied", "Clean", "Drifted", "Failed"}, name)
	}
	choose := func(name, label, all string, names []string, found map[string]bool, chosen *string) {
		f := filter{Name: name, Label: label, Options: []option{{Text: all}}}
		valid := false
		for _, name := range names {
			if usual(name) || found[name] || name == *chosen {
				f.Options = append(f.Options, option{name, name == *chosen})
				valid = valid || name == *chosen
			}
		}
		if !valid {
			*chosen = ""
			f.Options[0].Selected = true
		}
		body.Filters = append(body.Filters, f)
	}
	var results []string
	for _, name := range resultNames {
		results = append(results, string(name))
	}
	choose("kind", "Kind", "All kinds", kindNames, kinds, &kind)
	choose("result", "Result", "All results", results, outcomes, &outcome)

	shown := 0
	for i, r := range body.Rows {
		hide := kind != "" && r.Kind != kind || outcome != "" && r.Outcome != outcome
		body.Rows[i].Hidden = hide
		if !hide {
			shown++
		}
	}
	body.Shown = fmt.Sprintf("Showing %d of %d runs", shown, len(body.Rows))
	if shown == 0 {
		body.Shown = "No runs match these filters. Choose “All” to see every run."
	}
	return body
}
