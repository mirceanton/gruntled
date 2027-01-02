package ui_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// green reports whether the card at the top says that all is well.
func green(page string) bool { return strings.Contains(page, "card status ok") }

// What needs attention doesn't stop needing it because many other runs followed.
func TestOverviewLooksBeyondTheNewestRuns(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(20, 7, 0), units: []unit{{name: "app", status: "changes", counts: counts{"update": 1}, plan: "x"}}})
	r.save(t, savedRun{kind: "apply", status: "failed", start: at(20, 8, 0), units: []unit{{name: "app", status: "failed", err: "Error: no\n"}}})
	r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 7, title: "Risky", head: "aaa", start: at(20, 9, 0), units: []unit{
		{name: "app", status: "changes", counts: counts{"destroy": 9}, plan: "x"}}})
	for i := range 1001 {
		r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 8, head: "bbb", start: at(21, 0, 0).Add(time.Duration(i) * time.Second), units: []unit{{name: "app", status: "no_changes"}}})
	}
	r.serverStatus(t, now, []openPR{{Number: 7, Title: "Risky", Head: "aaa"}})
	page := r.get(t, "/", 200)
	inOrder(t, page, "Apply failed in app", "Needs attention", "Apply failed in app", "#7 destroys resources", "9 to destroy",
		"Open pull requests", "#7 Risky Planned", "High risk 9 destroy")
	without(t, page, "Not planned yet")
	inOrder(t, r.get(t, "/runs", 200), "Only the newest 1000 of 1004 are listed")

	// A drift check says what the infrastructure looks like now, and when that began can be long ago too.
	r.save(t, savedRun{kind: "apply", status: "succeeded", start: at(26, 7, 0), units: []unit{{name: "app", status: "applied"}}})
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 8, 0), units: []unit{{name: "app", status: "no_changes"}}})
	if page := r.get(t, "/", 200); !green(page) {
		t.Errorf("got %s", text(page))
	}
}

// A drift check doesn't make up for a failed apply of before.
func TestCleanDriftAfterFailedApply(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "apply", status: "failed", start: at(26, 8, 0), units: []unit{{name: "app", status: "failed", err: "Error: no\n"}}})
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 9, 0), units: []unit{{name: "app", status: "no_changes"}}})
	page := r.get(t, "/", 200)
	inOrder(t, page, "Apply failed in app", "Needs attention")
	if green(page) {
		t.Error("it looks as if all were well")
	}
}

// The ID still says which pull request a damaged run was for.
func TestDamagedPlanOfPullRequest(t *testing.T) {
	r := newResults(t)
	for i := range 2 {
		r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 7, title: "Change", head: "abc", start: at(26, 9, i), units: []unit{{name: "app", status: "no_changes"}}})
	}
	r.write(t, "runs/"+at(26, 9, 1).UTC().Format("20060102T150405Z")+"-plan-pr7/run.json", "{")
	r.serverStatus(t, now, []openPR{{Number: 7, Title: "Change", Head: "abc"}})
	page := r.get(t, "/", 200)
	inOrder(t, page, "Needs attention", "#7 has no complete plan", "run.json is damaged", "Open pull requests", "#7 Change", "Unknown Changes not known", "Recent runs")
	without(t, page, "No risk")
	inOrder(t, r.get(t, "/runs?kind=PR+plan", 200), "Showing 2 of 2 runs", "#7 Change PR plan", "Unknown", "#7 Change PR plan")
}

func TestActivity(t *testing.T) {
	blocked := []any{"blocked", map[string]any{"since": at(25, 20, 52).UTC(), "units": []string{"app"}}}
	for name, test := range map[string]struct {
		polled time.Duration
		more   []any
		want   string
	}{
		"planning":                 {20 * time.Second, nil, "Planning #7. Checked GitHub 20 seconds ago"},
		"silent during a plan":     {40 * time.Minute, nil, "No news from the server. It last checked GitHub 40 minutes ago"},
		"killed during a plan":     {6 * 24 * time.Hour, nil, "No news from the server. It last checked GitHub 6 days ago"},
		"blocked during a plan":    {35 * time.Second, blocked, "Applies blocked. Checked GitHub 35 seconds ago"},
		"blocked and then silence": {3 * time.Hour, blocked, "No news from the server. It last checked GitHub 3 hours ago"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newResults(t)
			r.save(t, savedRun{kind: "plan", status: "running", pr: 7, head: "abc", start: now.Add(-3 * time.Hour)})
			r.serverStatus(t, now.Add(-test.polled), nil, test.more...)
			page := r.get(t, "/", 200)
			inOrder(t, page, test.want)
			if busy := strings.HasPrefix(test.want, "Planning"); busy != strings.Contains(page, "<span class=\"info size-2") {
				t.Error("the colour doesn't fit")
			}
		})
	}
}

