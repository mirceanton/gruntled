package ui

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

const (
	// contactLost is how much longer than its poll interval the server may be silent, whether or not something runs. While
	// GitHub is unavailable it polls less often, but at least every 15 minutes or as often as its interval says.
	contactLost = 20 * time.Minute
	// Texts can be of any size, and a page must fit in memory. mostText is how much of one file is read, and pageText is
	// how much HTML all texts of a page may become.
	mostText = 1 << 20
	pageText = 16 << 20
	// The log has its own limits, so that long plans can't keep it from being shown.
	mostLog     = 256 << 10
	mostLogHTML = 1 << 20
)

// page is everything that a template needs.
type page struct {
	Title               string
	RepoOwner, RepoName string
	// RepoURL is empty if the repo's name isn't one that GitHub could have.
	RepoURL      string
	Nav          []navLink
	Now, NowTone string
	Body         any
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
	// Retry is set if the run can be retried.
	Retry *retry
}

// retry is the button that asks for another plan, or says that somebody did.
type retry struct {
	Action    string
	Requested bool
}

type meta struct{ Icon, Code, Text, CodeAfter string }

type empty struct{ Icon, Title, Text string }

// view builds the pages from what is known at one moment.
type view struct {
	now    time.Time
	server *store.ServerStatus
	// unreadable means that the server saved something about itself, but nobody knows what.
	unreadable bool
	runs       *store.Runs
	// requests is the directory for requests to the server. It is empty if this UI can't make any.
	requests string
	// textLeft is how much more HTML the texts on this page may become.
	textLeft int
}

func newView(now time.Time, runs *store.Runs) *view {
	return &view{now: now, runs: runs, textLeft: pageText}
}

func (v *view) moment(t time.Time) *moment { return &moment{t, v.now} }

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
		if store.IsRepo(v.server.Repo) {
			p.RepoURL = "https://github.com/" + v.server.Repo
		}
	}
	p.Now, p.NowTone = v.activity()
	return p
}

// activity says what the server is doing. It never says that nothing is happening unless the server said so recently.
func (v *view) activity() (text, tone string) {
	tone = "quiet"
	for _, run := range v.runs.Newest(1) {
		if run.Outcome() != store.IsRunning {
			break
		}
		tone = "info"
		text = map[result.Kind]string{result.KindPlan: "Planning", result.KindDrift: "Checking for drift", result.KindApply: "Applying"}[run.Kind]
		if run.PR != 0 {
			text += fmt.Sprintf(" #%d", run.PR)
		}
		text += ". "
	}
	if v.unreadable {
		tone = "warn"
	}
	if v.server == nil {
		return text + "Server status not known", tone
	}
	polled := v.moment(v.server.PolledAt)
	switch {
	case v.now.Sub(polled.Time)-time.Duration(v.server.PollInterval)*time.Second > contactLost:
		return "No news from the server. It last checked GitHub " + polled.ago(), "warn"
	case v.server.Blocked != nil:
		text, tone = "Applies blocked. ", "quiet"
	case text == "":
		text = "Idle. "
	}
	return text + "Checked GitHub " + polled.ago(), tone
}

var changeTones = map[string]string{"create": "create", "update": "update", "replace": "replace", "destroy": "destroy",
	"forget": "bad", "import": "warn", "move": "warn", "output": "ok"}

// changeTone returns the tone of a kind of change. One that nobody has thought about yet stands out.
func changeTone(kind string) string { return cmp.Or(changeTones[kind], "warn") }

func kindName(run *store.SavedRun) string {
	switch run.Kind {
	case result.KindApply:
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
	case result.KindApply:
		return "rocket"
	case result.KindDrift:
		return "radar"
	}
	return "git-pull-request"
}

// notPlanned says why a run that failed planned nothing. attention is what the overview says about its pull request.
var notPlanned = map[result.NotPlanned]struct{ title, attention, text string }{
	result.MergeConflict: {"Merge conflict", "has a merge conflict", "The pull request conflicts with the branch it targets, so nothing was planned."},
	result.CommittedState: {"Unsaved state in the commit", "contains an unsaved state",
		"The pull request contains an errored.tfstate, so nothing was planned. The log says where. Recover the state and remove the file."},
	result.UnsavedState: {"State may not be saved", "may have left an unsaved state",
		"A hook in this plan may have applied something without saving its state. Applies are blocked, and this commit isn’t planned again. The log says more."},
	result.GaveUp: {"Gave up", "couldn’t be planned", fmt.Sprintf(
		"gruntled gave up after %d attempts. A new commit or a retry is tried again. The log and the earlier runs may say why.", result.MaxAttempts)},
	result.KilledEarly: {"Interrupted", "was interrupted", "gruntled was stopped before it started to apply any unit."},
	result.KilledSafely: {"Interrupted", "was interrupted",
		"gruntled was killed during the apply, so some units may not be applied. Every state is saved."},
	result.KilledUnsafely: {"State may not be saved", "may have left an unsaved state",
		"The apply was stopped before its end, and nobody knows whether every state was saved. This commit isn’t applied again, only the next push."},
	result.KilledLate: {"Details lost", "lost its details", "Every unit was applied, but gruntled was stopped before it could save the details."},
	result.ResultLost: {"Result lost", "lost its result", "gruntled was stopped before it could save how the apply ended. Nothing is known about its units."},
}

