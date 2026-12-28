package ui

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

// commitHash also keeps anything else out of links.
var commitHash = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

type unitMap struct {
	Tone, Icon, Word, RestWord string
	Rest                       int
	Groups                     []unitGroup
}

type unitGroup struct {
	Name, Path string
	Marked     bool
	Units      []mappedUnit
}

type mappedUnit struct {
	Name, Path string
	Marked     bool
}

func newUnitMap(units []string, marked map[string]bool, tone, icon, word, restWord string) *unitMap {
	if len(units) == 0 {
		return nil
	}
	l := newLayout(units)
	m := &unitMap{Tone: tone, Icon: icon, Word: word, RestWord: restWord}
	groups := make(map[string]*unitGroup)
	var order []string
	for _, unit := range units {
		dir := l.groups[unit]
		group := groups[dir]
		if group == nil {
			group = &unitGroup{Name: oneLine(path.Base(dir)), Path: oneLine(dir)}
			if dir == "." {
				group.Name, group.Path = "Units", ""
			}
			groups[dir] = group
			order = append(order, dir)
		}
		group.Units = append(group.Units, mappedUnit{l.name(unit), oneLine(unit), marked[unit]})
		group.Marked = group.Marked || marked[unit]
		if !marked[unit] {
			m.Rest++
		}
	}
	for _, dir := range order {
		m.Groups = append(m.Groups, *groups[dir])
	}
	return m
}

func runTitle(run *store.SavedRun, title string) string {
	if run.PR != 0 {
		return strings.TrimSpace(fmt.Sprintf("#%d %s", run.PR, title))
	}
	return kindName(run)
}

// gitHubURL returns where a run belongs on GitHub, or nothing if that isn't known.
func (v *view) gitHubURL(run *store.SavedRun) string {
	switch {
	case v.server == nil || !store.IsRepo(v.server.Repo):
		return ""
	case run.PR > 0:
		return fmt.Sprintf("https://github.com/%s/pull/%d", v.server.Repo, run.PR)
	case commitHash.MatchString(run.Commit):
		return fmt.Sprintf("https://github.com/%s/commit/%s", v.server.Repo, run.Commit)
	}
	return ""
}

// incomplete says what kept a run from covering every unit.
func (v *view) incomplete(run *store.SavedRun) string {
	switch run.Outcome() {
	case store.DidFail:
		if why := notPlanned[run.NotPlanned]; why.text != "" {
			return why.text
		}
	case store.WasInterrupted:
		if why := notPlanned[run.NotPlanned]; why.text != "" {
			return why.text
		}
		if run.Kind == result.KindApply {
			return "It was stopped before it finished, so some units may have been applied."
		}
		return "It was stopped before it finished."
	case store.NotFinished:
		return "It never recorded an end, for example because gruntled was killed."
	case store.Unknown:
		return "The saved files can’t be relied on: " + oneLine(run.Problem) + "."
	}
	if run.AllApplied {
		return "Every unit was applied, but something went wrong after that. The log may say why."
	}
	var parts []string
	for _, kind := range []struct {
		status result.Status
		text   string
	}{{result.Failed, "%s failed"}, {result.Blocked, "%s didn’t run"}, {result.Unknown, "%s couldn’t be checked"}} {
		if n := len(withStatus(run, kind.status)); n > 0 {
			parts = append(parts, fmt.Sprintf(kind.text, amount(n, "unit")))
		}
	}
	switch {
	case len(run.Units) == 0 && run.Problem != "":
		return "Its saved files can’t be relied on either: " + oneLine(run.Problem) + "."
	case len(run.Units) == 0:
		return "Nothing is known about its units. Its log may say why."
	case len(parts) == 0:
		return "Its log may say why."
	}
	return upperFirst(join(parts)) + "."
}