// It could have said that applies are blocked.
func TestStatusThatCannotBeRead(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 9, 0), units: []unit{{name: "app", status: "no_changes"}}})
	if page := r.get(t, "/", 200); !green(page) {
		t.Fatalf("without a server, a clean drift check is all there is to know: %s", text(page))
	}
	for name, content := range map[string]string{"damaged": "{", "newer": `{"schema": 2}`, "directory": ""} {
		path := filepath.Join(r.dir, "status.json")
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		if name == "directory" {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		} else {
			r.write(t, "status.json", content)
		}
		page := r.get(t, "/", 200)
		inOrder(t, page, "Server status not known", "The server’s status can’t be read", "nobody knows whether applies are blocked", "Open pull requests aren’t known")
		if green(page) {
			t.Errorf("%s: it looks as if all were well", name)
		}
	}
}

// Nothing is known about a server whose clock is wrong, or whose files are.
func TestPollInTheFuture(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 9, 0), units: []unit{{name: "app", status: "no_changes"}}})
	r.serverStatus(t, now.Add(time.Minute), nil)
	inOrder(t, r.get(t, "/", 200), "Checked GitHub just now")
	r.serverStatus(t, now.AddDate(73, 0, 0), nil)
	page := r.get(t, "/", 200)
	inOrder(t, page, "Server status not known", "The server’s status can’t be read")
	if green(page) || strings.Contains(text(page), "just now") {
		t.Errorf("got %s", text(page))
	}
}

func TestPullRequestsThatAreNeverPlanned(t *testing.T) {
	r := newResults(t)
	r.serverStatus(t, now, []openPR{{Number: 1, Title: "a", Head: "a", Skipped: "fork"}, {Number: 2, Title: "b", Head: "b", Skipped: "other_branch"}, {Number: 3, Title: "c", Head: "c", Skipped: "new"}})
	inOrder(t, r.get(t, "/", 200), "#1 a From a fork Not planned", "#2 b Targets another branch Not planned", "#3 c", "for a reason that this version of gruntled doesn’t know", "Not planned")
}

// There is nothing to wait for. An older commit may have had a plan.
func TestPullRequestWithoutInfrastructureChanges(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 1, title: "Docs", head: "abc", start: at(26, 9, 0), units: []unit{
		{name: "app", status: "changes", counts: counts{"destroy": 1}, plan: "x"}}})
	r.serverStatus(t, now, []openPR{{Number: 1, Title: "Docs", Head: "def", Skipped: "no_infrastructure_changes"}})
	page := r.get(t, "/", 200)
	inOrder(t, page, "#1 Docs Its newest commit changes no infrastructure files Nothing to plan No infrastructure changes", "Recent runs")
	without(t, page, "Waiting for a plan", "Needs attention")
}

func TestMergeConflict(t *testing.T) {
	r := newResults(t)
	id := r.save(t, savedRun{kind: "plan", status: "failed", pr: 4, title: "Old", head: "abc", start: at(26, 9, 0), notPlanned: "merge_conflict", log: "CONFLICT in a file\n"})
	r.serverStatus(t, now, []openPR{{Number: 4, Title: "Old", Head: "abc"}})
	const why = "The pull request conflicts with the branch it targets, so nothing was planned."
	inOrder(t, r.get(t, "/", 200), "Needs attention", "#4 has a merge conflict", why, "Open pull requests", "#4 Old", "Merge conflict", "Recent runs", "#4 Old", "Merge conflict")
	inOrder(t, r.get(t, "/runs/"+id, 200), "#4 Old", "Merge conflict:", why, "CONFLICT in a file")
	inOrder(t, r.get(t, "/runs?result=Failed", 200), "#4 Old", "Merge conflict")
}

func TestGaveUp(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "plan", status: "running", pr: 4, title: "Heavy", head: "abc", start: at(26, 8, 0)})
	id := r.save(t, savedRun{kind: "plan", status: "failed", pr: 4, title: "Heavy", head: "abc", start: at(26, 9, 0), notPlanned: "gave_up", log: "gave up\n"})
	r.serverStatus(t, now, []openPR{{Number: 4, Title: "Heavy", Head: "abc"}})
	const why = "gruntled gave up after 5 attempts. A new commit or a retry is tried again."
	inOrder(t, r.get(t, "/", 200), "Needs attention", "#4 couldn’t be planned", why, "Open pull requests", "#4 Heavy", "Gave up", "Recent runs", "Gave up", "Not finished")
	inOrder(t, r.get(t, "/runs/"+id, 200), "#4 Heavy", "Gave up:", why)
}

