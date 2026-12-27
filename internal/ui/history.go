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

func (v *view) history(kind, outcome string) historyBody {
	body := historyBody{Text: "Newest first.", NoRuns: noRuns}
	if inAll := v.runs.Len(); inAll > maxRuns {
		body.Text = fmt.Sprintf("Newest first. Only the newest %d of %d are listed.", maxRuns, inAll)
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