// headline is the card at the top of a run's page. The overview uses it for the last drift check and a failed apply.
func (v *view) headline(run *store.SavedRun) statusCard {
	l, at := layoutOf(run), v.moment(run.StartedAt)
	card := statusCard{Tone: "bad", Icon: "circle-x", Title: runTitle(run, v.title(run)), GitHub: v.gitHubURL(run), Meta: v.meta(run)}
	changed := withStatus(run, result.Changes)
	if run.PR == 0 && run.Commit != "" {
		card.Title = kindName(run) + " of " + oneLine(run.Commit)
	}
	switch run.Outcome() {
	case store.IsRunning:
		card.Tone, card.Icon, card.Lead = "info", kindIcon(run), "Running:"
		card.Text = "It started " + at.sentence() + ". Reload the page to see whether it has finished."
	case store.NotFinished:
		card.Lead = "Not finished:"
		card.Text = "Another run has started since, and this one never recorded an end, for example because gruntled was killed. Nothing is known about its result."
	case store.Planned:
		card.Icon = kindIcon(run)
		level := run.Risk()
		all, _ := sum(run.Units)
		card.Tone = riskBadge(level).Tone
		card.Lead = riskBadge(level).Text + ":"
		switch {
		case level == result.High:
			card.Text = risky(all) + " In all, "
		case len(changed) == 0:
			card.Text = "none of the " + amount(len(run.Units), "unit") + " change." + removes(run)
			return card
		default:
			card.Text = "nothing will be destroyed or replaced. In all, "
		}
		card.Text += changing(len(changed), len(run.Units)) + removes(run)
	case store.Clean:
		card.Tone, card.Icon = "ok", "circle-check"
		card.Title = "All " + amount(len(run.Units), "unit") + " match the code"
		if len(run.Units) == 1 {
			card.Title = "The only unit matches the code"
		}
		card.Text = "Last checked " + at.sentence() + "."
		card.Text += v.nextDriftCheck()
		card.Map = runMap(run, nil)
	case store.Drifted:
		card.Tone, card.Icon = "warn", "triangle-alert"
		card.Title = amount(len(changed), "unit") + " have drifted"
		if len(changed) == 1 {
			card.Title = "1 unit has drifted"
		}
		switch rest := len(run.Units) - len(changed); rest {
		case 0:
			card.Text = "No unit matched the code at the check " + at.at() + "."
		case 1:
			card.Text = "The other one matches the code, as of the check " + at.at() + "."
		default:
			card.Text = fmt.Sprintf("The other %d match the code, as of the check %s.", rest, at.at())
		}
		card.Text += " The next apply will undo the drift."
		card.Map = runMap(run, changed)
	case store.Applied:
		card.Tone, card.Icon, card.Title = "ok", "circle-check", "Applied to "+amount(len(run.Units), "unit")
		card.Text = "Every unit was applied, " + at.sentence() + "."
		all, missing := sum(run.Units)
		if all != (result.Counts{}) {
			card.Text += " The plan just before had " + toDo(all) + "."
		}
		if missing > 0 {
			card.Text += " What changed in " + amount(missing, "unit") + " isn’t known."
		}
	default:
		failed := withStatus(run, result.Failed)
		what := kindName(run)
		if run.Outcome() == store.Unknown {
			card.Tone, card.Icon = "warn", "circle-question-mark"
		}
		word := map[store.Outcome]string{store.DidFail: "failed", store.WasInterrupted: "was interrupted", store.WasBlocked: "was blocked",
			store.Unknown: "has no known result"}[run.Outcome()]
		if run.PR != 0 {
			card.Lead = "The plan " + word + ":"
			if why := notPlanned[run.NotPlanned]; why.title != "" {
				card.Lead = why.title + ":"
			}
		} else {
			card.Title = what + " " + word
			if run.Outcome() == store.DidFail && len(failed) > 0 {
				card.Title += " in " + names(l, failed)
			}
		}
		card.Text = v.incomplete(run)
		if run.Kind == result.KindDrift {
			card.Text += " So nobody knows whether the infrastructure matches the code."
		}
	}
	return card
}

