package ui

import (
	"cmp"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

const (
	kindApply   result.Kind   = "apply"
	unitApplied result.Status = "applied"
	// contactLost is longer than the server ever waits between polls by default.
	contactLost = 20 * time.Minute
	recentRuns  = 5
	// previewLines keeps the cards on the overview small.
	previewLines = 12
	// Texts can be of any size, and a page must fit in memory. mostText is for one text, and pageText for all of a page.
	mostText = 1 << 20
	pageText = 16 << 20
	mostLog  = 256 << 10
)

// page is everything that a template needs.
type page struct {
	Title               string
	RepoOwner, RepoName string
	Nav                 []navLink
	Now, NowTone        string
	Body                any
}

type navLink struct {
	Href, Text, Icon string
	Current          bool
}

type badge struct{ Text, Tone, Icon string }

// changes holds one badge for each kind of change, or what to say instead.
type changes struct {
	Badges  []badge
	Instead string
}

type row struct {
	Icon             string
	Spin, Hidden     bool
	Title, Sub, Href string
	Result           badge
	Changes          changes
	When             *moment
	Kind, Outcome    string
}

type statusCard struct {
	Tone, Icon, Title, Lead, Text string
	// Code and TextAfter follow Text.
	Code, TextAfter string
	Map             *unitMap
	Meta            []meta
	GitHub          string
}

type meta struct{ Icon, Code, Text, CodeAfter string }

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

type empty struct{ Icon, Title, Text string }

type attention struct {
	Tone, Icon, Title, Text, Button, Href string
	Lines                                 []line
}

type recoveryStep struct {
	Number   int
	Text     string
	Commands [][]string
}

type overviewBody struct {
	Status         statusCard
	Recovery       []recoveryStep
	Attention      []attention
	PullRequests   []row
	NoPullRequests empty
	Recent         []row
	NoRuns         empty
}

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
	Texts      [][]line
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

// view builds the pages from what is known at one moment.
type view struct {
	now    time.Time
	server *store.ServerStatus
	// all holds the newest runs, newest first.
	all []*store.SavedRun
	// textLeft is how much more text this page may hold.
	textLeft int
}

func newView(now time.Time, server *store.ServerStatus, runs []*store.SavedRun) *view {
	return &view{now: now, server: server, all: runs, textLeft: pageText}
}

func (v *view) moment(t time.Time) *moment { return &moment{t, v.now} }

// unfinished reports whether a run says that it is running although another one has started since. Only one runs at a
// time, so it was killed.
func (v *view) unfinished(run *store.SavedRun) bool {
	return run.Outcome() == store.IsRunning && len(v.all) > 0 && v.all[0].ID != run.ID
}

// title returns the title of the run's pull request. The server knows the newest one, as long as it is open.
func (v *view) title(run *store.SavedRun) string {
	if v.server != nil {
		for _, pr := range v.server.PullRequests {
			if pr.Number == run.PR {
				return oneLine(pr.Title)
			}
		}
	}
	return oneLine(run.Title)
}

// commitText says which commit a run used.
func (v *view) commitText(run *store.SavedRun) string {
	switch {
	case run.Commit == "":
		return "No matching commit"
	case v.server != nil && v.server.Branch != "":
		return oneLine(v.server.Branch) + " at " + oneLine(run.Commit)
	}
	return "Commit " + oneLine(run.Commit)
}

func (v *view) page(title, current string, body any) page {
	p := page{Title: title, Body: body, Nav: []navLink{
		{Href: "/", Text: "Overview", Icon: "layout-dashboard", Current: current == "/"},
		{Href: "/runs", Text: "Runs", Icon: "history", Current: current == "/runs"},
	}}
	if v.server != nil {
		if owner, name, found := strings.Cut(oneLine(v.server.Repo), "/"); found {
			p.RepoOwner, p.RepoName = owner, name
		}
	}
	p.Now, p.NowTone = v.activity()
	return p
}

// activity says what the server is doing. It never says that nothing is happening unless the server said so recently.
func (v *view) activity() (text, tone string) {
	if len(v.all) > 0 && v.all[0].Outcome() == store.IsRunning {
		text, tone = map[result.Kind]string{result.KindPlan: "Planning", result.KindDrift: "Checking for drift", kindApply: "Applying"}[v.all[0].Kind], "info"
		if v.all[0].PR != 0 {
			text += fmt.Sprintf(" #%d", v.all[0].PR)
		}
		text += ". "
	}
	if v.server == nil {
		return text + "Server status not known", cmp.Or(tone, "quiet")
	}
	polled := v.moment(v.server.PolledAt)
	// The server doesn't poll during a run.
	if text == "" && v.now.Sub(polled.Time) > contactLost {
		return "No news from the server. It last checked GitHub " + polled.ago(), "warn"
	}
	if text == "" {
		text = "Idle. "
		if v.server.Blocked != nil {
			text = "Applies blocked. "
		}
	}
	return text + "Checked GitHub " + polled.ago(), cmp.Or(tone, "quiet")
}

// Names of the kinds of run and changes, in the order in which they are shown.
var (
	kindNames   = []string{"PR plan", "Plan", "Apply", "Drift check"}
	resultNames = []store.Outcome{store.Planned, store.Applied, store.Clean, store.Drifted, store.DidFail,
		store.IsRunning, store.WasInterrupted, store.WasBlocked, store.Unknown}
	changeKinds = []struct {
		name, tone string
		count      func(result.Counts) int
	}{
		{"create", "create", func(c result.Counts) int { return c.Create }},
		{"update", "update", func(c result.Counts) int { return c.Update }},
		{"replace", "replace", func(c result.Counts) int { return c.Replace }},
		{"destroy", "destroy", func(c result.Counts) int { return c.Destroy }},
		{"forget", "bad", func(c result.Counts) int { return c.Forget }},
		{"import", "warn", func(c result.Counts) int { return c.Import }},
		{"move", "warn", func(c result.Counts) int { return c.Move }},
		{"output", "ok", func(c result.Counts) int { return c.Output }},
	}
)

func kindName(run *store.SavedRun) string {
	switch run.Kind {
	case kindApply:
		return "Apply"
	case result.KindDrift:
		return "Drift check"
	case result.KindPlan:
		if run.PR != 0 {
			return "PR plan"
		}
		return "Plan"
	}
	return "Run"
}

func kindIcon(run *store.SavedRun) string {
	switch run.Kind {
	case kindApply:
		return "rocket"
	case result.KindDrift:
		return "radar"
	}
	return "git-pull-request"
}

func (v *view) resultBadge(run *store.SavedRun) badge {
	outcome := string(run.Outcome())
	switch run.Outcome() {
	case store.Planned:
		return badge{outcome, "quiet", ""}
	case store.Applied, store.Clean:
		return badge{outcome, "ok", "check"}
	case store.Drifted:
		return badge{outcome, "warn", "triangle-alert"}
	case store.DidFail, store.WasInterrupted:
		return badge{outcome, "bad", "x"}
	case store.WasBlocked:
		return badge{outcome, "bad", "octagon-x"}
	case store.IsRunning:
		if v.unfinished(run) {
			return badge{"Not finished", "bad", "x"}
		}
		return badge{outcome, "info", ""}
	}
	return badge{outcome, "warn", "circle-question-mark"}
}

func successful(run *store.SavedRun) bool {
	return slices.Contains([]store.Outcome{store.Planned, store.Applied, store.Clean, store.Drifted}, run.Outcome())
}

func plannedCounts(unit store.SavedUnit) *result.Counts {
	return cmp.Or(unit.Counts, unit.PlannedCounts)
}

// sum adds up the changes of some units. complete is false if those of any unit aren't known.
func sum(units []store.SavedUnit) (all result.Counts, complete bool) {
	complete = len(units) > 0
	for _, unit := range units {
		c := plannedCounts(unit)
		if c == nil {
			complete = false
			continue
		}
		all.Create += c.Create
		all.Update += c.Update
		all.Replace += c.Replace
		all.Destroy += c.Destroy
		all.Forget += c.Forget
		all.Import += c.Import
		all.Move += c.Move
		all.Output += c.Output
	}
	return all, complete
}

func countBadges(units ...store.SavedUnit) changes {
	all, complete := sum(units)
	c := changes{Instead: "No changes"}
	for _, kind := range changeKinds {
		if n := kind.count(all); n > 0 {
			c.Badges = append(c.Badges, badge{Text: fmt.Sprintf("%d %s", n, kind.name), Tone: kind.tone})
		}
	}
	if !complete {
		c.Instead = "Changes not known"
	}
	return c
}

func (v *view) row(run *store.SavedRun) row {
	r := row{
		Icon: kindIcon(run), Title: v.commitText(run), Sub: kindName(run), Href: "/runs/" + run.ID,
		Result: v.resultBadge(run), Changes: countBadges(run.Units...), When: v.moment(run.StartedAt),
		Kind: kindName(run), Outcome: string(run.Outcome()),
	}
	if !successful(run) {
		// Nobody knows what the units that are missing from the counts would have added.
		r.Changes.Instead = "Changes not known"
	}
	if run.PR != 0 {
		r.Title = strings.TrimSpace(fmt.Sprintf("#%d %s", run.PR, v.title(run)))
	}
	switch {
	case run.Outcome() == store.IsRunning && !v.unfinished(run):
		r.Icon, r.Spin = "loader-circle", true
		r.Changes = changes{Instead: "Changes not known yet"}
	case run.EndedAt != nil:
		r.Sub += ", took " + took(run.EndedAt.Sub(run.StartedAt))
	default:
		r.Sub += ", end not known"
	}
	return r
}

func (v *view) history(kind, outcome string, inAll int) historyBody {
	body := historyBody{Text: "Newest first.", NoRuns: noRuns}
	if inAll > maxRuns {
		body.Text = fmt.Sprintf("Newest first. Only the newest %d of %d are listed.", maxRuns, inAll)
	}
	kinds, outcomes := make(map[string]bool), make(map[string]bool)
	for _, run := range v.all {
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

var noRuns = empty{"history", "No runs yet", "Runs appear here as soon as they start."}

func (v *view) overview() overviewBody {
	body := overviewBody{NoRuns: noRuns}
	for _, run := range v.all[:min(recentRuns, len(v.all))] {
		body.Recent = append(body.Recent, v.row(run))
	}
	if v.server == nil {
		body.NoPullRequests = empty{"git-pull-request", "Open pull requests aren’t known",
			"gruntled serve hasn’t saved them yet, or what it saved can’t be read."}
	} else {
		body.NoPullRequests = empty{"git-pull-request", "No open pull requests", "New ones are usually picked up within a minute."}
		for _, pr := range v.server.PullRequests {
			body.PullRequests = append(body.PullRequests, v.pullRequest(pr))
		}
	}
	if v.server != nil && v.server.Blocked != nil {
		body.Status, body.Recovery = v.blocked(*v.server.Blocked), recovery
		return body
	}

	apply, drift := v.last(kindApply), v.last(result.KindDrift)
	applied := apply == nil || apply.Outcome() == store.Applied
	if apply != nil && drift != nil && drift.StartedAt.Before(apply.StartedAt) {
		// Whatever it found was before the apply.
		drift = nil
	}
	switch {
	case !applied:
		body.Status = v.headline(apply)
		body.Status.Meta, body.Status.GitHub = nil, ""
		body.Status.Text = "The apply was " + v.moment(apply.StartedAt).sentence() + ". " + body.Status.Text
		body.Attention = append(body.Attention, attention{
			Tone: "bad", Icon: "rocket", Title: body.Status.Title, Text: "Infrastructure and code may differ until an apply succeeds.",
			Button: "View apply", Href: "/runs/" + apply.ID, Lines: v.firstError(apply),
		})
	case drift != nil:
		body.Status = v.headline(drift)
		body.Status.Meta, body.Status.GitHub = nil, ""
	case apply != nil:
		body.Status = statusCard{Tone: "ok", Icon: "circle-check", Title: "The last apply succeeded",
			Text: amount(len(apply.Units), "unit") + " applied " + v.moment(apply.StartedAt).sentence() + ". Drift hasn’t been checked since."}
	default:
		body.Status = statusCard{Tone: "quiet", Icon: "radar", Title: "Drift hasn’t been checked yet",
			Text: "After a drift check, this shows whether the infrastructure matches the code."}
	}
	if drift != nil && drift.Outcome() != store.Clean {
		body.Attention = append(body.Attention, v.driftAttention(drift))
	}
	if v.server != nil {
		for _, pr := range v.server.PullRequests {
			if run := v.planOf(pr); run != nil {
				if item := v.riskyPlan(run); item != nil {
					body.Attention = append(body.Attention, *item)
				}
			}
		}
	}
	return body
}

// last returns the newest run of a kind that is over, or nil.
func (v *view) last(kind result.Kind) *store.SavedRun {
	for _, run := range v.all {
		if run.Kind == kind && (run.Outcome() != store.IsRunning || v.unfinished(run)) {
			return run
		}
	}
	return nil
}

// planOf returns the newest plan of a pull request's newest commit, or nil. An older commit's plan says nothing about it.
func (v *view) planOf(pr store.OpenPullRequest) *store.SavedRun {
	for _, run := range v.all {
		if run.Kind == result.KindPlan && run.PR == pr.Number && run.Head == pr.Head && pr.Head != "" {
			return run
		}
	}
	return nil
}

func (v *view) pullRequest(pr store.OpenPullRequest) row {
	r := row{Icon: "git-pull-request", Title: strings.TrimSpace(fmt.Sprintf("#%d %s", pr.Number, oneLine(pr.Title))),
		Sub: "Waiting for a plan of its newest commit", Result: badge{"Not planned yet", "quiet", ""}, Changes: changes{Instead: "Changes not known yet"}}
	if pr.Skipped != "" {
		r.Result, r.Changes.Instead = badge{"Not planned", "quiet", ""}, "Never planned"
		r.Sub = map[string]string{"fork": "From a fork", "other_branch": "Targets another branch"}[pr.Skipped]
		return r
	}
	run := v.planOf(pr)
	if run == nil {
		return r
	}
	r.Href = "/runs/" + run.ID
	at := v.moment(run.StartedAt)
	when := strings.TrimPrefix(at.short(), "Today ")
	if day := at.day(); day == "Yesterday" {
		when = strings.ToLower(when)
	}
	switch {
	case run.Outcome() == store.IsRunning && !v.unfinished(run):
		r.Icon, r.Spin, r.Sub, r.Result = "loader-circle", true, "Started "+when, badge{"Planning", "info", ""}
	case run.Outcome() == store.Planned:
		r.Sub, r.Result, r.Changes = "Planned "+when, riskBadge(risk(run)), countBadges(run.Units...)
	default:
		r.Sub, r.Result, r.Changes = "Started "+when, v.resultBadge(run), countBadges(run.Units...)
		r.Changes.Instead = "Changes not known"
	}
	return r
}

// risk works out the risk level again, so that it can't disagree with the counts next to it.
func risk(run *store.SavedRun) result.Risk {
	var units []result.Unit
	for _, unit := range run.Units {
		u := result.Unit{Name: unit.Name, Status: unit.Status}
		if unit.Counts != nil {
			u.Counts = *unit.Counts
		}
		units = append(units, u)
	}
	return result.RunRisk(units)
}

func riskBadge(risk result.Risk) badge {
	switch risk {
	case result.None:
		return badge{"No risk", "quiet", ""}
	case result.Low:
		return badge{"Low risk", "ok", ""}
	case result.Medium:
		return badge{"Medium risk", "warn", ""}
	}
	return badge{"High risk", "bad", ""}
}

// names lists a few units by their short names.
func names(l layout, units []store.SavedUnit) string {
	const most = 3
	var parts []string
	for _, unit := range units[:min(most, len(units))] {
		parts = append(parts, l.name(unit.Name))
	}
	if rest := len(units) - most; rest > 0 {
		parts = append(parts, fmt.Sprintf("%d more", rest))
	}
	return join(parts)
}

func layoutOf(run *store.SavedRun) layout {
	var units []string
	for _, unit := range run.Units {
		units = append(units, unit.Name)
	}
	return newLayout(units)
}

func withStatus(run *store.SavedRun, statuses ...result.Status) []store.SavedUnit {
	var found []store.SavedUnit
	for _, unit := range byRisk(run.Units) {
		if slices.Contains(statuses, unit.Status) {
			found = append(found, unit)
		}
	}
	return found
}

// toDo writes counts as in "1 to destroy and 2 to replace".
func toDo(counts result.Counts) string {
	var parts []string
	for _, kind := range changeKinds {
		if n := kind.count(counts); n > 0 {
			if kind.name == "output" {
				parts = append(parts, amount(n, "output")+" to change")
			} else {
				parts = append(parts, fmt.Sprintf("%d to %s", n, kind.name))
			}
		}
	}
	return join(parts)
}

func (v *view) driftAttention(run *store.SavedRun) attention {
	item := attention{Tone: "warn", Icon: "radar", Button: "View drift check", Href: "/runs/" + run.ID}
	if run.Outcome() != store.Drifted {
		item.Title = "The last drift check didn’t cover everything"
		item.Text = "So nobody knows whether the infrastructure matches the code. It started " + v.moment(run.StartedAt).sentence() + "."
		item.Lines = v.firstError(run)
		return item
	}
	first := run.StartedAt
	for _, older := range v.all {
		if !older.StartedAt.Before(run.StartedAt) {
			continue
		}
		if older.Kind == kindApply || older.Outcome() == store.Clean {
			break
		}
		if older.Outcome() == store.Drifted {
			first = older.StartedAt
		}
	}
	changed, l := withStatus(run, result.Changes), layoutOf(run)
	all, _ := sum(changed)
	item.Title = "Drift in " + names(l, changed)
	item.Text = toDo(all) + ". First seen " + v.moment(first).sentence() + "."
	item.Button = "View drift"
	item.Lines = v.preview(run, l, changed, false)
	return item
}

// riskyPlan returns nil unless the plan of a pull request needs a careful look.
func (v *view) riskyPlan(run *store.SavedRun) *attention {
	l, pr := layoutOf(run), fmt.Sprintf("#%d", run.PR)
	item := &attention{Tone: "bad", Icon: "git-pull-request", Href: "/runs/" + run.ID}
	if run.Outcome() == store.IsRunning && !v.unfinished(run) || successful(run) && risk(run) != result.High {
		return nil
	}
	if !successful(run) {
		item.Title, item.Text, item.Button = pr+" has no complete plan", v.incomplete(run), "View run"
		item.Lines = v.firstError(run)
		return item
	}
	var risky []store.SavedUnit
	for _, unit := range byRisk(run.Units) {
		if c := unit.Counts; c != nil && c.Destroy+c.Replace+c.Forget > 0 {
			risky = append(risky, unit)
		}
	}
	all, _ := sum(risky)
	var verbs []string
	for _, verb := range []struct {
		text  string
		count int
	}{{"destroys", all.Destroy}, {"replaces", all.Replace}, {"forgets", all.Forget}} {
		if verb.count > 0 {
			verbs = append(verbs, verb.text)
		}
	}
	item.Title = pr + " " + join(verbs) + " resources"
	item.Text = join(slices.DeleteFunc([]string{
		toDo(result.Counts{Destroy: all.Destroy}), toDo(result.Counts{Replace: all.Replace}), toDo(result.Counts{Forget: all.Forget}),
	}, func(part string) bool { return part == "" })) + ", in " + names(l, risky) + "."
	item.Button = "Review plan"
	item.Lines = v.preview(run, l, risky, true)
	return item
}

// preview shows the most important lines of some units' plans.
func (v *view) preview(run *store.SavedRun, l layout, units []store.SavedUnit, risky bool) []line {
	var lines []line
	for _, unit := range units {
		if len(lines) > previewLines {
			break
		}
		text, _, err := run.PlanText(unit.Name, mostText)
		if err != nil {
			continue
		}
		if found := highlights(text, risky); len(found) > 0 {
			lines = append(append(lines, line{"about", "# " + l.name(unit.Name)}), found...)
		}
	}
	return shorten(lines)
}

func shorten(lines []line) []line {
	if len(lines) > previewLines {
		lines = append(lines[:previewLines-1:previewLines-1], line{"about", "# and more"})
	}
	return lines
}

// firstError shows the start of the first unit's error, or nothing.
func (v *view) firstError(run *store.SavedRun) []line {
	for _, unit := range withStatus(run, result.Failed, result.Unknown) {
		if text, _, err := run.ErrorText(unit.Name, mostText); err == nil && strings.TrimSpace(text) != "" {
			return shorten(append([]line{{"about", "# " + layoutOf(run).name(unit.Name)}}, errorLines(text)...))
		}
	}
	return nil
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

func (v *view) blocked(b store.Blocked) statusCard {
	marked := make(map[string]bool)
	var shown []string
	for _, unit := range b.Units {
		marked[unit] = true
		shown = append(shown, oneLine(unit))
	}
	units := slices.Clone(b.Units)
	for _, run := range v.all {
		if len(run.Units) > 0 {
			for _, unit := range run.Units {
				if !marked[unit.Name] {
					units = append(units, unit.Name)
				}
			}
			break
		}
	}
	slices.Sort(units)
	return statusCard{
		Tone: "bad", Icon: "octagon-x", Title: "Applies are blocked: state wasn’t saved",
		Text: "The apply " + v.moment(b.Since).sentence() + " changed", Code: cmp.Or(join(shown), "a unit"),
		TextAfter: ", but its state couldn’t be written to storage. Pull requests are still planned. " +
			"Nothing will be applied until the state is recovered.",
		Map: newUnitMap(units, marked, "bad", "octagon-x", "state not saved", "not affected"),
	}
}

func commands(lines ...string) (split [][]string) {
	for _, l := range lines {
		split = append(split, strings.Split(l, " "))
	}
	return split
}

// recovery is what section 9 of docs/design.md says about a blocked state.
var recovery = []recoveryStep{
	{1, "Open a shell in the runner container, then go to the unit’s directory in the apply checkout.",
		commands("find /data/work/apply -name errored.tfstate")},
	{2, "Compare the serial number of the saved file with the stored state. Continue only if the saved file’s is higher.",
		commands("tofu state pull | jq .serial", "jq .serial errored.tfstate")},
	{3, "Push the saved state, then move the file out of the checkout.", commands("tofu state push errored.tfstate")},
	{4, "Allow applies again. This refuses if a recovery file is still there.", commands("gruntled unblock")},
}

// byRisk returns the units in the order in which they need attention.
func byRisk(units []store.SavedUnit) []store.SavedUnit {
	rank := func(u store.SavedUnit) int {
		c := plannedCounts(u)
		switch {
		case u.Status == result.Failed:
			return 0
		case u.Status == result.Unknown:
			return 1
		case u.Status == result.Blocked:
			return 2
		case c == nil:
			return 3
		case c.Destroy+c.Forget > 0:
			return 4
		case c.Replace > 0:
			return 5
		case c.Update+c.Import+c.Move > 0:
			return 6
		case *c != (result.Counts{}):
			return 7
		}
		return 8
	}
	sorted := slices.Clone(units)
	slices.SortStableFunc(sorted, func(a, b store.SavedUnit) int { return rank(a) - rank(b) })
	return sorted
}

func runTitle(run *store.SavedRun, title string) string {
	if run.PR != 0 {
		return strings.TrimSpace(fmt.Sprintf("#%d %s", run.PR, title))
	}
	return kindName(run)
}

var (
	repoName   = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
	commitHash = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
)

// gitHubURL returns where a run belongs on GitHub, or nothing if that isn't known.
func (v *view) gitHubURL(run *store.SavedRun) string {
	switch {
	case v.server == nil || !repoName.MatchString(v.server.Repo):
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
	case store.WasInterrupted:
		if run.Kind == kindApply {
			return "It was stopped before it finished, so some units may have been applied."
		}
		return "It was stopped before it finished."
	case store.IsRunning:
		return "It never recorded an end, for example because gruntled was killed."
	case store.Unknown:
		return "The saved files can’t be relied on: " + oneLine(run.Problem) + "."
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
		return "It failed before its units were known. Its log says why."
	case len(parts) == 0:
		return "Its log says why."
	}
	return upperFirst(join(parts)) + "."
}

func upperFirst(text string) string {
	if text == "" {
		return ""
	}
	return strings.ToUpper(text[:1]) + text[1:]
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
		if v.unfinished(run) {
			card.Lead = "Not finished:"
			card.Text = "Another run has started since, and this one never recorded an end, for example because gruntled was killed. Nothing is known about its result."
			return card
		}
		card.Tone, card.Icon, card.Lead = "info", kindIcon(run), "Running:"
		card.Text = "It started " + at.sentence() + ". Reload the page to see whether it has finished."
	case store.Planned:
		card.Icon = kindIcon(run)
		level := risk(run)
		all, _ := sum(run.Units)
		card.Tone = riskBadge(level).Tone
		card.Lead = riskBadge(level).Text + ":"
		switch {
		case level == result.High:
			card.Text = risky(all) + " In all, "
		case len(changed) == 0:
			card.Text = "none of the " + amount(len(run.Units), "unit") + " change."
			return card
		default:
			card.Text = "nothing will be destroyed or replaced. In all, "
		}
		card.Text += changing(len(changed), len(run.Units))
	case store.Clean:
		card.Tone, card.Icon = "ok", "circle-check"
		card.Title = "All " + amount(len(run.Units), "unit") + " match the code"
		if len(run.Units) == 1 {
			card.Title = "The only unit matches the code"
		}
		card.Text = "Last checked " + at.sentence() + "."
		if v.server != nil && v.server.NextDriftCheck != nil && v.server.NextDriftCheck.After(v.now) {
			card.Text += " The next drift check is " + v.moment(*v.server.NextDriftCheck).sentence() + "."
		}
		card.Map = runMap(run, nil)
	case store.Drifted:
		card.Tone, card.Icon = "warn", "triangle-alert"
		card.Title = amount(len(changed), "unit") + " have drifted"
		if len(changed) == 1 {
			card.Title = "1 unit has drifted"
		}
		switch rest := len(run.Units) - len(changed); rest {
		case 0:
			card.Text = "No unit matched the code at the check " + at.sentence() + "."
		case 1:
			card.Text = "The other one matches the code, as of the check " + at.sentence() + "."
		default:
			card.Text = fmt.Sprintf("The other %d match the code, as of the check %s.", rest, at.sentence())
		}
		card.Text += " The next apply will undo the drift."
		card.Map = runMap(run, changed)
	case store.Applied:
		card.Tone, card.Icon, card.Title = "ok", "circle-check", "Applied to "+amount(len(run.Units), "unit")
		card.Text = "Every unit was applied, " + at.sentence() + "."
		if all, _ := sum(run.Units); all != (result.Counts{}) {
			card.Text += " The plan just before had " + toDo(all) + "."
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
	if run.Attempt > 1 || run.Kind == kindApply && run.Attempt == 1 && !successful(run) {
		items = append(items, meta{Icon: "rotate-ccw", Text: fmt.Sprintf("Attempt %d", run.Attempt)})
	}
	return items
}

func (v *view) run(run *store.SavedRun) runBody {
	body := runBody{Status: v.headline(run), IndexTitle: "Units that change", PlansTitle: "Plans, riskiest first"}
	if run.Outcome() == store.IsRunning {
		// Anything else that was saved is only a part.
		return body
	}
	if !successful(run) {
		body.IndexTitle, body.PlansTitle = "Units to look at", "What happened"
	}
	apply := run.Kind == kindApply
	if apply {
		body.PlansTitle = "What happened"
	}
	if all, complete := sum(run.Units); complete && successful(run) && !apply && all != (result.Counts{}) {
		for i, kind := range changeKinds {
			// The first four are always shown, and the others are rare.
			if n := kind.count(all); n > 0 || i < 4 {
				name := kind.name
				if name == "output" {
					name = "change outputs"
				}
				body.Totals = append(body.Totals, total{name, kind.tone, n})
			}
		}
	}

	l := layoutOf(run)
	var blocked, same []store.SavedUnit
	for i, unit := range byRisk(run.Units) {
		c := plannedCounts(unit)
		if unit.Status == result.NoChanges || unit.Status == unitApplied && c != nil && *c == (result.Counts{}) {
			same = append(same, unit)
			continue
		}
		if _, _, err := run.ErrorText(unit.Name, 0); unit.Status == result.Blocked && err != nil {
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
	if len(same) > 0 {
		body.Plans = append(body.Plans, plan{Name: amount(len(same), "unit") + " with no changes", Names: unitNames(same),
			Open: len(body.Plans) == 0 && run.Outcome() == store.Planned})
	}
	if len(body.Index) == 0 && run.Outcome() != store.DidFail && !apply {
		body.PlansTitle = "Units"
	}
	if !successful(run) {
		body.Log = v.log(run)
		body.Log.Open = len(run.Units) == 0
	}
	return body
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
	bad := unit.Status != result.Changes && unit.Status != unitApplied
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
	case unitApplied:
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
	add := func(what string, read func(string, int) (string, bool, error), lines func(string) []line) (found bool) {
		text, cut, err := read(unit.Name, min(mostText, v.textLeft))
		if err != nil || strings.TrimSpace(text) == "" && !cut {
			return false
		}
		v.textLeft -= len(text)
		if cut {
			block.Notes = append(block.Notes, fmt.Sprintf("This %s is too long to show in full. The whole text is in the run’s directory, %s.", what, run.ID))
		}
		if text != "" {
			block.Texts = append(block.Texts, lines(text))
		}
		return true
	}
	if bad && !add("error", run.ErrorText, errorLines) {
		block.Notes = append(block.Notes, "There is no error text for this unit. The log below may say why.")
	}
	if add("plan", run.PlanText, planLines) {
		if bad {
			block.Notes = append(block.Notes, "The plan of this unit follows. It may be incomplete, and nothing says that it was applied.")
		}
	} else if planned && !bad {
		block.Notes = append(block.Notes, "The text of this plan is missing or can’t be read, so only its counts are known.")
	}
	return block
}

func (v *view) log(run *store.SavedRun) *plan {
	block := &plan{Name: "What Terragrunt and OpenTofu printed"}
	text, cut, err := run.LogEnd(mostLog)
	if err != nil || strings.TrimSpace(text) == "" {
		block.Notes = []string{"No log was saved."}
		return block
	}
	if cut {
		block.Notes = []string{"Only the end is shown."}
	}
	block.Texts = [][]line{errorLines(text)}
	return block
}