func TestRemovedUnits(t *testing.T) {
	r := newResults(t)
	id := r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 5, title: "Clean up", head: "abc", start: at(26, 9, 0),
		units: []unit{{name: "app", status: "no_changes"}}, removedUnits: []string{"dns", "old/<b>"}})
	r.serverStatus(t, now, []openPR{{Number: 5, Title: "Clean up", Head: "abc"}})
	inOrder(t, r.get(t, "/", 200), "#5 Clean up Planned", "removes 2 units", "No risk")
	inOrder(t, r.get(t, "/runs/"+id, 200), "none of the 1 unit change. It also removes 2 units without destroying the resources.",
		"2 units removed", "Resources not destroyed", "dns", "old/<b>")
}

// Headings and scrollable parts are how a screen reader gets around.
func TestAccessibility(t *testing.T) {
	r, plan, apply := mocks(t)
	pages := map[string]string{}
	for _, target := range []string{"/", "/runs", "/runs/" + plan, "/runs/" + apply} {
		pages[target] = r.get(t, target, 200)
	}
	r.serverStatus(t, now, nil, "blocked", map[string]any{"since": now, "units": []string{"mikrotik/switch-hex"}})
	pages["blocked"] = r.get(t, "/", 200)
	for target, page := range pages {
		last := 0
		for i, part := range strings.Split(page, "<h")[1:] {
			var level int
			if _, err := fmt.Sscanf(part, "%d", &level); err != nil {
				continue
			}
			if level > last+1 {
				t.Errorf("%s: heading %d is an h%d after an h%d", target, i, level, last)
			}
			last = level
		}
		for _, part := range strings.Split(page, "<pre")[1:] {
			if tag, _, _ := strings.Cut(part, ">"); !strings.Contains(tag, `role="`) || !strings.Contains(tag, `aria-label="`) || strings.Contains(tag, `aria-label=""`) {
				t.Errorf("%s: a scrollable part has no name: <pre%s>", target, tag)
			}
		}
	}
}

// Merging it changes nothing that is applied, whatever an older plan says.
func TestPullRequestThatChangedItsTarget(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 7, title: "Risky", head: "abc", start: at(26, 9, 0), units: []unit{
		{name: "app", status: "changes", counts: counts{"destroy": 1}, plan: "x"}}})
	r.serverStatus(t, now, []openPR{{Number: 7, Title: "Risky", Head: "abc", Skipped: "other_branch"}, {Number: 8, Title: "Other", Head: "def", Skipped: "other_branch"}})
	page := r.get(t, "/", 200)
	inOrder(t, page, "Open pull requests", "#7 Risky Targets another branch Not planned Older plans no longer count", "#8 Other Targets another branch Not planned Never planned")
	without(t, page, "Needs attention", "destroys")
}

// The plan is what OpenTofu 1.13.2 prints for a project with every kind of change.
func TestPreviewOfRealPlan(t *testing.T) {
	plan, err := os.ReadFile("testdata/plan.txt")
	if err != nil {
		t.Fatal(err)
	}
	preview := func(plan string) string {
		r := newResults(t)
		r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 9, 0), units: []unit{{name: "app", status: "changes", counts: counts{"update": 1}, plan: plan}}})
		return r.get(t, "/", 200)
	}
	page := preview(string(plan))
	inOrder(t, page, "# app", ". module.a.terraform_data.forgotten", "- module.a.terraform_data.gone", "+ module.a.terraform_data.new",
		"-/+ module.a.terraform_data.replaced", "-/+ module.a.terraform_data.tainted", "~ module.a.terraform_data.updated", `~ input = "1" -> "2"`,
		"~ module.b.terraform_data.imported", "# and more")
	// It belongs to a data source, which isn't in the preview.
	without(t, page, "is tainted", "program = [")

	_, end, found := strings.Cut(string(plan), "  # module.b.data.external.read")
	if !found {
		t.Fatal("the plan has no data source")
	}
	page = preview("  # module.b.data.external.read" + end)
	// The second line of the header comes before the first attribute.
	inOrder(t, page, "~ module.b.terraform_data.imported", `+ input = "a"`, "~ module.b.terraform_data.updated", `~ output = "1"`, "Recent runs")
	without(t, page, "first =", "nested =")

	// A key can contain anything, such as the end of another header.
	page = preview("  # a.b[\"c will be created\"] will be destroyed\n")
	inOrder(t, page, `- a.b["c will be created"]`)
	r := newResults(t)
	r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 7, head: "abc", start: at(26, 9, 0), units: []unit{{name: "app", status: "changes", counts: counts{"destroy": 1},
		plan: "  # terraform_data.c[\"x will be created\"] will be destroyed\n"}}})
	r.serverStatus(t, now, []openPR{{Number: 7, Title: "Change", Head: "abc"}})
	inOrder(t, r.get(t, "/", 200), "#7 destroys resources", `- terraform_data.c["x will be created"]`)
	// These are the other two reasons to replace something.
	page = preview("  # a.b will be replaced, as requested\n  # a.c will be replaced due to changes in replace_triggered_by\n")
	inOrder(t, page, "-/+ a.b", "-/+ a.c")
}