// nextDriftCheck says when the next scheduled one is, or nothing if that isn't known.
func (v *view) nextDriftCheck() string {
	if v.server == nil || v.server.NextDriftCheck == nil {
		return ""
	}
	next := v.moment(*v.server.NextDriftCheck)
	if v.server.NextDriftCheck.After(v.now) {
		return " The next drift check is " + next.at() + "."
	}
	return " Another drift check has been due since " + strings.TrimPrefix(next.at(), "at ") + "."
}

// removes says that a pull request deletes units, because their resources then stay and no plan shows them.
func removes(run *store.SavedRun) string {
	if len(run.RemovedUnits) == 0 {
		return ""
	}
	return " It also removes " + amount(len(run.RemovedUnits), "unit") + " without destroying the resources."
}

func changing(changed, all int) string {
	verb := "change"
	if changed == 1 {
		verb = "changes"
	}
	return fmt.Sprintf("%d of %s %s.", changed, amount(all, "unit"), verb)
}

// risky says what will be lost, as in "1 resource will be destroyed and 2 replaced."
func risky(c result.Counts) string {
	var parts []string
	for _, kind := range []struct {
		count int
		text  string
	}{{c.Destroy, "destroyed"}, {c.Replace, "replaced"}, {c.Forget, "forgotten without being destroyed"}} {
		if kind.count == 0 {
			continue
		}
		if len(parts) == 0 {
			parts = append(parts, amount(kind.count, "resource")+" will be "+kind.text)
		} else {
			parts = append(parts, fmt.Sprintf("%d %s", kind.count, kind.text))
		}
	}
	return join(parts) + "."
}

func runMap(run *store.SavedRun, changed []store.SavedUnit) *unitMap {
	var units []string
	marked := make(map[string]bool)
	for _, unit := range run.Units {
		units = append(units, unit.Name)
	}
	for _, unit := range changed {
		marked[unit.Name] = true
	}
	return newUnitMap(units, marked, "warn", "triangle-alert", "drifted", "in sync")
}

func (v *view) meta(run *store.SavedRun) []meta {
	branch := "the target branch"
	if v.server != nil && v.server.Branch != "" {
		branch = oneLine(v.server.Branch)
	}
	var items []meta
	switch {
	case run.Commit == "":
		items = append(items, meta{Icon: "git-commit-horizontal", Text: "No matching commit"})
	case run.PR != 0:
		items = append(items, meta{Icon: "git-merge", Code: oneLine(run.Commit), Text: "merged into " + branch})
	default:
		text, _ := strings.CutSuffix(v.commitText(run), " "+oneLine(run.Commit))
		items = append(items, meta{Icon: "git-commit-horizontal", Text: text, CodeAfter: oneLine(run.Commit)})
	}
	at := upperFirst(v.moment(run.StartedAt).sentence())
	if run.Kind == result.KindPlan && run.Outcome() == store.Planned {
		at = "Planned " + v.moment(run.StartedAt).sentence()
	}
	if run.EndedAt != nil {
		at += ", took " + took(run.EndedAt.Sub(run.StartedAt))
	}
	items = append(items, meta{Icon: "clock", Text: at})
	var tools []string
	if run.Tools.Terragrunt != "" {
		tools = append(tools, "Terragrunt "+oneLine(run.Tools.Terragrunt))
	}
	if run.Tools.OpenTofu != "" {
		tools = append(tools, "OpenTofu "+oneLine(run.Tools.OpenTofu))
	}
	if len(tools) > 0 {
		items = append(items, meta{Icon: "wrench", Text: strings.Join(tools, ", ")})
	}
	if run.Attempt > 1 || run.Kind == result.KindApply && run.Attempt == 1 && !run.Outcome().Successful() {
		items = append(items, meta{Icon: "rotate-ccw", Text: fmt.Sprintf("Attempt %d", run.Attempt)})
	}
	return items
}
