package ui

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

const (
	recentRuns = 5
	// previewLines keeps the cards on the overview small, and previewText is enough of an error for them.
	previewLines = 12
	previewText  = 64 << 10
)

type attention struct {
	Tone, Icon, Title, Text, Button, Href string
	Preview                               *code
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

func (v *view) overview() overviewBody {
	body := overviewBody{NoRuns: noRuns}
	for _, run := range v.runs.Newest(recentRuns) {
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

	apply, drift := v.last(result.KindApply), v.last(result.KindDrift)
	applied := apply == nil || apply.Outcome() == store.Applied
	if apply != nil && drift != nil && drift.StartedAt.Before(apply.StartedAt) {
		// Whatever it found was before the apply.
		drift = nil
	}
	// The runs don't show this if a server was killed during an apply. The status can be older than the last apply.
	var notConverged *time.Time
	if v.server != nil && v.server.NotConverged != nil && (apply == nil || apply.StartedAt.Before(*v.server.NotConverged) || !applied) {
		notConverged, drift = v.server.NotConverged, nil
	}
	// The runs don't show this either, because none of them has ended.
	var crashed *time.Time
	if v.server != nil && v.server.DriftCheckCrashed != nil && (drift == nil || drift.StartedAt.Before(*v.server.DriftCheckCrashed)) &&
		(apply == nil || apply.StartedAt.Before(*v.server.DriftCheckCrashed)) {
		crashed, drift = v.server.DriftCheckCrashed, nil
	}
	switch {
	case v.unreadable:
		body.Status = statusCard{Tone: "warn", Icon: "circle-question-mark", Title: "The server’s status can’t be read",
			Text: "So nobody knows whether applies are blocked or which pull requests are open. gruntled serve saves it again after its next poll."}
	case !applied:
		body.Status = v.headline(apply)
		body.Status.Meta, body.Status.GitHub = nil, ""
		body.Status.Text = "The apply was " + v.moment(apply.StartedAt).sentence() + ". " + body.Status.Text
	case notConverged != nil:
		body.Status = statusCard{Tone: "bad", Icon: "circle-x", Title: "The last apply didn’t succeed",
			Text: "An apply that started " + v.moment(*notConverged).sentence() + " didn’t succeed, so nobody knows whether the infrastructure matches the code. " +
				"Drift isn’t checked until an apply succeeds."}
	case crashed != nil:
		body.Status = statusCard{Tone: "bad", Icon: "circle-x", Title: "The last drift check failed",
			Text: "gruntled was stopped during each attempt, the last time before " + v.moment(*crashed).sentence() + ". So nobody knows whether the infrastructure matches the code." + v.nextDriftCheck()}
	case drift != nil:
		body.Status = v.headline(drift)
		body.Status.Meta, body.Status.GitHub = nil, ""
	case apply != nil:
		body.Status = statusCard{Tone: "ok", Icon: "circle-check", Title: "The last apply succeeded",
			Text: amount(len(apply.Units), "unit") + " applied " + v.moment(apply.StartedAt).sentence() + ". Drift hasn’t been checked since." + v.nextDriftCheck()}
	default:
		body.Status = statusCard{Tone: "quiet", Icon: "radar", Title: "Drift hasn’t been checked yet",
			Text: "After a drift check, this shows whether the infrastructure matches the code." + v.nextDriftCheck()}
	}
	if !applied {
		text := "Infrastructure and code may differ until an apply succeeds."
		if apply.AllApplied {
			text = v.incomplete(apply)
		}
		if notConverged != nil && v.server.NextDriftCheck != nil {
			text += " Drift isn’t checked until then."
		}
		body.Attention = append(body.Attention, attention{
			Tone: "bad", Icon: "rocket", Title: v.headline(apply).Title, Text: text,
			Button: "View apply", Href: "/runs/" + apply.ID, Preview: firstError(apply),
		})
	}
	if drift != nil && drift.Outcome() != store.Clean {
		body.Attention = append(body.Attention, v.driftAttention(drift))
	}
	if v.server != nil {
		for _, pr := range v.server.PullRequests {
			if pr.Skipped != "" {
				// It may have been planned before, but merging it no longer changes anything that is applied.
				continue
			}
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
	for run := range v.runs.Of(0, kind) {
		if run.Outcome() != store.IsRunning {
			return run
		}
	}
	return nil
}

// planOf returns the newest plan of a pull request's newest commit, or nil. An older commit's plan says nothing about it.
// If a newer plan doesn't say which commit it was for, it could be this one.
func (v *view) planOf(pr store.OpenPullRequest) *store.SavedRun {
	for run := range v.runs.Of(pr.Number, result.KindPlan) {
		if run.Head == pr.Head || run.Head == "" {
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
		for range v.runs.Of(pr.Number, result.KindPlan) {
			r.Changes.Instead = "Older plans no longer count"
			break
		}
		if pr.Skipped == result.NoInfrastructureChanges {
			r.Sub, r.Result, r.Changes.Instead = "Its newest commit changes no infrastructure files", badge{"Nothing to plan", "quiet", ""}, "No infrastructure changes"
			return r
		}
		r.Sub = cmp.Or(map[result.NotPlanned]string{result.Fork: "From a fork", result.OtherBranch: "Targets another branch"}[pr.Skipped],
			"Skipped for a reason that this version of gruntled doesn’t know")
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
	case run.Outcome() == store.IsRunning:
		r.Icon, r.Spin, r.Sub, r.Result = "loader-circle", true, "Started "+when, badge{"Planning", "info", ""}
	case run.Outcome() == store.Planned:
		r.Sub, r.Result, r.Changes = "Planned "+when, riskBadge(run.Risk()), runBadges(run)
		if n := len(run.RemovedUnits); n > 0 {
			r.Sub += ", removes " + amount(n, "unit")
		}
	default:
		r.Sub, r.Result, r.Changes = "Started "+when, resultBadge(run), runBadges(run)
	}
	if pr.Retried == run.ID {
		r.Sub = "Waiting to be planned again"
	}
	return r
}

func (v *view) driftAttention(run *store.SavedRun) attention {
	item := attention{Tone: "warn", Icon: "radar", Button: "View drift check", Href: "/runs/" + run.ID}
	if run.Outcome() != store.Drifted {
		item.Title = "The last drift check didn’t cover everything"
		item.Text = "So nobody knows whether the infrastructure matches the code. It started " + v.moment(run.StartedAt).sentence() + "."
		item.Preview = firstError(run)
		return item
	}
	first, passed := run.StartedAt, false
	for older := range v.runs.Of(0, result.KindDrift, result.KindApply) {
		if !passed {
			passed = older.ID == run.ID
			continue
		}
		if older.Kind == result.KindApply || older.Outcome() == store.Clean {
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
	item.Preview = preview(run, l, changed, false)
	return item
}

// riskyPlan returns nil unless the plan of a pull request needs a careful look.
func (v *view) riskyPlan(run *store.SavedRun) *attention {
	l, pr := layoutOf(run), fmt.Sprintf("#%d", run.PR)
	item := &attention{Tone: "bad", Icon: "git-pull-request", Href: "/runs/" + run.ID}
	if run.Outcome() == store.IsRunning || run.Outcome().Successful() && run.Risk() != result.High {
		return nil
	}
	if !run.Outcome().Successful() {
		item.Title, item.Text, item.Button = pr+" has no complete plan", v.incomplete(run), "View run"
		if why := notPlanned[run.NotPlanned]; why.title != "" {
			item.Title = pr + " " + why.attention
		}
		item.Preview = firstError(run)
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
	item.Preview = preview(run, l, risky, true)
	return item
}

// preview shows the most important lines of some units' plans, and names the plans that it can't search.
func preview(run *store.SavedRun, l layout, units []store.SavedUnit, risky bool) *code {
	var lines []line
	for _, unit := range units {
		if len(lines) > previewLines {
			break
		}
		name := "# " + l.name(unit.Name)
		text, cut, err := run.PlanText(unit.Name, mostText)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			lines = append(lines, line{"about", name + ": its plan is missing"})
			continue
		case err != nil:
			lines = append(lines, line{"about", name + ": its plan can’t be read"})
			continue
		}
		if found := highlights(text, risky); len(found) > 0 {
			lines = append(append(lines, line{"about", name}), found...)
		}
		if cut {
			lines = append(lines, line{"about", name + ": its plan is too long to search all of it"})
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return &code{"The most important changes", shorten(lines)}
}

func shorten(lines []line) []line {
	if len(lines) > previewLines {
		lines = append(lines[:previewLines-1:previewLines-1], line{"about", "# and more"})
	}
	return lines
}

// firstError shows the start of the first unit's error, or nothing.
func firstError(run *store.SavedRun) *code {
	for _, unit := range withStatus(run, result.Failed, result.Unknown) {
		name := "# " + layoutOf(run).name(unit.Name)
		text, _, err := run.ErrorText(unit.Name, previewText)
		switch {
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return &code{"The first error", []line{{"about", name + ": its error can’t be read"}}}
		case strings.TrimSpace(text) != "":
			lines, _, _ := fit(text, errorLine, previewText)
			return &code{"The first error", shorten(append([]line{{"about", name}}, lines...))}
		}
	}
	return nil
}

func (v *view) blocked(b store.Blocked) statusCard {
	const rest = "Pull requests are still planned. Nothing will be applied until the state is recovered."
	if len(b.Units) == 0 {
		// It can come from a hook, also in a pull request's plan. So nobody knows which units aren't affected either.
		card := statusCard{Tone: "bad", Icon: "octagon-x", Title: "Applies are blocked: a state may not be saved"}
		card.Text = "It isn’t known which unit it belongs to, or since when. " + rest
		if !b.Since.IsZero() {
			card.Text = "Something that ran " + v.moment(b.Since).sentence() + " may have changed resources without saving their state. " +
				"It isn’t known which unit it was. " + rest
		}
		return card
	}
	marked := make(map[string]bool)
	var shown []string
	for _, unit := range b.Units {
		marked[unit] = true
		shown = append(shown, oneLine(unit))
	}
	units := slices.Clone(b.Units)
	for run := range v.runs.Of(0) {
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
		Text: "The apply " + v.moment(b.Since).sentence() + " changed", Code: join(shown),
		TextAfter: ", but its state couldn’t be written to storage. " + rest,
		Map:       newUnitMap(units, marked, "bad", "octagon-x", "state not saved", "not affected"),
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
	{1, "Open a shell in the runner container. It lacks the secrets that Terragrunt needs, so load them first. Then find the saved file. If there are several, do steps 2 and 3 for each. Go to the unit’s " +
		"directory in the same checkout. If the file is empty or missing, OpenTofu may have printed the state into a .stderr file " +
		"instead, which the second command finds. Then copy its line that starts with { to a new file in /scratch, and use that. " +
		"Delete nothing before you have looked there. An about.txt next to the file says where a pull request’s plan left it. Then use " +
		"a checkout of that pull request. If it says that files weren’t kept, compare the real resources with the stored state.",
		commands(`for secret in /secrets/terragrunt/*; do export "${secret##*/}=$(cat "$secret")"; done`, "find /data/work -name errored.tfstate", "grep -l '^{' /data/state/blocked/*.stderr", `file="<path of the file>"`)},
	{2, "Decrypt a copy in memory, and compare it with the stored state. Continue only if the copy’s serial is higher and the lineage " +
		"is the same. Only after a unit’s first apply is another lineage fine.",
		commands("dir=$(mktemp -d -p /scratch)", `cp "$file" "$dir/terraform.tfstate"`, `(cd "$dir" && TF_WORKSPACE= tofu state pull >recovered.tfstate)`,
			`grep -oE '"(serial|lineage)": *[^,]*' "$dir/recovered.tfstate"`, `terragrunt state pull | grep -oE '"(serial|lineage)": *[^,]*'`)},
	{3, "Push the copy, then delete it and the saved file. If the failed apply left its lock behind, remove that first with terragrunt force-unlock.",
		commands(`terragrunt state push "$dir/recovered.tfstate"`, `rm -r "$dir" "$file"`)},
	{4, "Allow applies again. This refuses if a file with an unsaved state is still there. If the state was in a .stderr file, delete that first. " +
		"The commit that lost the state isn’t applied again, so push a new one, which can be empty.", commands("gruntled unblock")},
}
