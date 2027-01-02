package ui

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

type total struct {
	Kind, Tone string
	Count      int
}

type indexEntry struct {
	ID, Name string
	Badge    *badge
	Changes  *changes
}

// plan is one block that opens and closes: a unit, a group of units or the log.
type plan struct {
	ID, Name   string
	Open, Unit bool
	Badge      *badge
	Changes    *changes
	Notes      []string
	Texts      []code
	Names      []string
}

type runBody struct {
	Status     statusCard
	Totals     []total
	IndexTitle string
	Index      []indexEntry
	PlansTitle string
	Plans      []plan
	Log        *plan
}

func (v *view) run(run *store.SavedRun) runBody {
	body := runBody{Status: v.headline(run), IndexTitle: "Units that change", PlansTitle: "Plans, riskiest first"}
	body.Status.Retry = v.retry(run)
	if run.Outcome() == store.IsRunning || run.Outcome() == store.NotFinished {
		// Anything else that was saved is only a part.
		return body
	}
	if !run.Outcome().Successful() {
		body.IndexTitle, body.PlansTitle = "Units to look at", "What happened"
	}
	apply := run.Kind == result.KindApply
	if apply {
		body.PlansTitle = "What happened"
	}
	if all, missing := sum(run.Units); missing == 0 && len(run.Units) > 0 && run.Outcome().Successful() && !apply && all != (result.Counts{}) {
		for i, kind := range all.Each() {
			// The first four are always shown, and the others are rare.
			if kind.Count > 0 || i < 4 {
				name := kind.Name
				if name == "output" {
					name = "change outputs"
				}
				body.Totals = append(body.Totals, total{name, changeTone(kind.Name), kind.Count})
			}
		}
	}

	l := layoutOf(run)
	var blocked, same []store.SavedUnit
	for i, unit := range byRisk(run.Units) {
		c := plannedCounts(unit)
		if unit.Status == result.NoChanges || unit.Status == result.Applied && c != nil && *c == (result.Counts{}) {
			same = append(same, unit)
			continue
		}
		if _, _, err := run.ErrorText(unit.Name, 0); unit.Status == result.Blocked && errors.Is(err, fs.ErrNotExist) {
			blocked = append(blocked, unit)
			continue
		}
		block := v.unit(run, unit)
		block.ID = fmt.Sprintf("unit-%d", i+1)
		body.Plans = append(body.Plans, block)
		if !apply {
			body.Index = append(body.Index, indexEntry{ID: block.ID, Name: l.name(unit.Name), Badge: block.Badge, Changes: block.Changes})
		}
	}
	if len(blocked) > 0 {
		// They follow the failed units, which are the first ones.
		at := slices.IndexFunc(body.Plans, func(p plan) bool { return p.Badge == nil || p.Badge.Tone == "ok" })
		if at < 0 {
			at = len(body.Plans)
		}
		reason := badge{"Blocked", "warn", "ban"}
		if failed := withStatus(run, result.Failed); len(failed) == 1 {
			reason.Text += " by " + l.name(failed[0].Name)
		}
		body.Plans = slices.Insert(body.Plans, at, plan{Name: amount(len(blocked), "unit") + " didn’t run", Open: true,
			Badge: &reason, Names: unitNames(blocked)})
	}
	if n := len(run.RemovedUnits); n > 0 {
		block := plan{Name: amount(n, "unit") + " removed", Open: true, Badge: &badge{"Resources not destroyed", "warn", "triangle-alert"}}
		for _, name := range run.RemovedUnits {
			block.Names = append(block.Names, oneLine(name))
		}
		body.Plans = append(body.Plans, block)
	}
	if len(same) > 0 {
		body.Plans = append(body.Plans, plan{Name: amount(len(same), "unit") + " with no changes", Names: unitNames(same),
			Open: len(body.Plans) == 0 && run.Outcome() == store.Planned})
	}
	if len(body.Index) == 0 && run.Outcome() != store.DidFail && !apply {
		body.PlansTitle = "Units"
	}
	if !run.Outcome().Successful() {
		body.Log = v.log(run)
		body.Log.Open = len(run.Units) == 0
	}
	return body
}