func TestPreviewSaysWhatItLeavesOut(t *testing.T) {
	r := newResults(t)
	id := r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 9, 0), units: []unit{
		{name: "gone", status: "changes", counts: counts{"destroy": 1}},
		{name: "odd", status: "changes", counts: counts{"destroy": 1}},
		{name: "huge", status: "changes", counts: counts{"destroy": 1}, plan: "  # a.b will be destroyed\n" + strings.Repeat("a line of text\n", 100_000)},
	}})
	if err := os.MkdirAll(filepath.Join(r.dir, "runs", id, "private/plans/odd.txt"), 0o700); err != nil {
		t.Fatal(err)
	}
	inOrder(t, r.get(t, "/", 200), "# gone: its plan is missing", "# odd: its plan can’t be read", "# huge", "- a.b", "# huge: its plan is too long to search all of it")
}

// A number that is missing is never zero, so a sum without it isn't the whole sum.
func TestCountsThatAreNotComplete(t *testing.T) {
	r := newResults(t)
	apply := r.save(t, savedRun{kind: "apply", status: "succeeded", start: at(26, 9, 0), units: []unit{
		{name: "app", status: "applied", counts: counts{"update": 2}}, {name: "dns", status: "applied", notPlanned: true}}})
	other := r.save(t, savedRun{kind: "apply", status: "succeeded", start: at(26, 9, 1), units: []unit{
		{name: "app", status: "applied", counts: counts{}}, {name: "dns", status: "applied", notPlanned: true}, {name: "nat", status: "applied", notPlanned: true}}})
	whole := r.save(t, savedRun{kind: "apply", status: "succeeded", start: at(26, 9, 2), units: []unit{
		{name: "app", status: "applied", counts: counts{"update": 2}}, {name: "dns", status: "applied", counts: counts{}}}})
	r.save(t, savedRun{kind: "plan", status: "failed", pr: 7, title: "Change", head: "abc", start: at(26, 9, 3), units: []unit{
		{name: "app", status: "changes", counts: counts{"create": 1}}, {name: "dns", status: "failed", err: "Error: no"}}})
	r.serverStatus(t, now, []openPR{{Number: 7, Title: "Change", Head: "abc"}})
	inOrder(t, r.get(t, "/runs/"+apply, 200), "The plan just before had 2 to update. What changed in 1 unit isn’t known.")
	inOrder(t, r.get(t, "/runs/"+other, 200), "Every unit was applied, today at 09:01. What changed in 2 units isn’t known.")
	inOrder(t, r.get(t, "/runs/"+whole, 200), "The plan just before had 2 to update. ")
	without(t, r.get(t, "/runs/"+whole, 200), "isn’t known")
	inOrder(t, r.get(t, "/", 200), "Open pull requests", "#7 Change", "Failed 1 create rest not known",
		"Recent runs", "#7 Change", "Failed 1 create rest not known", "Applied 2 update Today 09:02", "Applied Changes not known Today 09:01", "Applied 2 update rest not known Today 09:00")
}

// The server may poll as rarely as it is told to.
func TestSilenceDependsOnThePollInterval(t *testing.T) {
	for _, test := range []struct {
		polled time.Duration
		more   []any
		silent bool
	}{
		{19 * time.Minute, nil, false},
		{21 * time.Minute, nil, true},
		{21 * time.Minute, []any{"poll_interval", 3600}, false},
		{79 * time.Minute, []any{"poll_interval", 3600}, false},
		{81 * time.Minute, []any{"poll_interval", 3600}, true},
	} {
		r := newResults(t)
		r.serverStatus(t, now.Add(-test.polled), nil, test.more...)
		if page := r.get(t, "/", 200); strings.Contains(text(page), "No news from the server") != test.silent || strings.Contains(text(page), "Idle") == test.silent {
			t.Errorf("%v after a poll with %v: got %s", test.polled, test.more, text(page))
		}
	}
}