func resultBadge(run *store.SavedRun) badge {
	outcome := string(run.Outcome())
	if why := notPlanned[run.NotPlanned]; why.title != "" {
		outcome = why.title
	}
	switch run.Outcome() {
	case store.Planned:
		return badge{outcome, "quiet", ""}
	case store.Applied, store.Clean:
		return badge{outcome, "ok", "check"}
	case store.Drifted:
		return badge{outcome, "warn", "triangle-alert"}
	case store.DidFail, store.WasInterrupted, store.NotFinished:
		return badge{outcome, "bad", "x"}
	case store.WasBlocked:
		return badge{outcome, "bad", "octagon-x"}
	case store.IsRunning:
		return badge{outcome, "info", ""}
	}
	return badge{outcome, "warn", "circle-question-mark"}
}

func plannedCounts(unit store.SavedUnit) *result.Counts {
	return cmp.Or(unit.Counts, unit.PlannedCounts)
}

// sum adds up the changes of some units. missing is how many units it leaves out, because their changes aren't known.
func sum(units []store.SavedUnit) (all result.Counts, missing int) {
	for _, unit := range units {
		if c := plannedCounts(unit); c != nil {
			all = all.Plus(*c)
		} else {
			missing++
		}
	}
	return all, missing
}

// countBadges adds up the changes of some units, and says so if some aren't known.
func countBadges(units ...store.SavedUnit) changes {
	all, missing := sum(units)
	return badgesOf(all, missing == 0 && len(units) > 0)
}

// runBadges is like countBadges for a whole run. A run that nobody can rely on may have more units than it says.
func runBadges(run *store.SavedRun) changes {
	all, missing := sum(run.Units)
	c := badgesOf(all, missing == 0 && len(run.Units) > 0 && run.Outcome() != store.Unknown)
	if !run.Outcome().Successful() {
		c.Instead = "Changes not known"
	}
	return c
}

func badgesOf(all result.Counts, complete bool) changes {
	c := changes{Instead: "No changes"}
	for _, kind := range all.Each() {
		if kind.Count > 0 {
			c.Badges = append(c.Badges, badge{Text: fmt.Sprintf("%d %s", kind.Count, kind.Name), Tone: changeTone(kind.Name)})
		}
	}
	if !complete {
		c.Instead = "Changes not known"
		if len(c.Badges) > 0 {
			c.Badges = append(c.Badges, badge{Text: "rest not known", Tone: "quiet"})
		}
	}
	return c
}

func (v *view) row(run *store.SavedRun) row {
	r := row{
		Icon: kindIcon(run), Title: v.commitText(run), Sub: kindName(run), Href: "/runs/" + run.ID,
		Result: resultBadge(run), Changes: runBadges(run), When: v.moment(run.StartedAt),
		Kind: kindName(run), Outcome: string(run.Outcome()),
	}
	if run.PR != 0 {
		r.Title = strings.TrimSpace(fmt.Sprintf("#%d %s", run.PR, v.title(run)))
	}
	switch {
	case run.Outcome() == store.IsRunning:
		r.Icon, r.Spin = "loader-circle", true
		r.Changes = changes{Instead: "Changes not known yet"}
	case run.EndedAt != nil:
		r.Sub += ", took " + took(run.EndedAt.Sub(run.StartedAt))
	default:
		r.Sub += ", end not known"
	}
	return r
}

var noRuns = empty{"history", "No runs yet", "Runs appear here as soon as they start."}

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
	for _, kind := range counts.Each() {
		switch {
		case kind.Count == 0:
		case kind.Name == "output":
			parts = append(parts, amount(kind.Count, "output")+" to change")
		default:
			parts = append(parts, fmt.Sprintf("%d to %s", kind.Count, kind.Name))
		}
	}
	return join(parts)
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

func upperFirst(text string) string {
	if text == "" {
		return ""
	}
	return strings.ToUpper(text[:1]) + text[1:]
}