// retry returns the button for another plan, or nil if the run can't be retried: only the last plan of a pull request's newest commit
// can, and none that may have left a state that isn't saved. The server decides the same again.
func (v *view) retry(run *store.SavedRun) *retry {
	if v.requests == "" || v.server == nil || run.Kind != result.KindPlan || run.NotPlanned == result.UnsavedState ||
		run.Outcome() != store.Planned && run.Outcome() != store.DidFail {
		return nil
	}
	for _, pr := range v.server.PullRequests {
		if pr.Number != run.PR || pr.Head != run.Head || pr.Skipped != "" {
			continue
		}
		if newest := v.planOf(pr); newest == nil || newest.ID != run.ID {
			return nil
		}
		// If the directory can't be read, asking again does no harm.
		requests, _ := store.RetryRequests(v.requests)
		return &retry{Action: "/runs/" + run.ID + "/retry", Requested: pr.Retried == run.ID || slices.Contains(requests, run.ID)}
	}
	return nil
}

// unitNames lists units, and says which ones are provisional although they have no plan to show.
func unitNames(units []store.SavedUnit) []string {
	var list []string
	for _, unit := range units {
		name := oneLine(unit.Name)
		if unit.Provisional {
			name += " (provisional: a unit it depends on changes)"
		}
		list = append(list, name)
	}
	return list
}

func (v *view) unit(run *store.SavedRun, unit store.SavedUnit) plan {
	block := plan{Name: oneLine(unit.Name), Unit: true, Open: true}
	planned := plannedCounts(unit) != nil
	bad := unit.Status != result.Changes && unit.Status != result.Applied
	if planned && !bad {
		c := countBadges(unit)
		block.Changes = &c
	}
	switch unit.Status {
	case result.Failed:
		block.Badge = &badge{"Failed", "bad", "x"}
	case result.Unknown:
		block.Badge = &badge{"Unknown", "warn", "circle-question-mark"}
	case result.Blocked:
		block.Badge = &badge{"Blocked", "warn", "ban"}
	case result.Applied:
		block.Badge = &badge{"Applied", "ok", "check"}
		block.Open = false
		if planned {
			block.Notes = append(block.Notes, "Shown as planned just before the apply.")
		} else {
			block.Notes = append(block.Notes, "It couldn’t be planned before the apply, so what the apply changed isn’t known here.")
		}
	}
	if unit.Provisional {
		block.Notes = append(block.Notes, "Provisional: a unit that this one depends on also changes in this run, so this plan may differ once that is applied.")
	}
	// It returns false if there is nothing to show, and says so itself if there is something that can't be read.
	add := func(what string, read func(string, int) (string, bool, error), style func(string) line) (found bool) {
		text, cut, err := read(unit.Name, mostText)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			note := "The " + what + " of this unit can’t be read"
			if planned && !bad {
				note += ", so only its counts are known"
			}
			block.Notes = append(block.Notes, note+".")
			return true
		}
		if err != nil || strings.TrimSpace(text) == "" && !cut {
			return false
		}
		lines, size, whole := fit(text, style, v.textLeft)
		v.textLeft -= size
		if cut || !whole {
			block.Notes = append(block.Notes, fmt.Sprintf("This %s is too long to show in full. What was saved is in the run’s directory, %s.", what, run.ID))
		}
		if len(lines) > 0 {
			block.Texts = append(block.Texts, code{upperFirst(what) + " of " + block.Name, lines})
		}
		return true
	}
	if bad && !add("error", run.ErrorText, errorLine) {
		block.Notes = append(block.Notes, "There is no error text for this unit. The log below may say why.")
	}
	texts := len(block.Texts)
	if add("plan", run.PlanText, planLine) {
		if bad && len(block.Texts) > texts {
			block.Notes = append(block.Notes, "The plan of this unit follows. It may be incomplete, and nothing says that it was applied.")
		}
	} else if planned && !bad {
		block.Notes = append(block.Notes, "The text of this plan is missing, so only its counts are known.")
	}
	return block
}

func (v *view) log(run *store.SavedRun) *plan {
	block := &plan{Name: "What Terragrunt and OpenTofu printed"}
	text, cut, err := run.LogEnd(mostLog)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		block.Notes = []string{"No log was saved."}
		return block
	case err != nil:
		block.Notes = []string{"The log can’t be read."}
		return block
	case strings.TrimSpace(text) == "" && !cut:
		block.Notes = []string{"The log is empty."}
		return block
	}
	lines, whole := fitEnd(text, errorLine, mostLogHTML)
	if cut || !whole {
		block.Notes = []string{"Only the end is shown. The saved log is in the run’s directory, " + run.ID + "."}
	}
	if run.LogCut > 0 {
		block.Notes = append(block.Notes, fmt.Sprintf("The log was too long to be saved in full. %d bytes are missing from its middle.", run.LogCut))
	}
	block.Texts = []code{{"Log", lines}}
	return block
}
