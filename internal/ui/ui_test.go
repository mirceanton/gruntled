package ui_test

import (
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/ui"
)

var (
	tag        = regexp.MustCompile(`<("[^"]*"|[^">])*>`)
	outOfSight = regexp.MustCompile(`(?s)<(script|style|noscript|svg)\b.*?</(script|style|noscript|svg)>|<li[^>]* hidden>.*?</li>`)
	spaces     = regexp.MustCompile(`\s+`)
)

// text returns what a reader sees of a page, on one line.
func text(page string) string {
	return strings.TrimSpace(spaces.ReplaceAllString(html.UnescapeString(tag.ReplaceAllString(outOfSight.ReplaceAllString(page, " "), " ")), " "))
}

// inOrder fails unless all parts are in the page's text, in this order.
func inOrder(t *testing.T, page string, parts ...string) {
	t.Helper()
	whole := text(page)
	rest := whole
	for _, part := range parts {
		_, after, found := strings.Cut(rest, part)
		if !found {
			t.Fatalf("%q is missing or in the wrong place in:\n%s", part, whole)
		}
		rest = after
	}
}

func without(t *testing.T, page string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(text(page), part) {
			t.Errorf("%q must not be in:\n%s", part, text(page))
		}
	}
}

func TestOverviewShowsAttentionThenPullRequestsThenRuns(t *testing.T) {
	r, _, _ := mocks(t)
	inOrder(t, r.get(t, "/", 200),
		"mirceanton/ mikrotik-terraform", "Planning #193. Checked GitHub 20 seconds ago",
		"2 units have drifted", "The other 25 match the code, as of the check at 06:24. The next apply will undo the drift.",
		"25 units in sync",
		"Needs attention",
		"Drift in dns-server and dhcp/trusted", "1 to create and 1 to update. First seen today at 06:24.",
		"# dns-server", `~ routeros_ip_dns_record.this["printer"]`, `~ address = "192.0.2.30" -> "192.0.2.31"`, "# dhcp/trusted",
		`+ routeros_ip_dhcp_server_lease.this["laptop"]`, "View drift",
		"#192 destroys and replaces resources", "1 to destroy and 1 to replace, in firewall and dhcp/guest.",
		`- routeros_ip_firewall_filter.rules["guest-to-lan"]`, "-/+ routeros_ip_dhcp_server.this",
		`~ interface = "bridge" -> "vlan-guest" # forces replacement`, "Review plan",
		"Open pull requests",
		"#193 Update the routeros provider Started 14:06 Planning Changes not known yet",
		"#192 Move guest Wi-Fi to its own VLAN Planned 14:03 High risk 3 create 5 update 1 replace 1 destroy",
		"#190 Allow the media player to reach the NAS Planned 13:41 Low risk 1 create",
		"Recent runs",
		"#192 Move guest Wi-Fi to its own VLAN PR plan, took 1m 48s Planned", "Today 14:03",
		"main at c15c54e Drift check, took 1m 29s Drifted 1 create 1 update Today 06:24",
		"main at c15c54e Apply, took 3m 12s Applied 2 update Yesterday 21:10")
}

func TestOverviewWhenAllIsWell(t *testing.T) {
	r := newResults(t)
	all, _ := sampleUnits(t)
	r.save(t, savedRun{kind: "drift", status: "succeeded", commit: "e02b7aa", start: at(26, 13, 24), units: with(all, "no_changes")})
	r.serverStatus(t, now, nil, "next_drift_check", at(26, 22, 24).UTC())
	page := r.get(t, "/", 200)
	inOrder(t, page, "Idle. Checked GitHub just now", "All 27 units match the code",
		"Last checked today at 13:24. The next drift check is at 22:24.", "No open pull requests", "Recent runs", "Clean No changes")
	without(t, page, "Needs attention")
}

func TestOverviewWhenApplyFailed(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 9, 0), units: []unit{{name: "app", status: "no_changes"}}})
	r.save(t, savedRun{kind: "apply", status: "failed", commit: "7be10d2", start: at(26, 10, 0), units: []unit{
		{name: "app", status: "failed", err: "Error: no\n"}, {name: "dns", status: "blocked"}}})
	page := r.get(t, "/", 200)
	inOrder(t, page, "Apply failed in app", "The apply was today at 10:00. 1 unit failed and 1 unit didn’t run.",
		"Needs attention", "Apply failed in app", "Error: no", "View apply")
	without(t, page, "match the code")
}

// The result of an older check must not stand for what is there after an apply that never said how it ended.
func TestOverviewWhenNotConverged(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "apply", status: "succeeded", start: at(26, 8, 0), units: []unit{{name: "app", status: "applied", counts: counts{}}}})
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 9, 0), units: []unit{{name: "app", status: "no_changes"}}})
	r.serverStatus(t, now, nil, "not_converged_since", at(26, 10, 0).UTC(), "next_drift_check", at(26, 22, 24).UTC())
	page := r.get(t, "/", 200)
	inOrder(t, page, "The last apply didn’t succeed", "An apply that started today at 10:00 didn’t succeed, so nobody knows whether the infrastructure matches the code. "+
		"Drift isn’t checked until an apply succeeds.")
	without(t, page, "match the code", "Drift hasn’t been checked")

	r.save(t, savedRun{kind: "apply", status: "failed", start: at(26, 10, 0), units: []unit{{name: "app", status: "failed", err: "Error: no"}}})
	inOrder(t, r.get(t, "/", 200), "Apply failed in app", "Needs attention", "Infrastructure and code may differ until an apply succeeds. Drift isn’t checked until then.")

	// The server saves its status only when it polls.
	r.save(t, savedRun{kind: "apply", status: "succeeded", start: at(26, 11, 0), units: []unit{{name: "app", status: "applied", counts: counts{}}}})
	inOrder(t, r.get(t, "/", 200), "The last apply succeeded", "Drift hasn’t been checked since. The next drift check is at 22:24.")
}

// The runs of a check that killed the server never end, so an older one must not stand for it.
func TestOverviewWhenDriftChecksCrashed(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 9, 0), units: []unit{{name: "app", status: "no_changes"}}})
	r.save(t, savedRun{kind: "drift", status: "running", start: at(26, 10, 0)})
	r.serverStatus(t, now, nil, "drift_check_crashed_at", at(26, 10, 5).UTC(), "next_drift_check", at(26, 22, 24).UTC())
	page := r.get(t, "/", 200)
	inOrder(t, page, "The last drift check failed", "today at 10:05", "nobody knows whether the infrastructure matches the code. The next drift check is at 22:24.")
	without(t, page, "match the code", "The only unit")

	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 11, 0), units: []unit{{name: "app", status: "no_changes"}}})
	inOrder(t, r.get(t, "/", 200), "The only unit matches the code")
}

func TestUnknownTimeZone(t *testing.T) {
	for zone, valid := range map[string]bool{"": true, "UTC": true, "Europe/Bucharest": true, ":Europe/Bucharest": true, "Europe/Bukarest": false, "Local": false, "/missing": false} {
		t.Setenv("TZ", zone)
		if _, err := ui.New(ui.Config{Results: t.TempDir()}, slog.New(slog.DiscardHandler)); (err == nil) != valid {
			t.Errorf("%q: got %v", zone, err)
		}
	}
}

func TestOverviewWhenADriftCheckIsLate(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 9, 0), units: []unit{{name: "app", status: "no_changes"}}})
	r.serverStatus(t, now, nil, "next_drift_check", at(26, 10, 0).UTC())
	inOrder(t, r.get(t, "/", 200), "Last checked today at 09:00. Another drift check has been due since 10:00.")
}

func TestOverviewWhenBlocked(t *testing.T) {
	r, _, _ := mocks(t)
	r.serverStatus(t, now, nil, "blocked", map[string]any{"since": at(25, 20, 52).UTC(), "units": []string{"mikrotik/switch-crs310"}})
	inOrder(t, r.get(t, "/", 200), "Applies are blocked: state wasn’t saved",
		"The apply yesterday at 20:52 changed mikrotik/switch-crs310 , but its state couldn’t be written to storage.",
		"switch-crs310 : state not saved", "26 units not affected", "How to recover", "find /data/work -name errored.tfstate",
		"/data/state/blocked/*.stderr", `cp "$file"`, `terragrunt state push "$dir/recovered.tfstate"`, `rm -r "$dir" "$file"`, "gruntled unblock",
		"Open pull requests")
}

// A hook can leave a state too, and the server may be unable to read what it knows about a block.
func TestOverviewWhenBlockedByNobodyKnowsWhat(t *testing.T) {
	r, _, _ := mocks(t)
	for since, want := range map[any]string{
		at(25, 20, 52).UTC():   "Something that ran yesterday at 20:52 may have changed resources without saving their state.",
		"0001-01-01T00:00:00Z": "It isn’t known which unit it belongs to, or since when.",
	} {
		r.serverStatus(t, now, nil, "blocked", map[string]any{"since": since, "units": nil})
		page := r.get(t, "/", 200)
		inOrder(t, page, "Applies blocked.", "Applies are blocked: a state may not be saved", want, "Nothing will be applied until the state is recovered.", "How to recover")
		without(t, page, "not affected", "0001", "a unit ,")
	}
}

// Nothing that isn't known may look as if all were well.
func TestOverviewWithoutData(t *testing.T) {
	r := newResults(t)
	inOrder(t, r.get(t, "/", 200), "Server status not known", "Drift hasn’t been checked yet", "Open pull requests aren’t known", "No runs yet")

	r.serverStatus(t, now.Add(-3*time.Hour), []openPR{{Number: 5, Title: "New commit", Head: "new"}, {Number: 6, Title: "Fork", Head: "f", Skipped: "fork"}})
	r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 5, head: "old", commit: "old", start: at(26, 9, 0), units: []unit{{name: "app", status: "no_changes"}}})
	page := r.get(t, "/", 200)
	inOrder(t, page, "No news from the server. It last checked GitHub 3 hours ago",
		"#5 New commit Waiting for a plan of its newest commit Not planned yet Changes not known yet", "#6 Fork From a fork Not planned")
	without(t, page, "Idle")

	r.write(t, "status.json", "{")
	inOrder(t, r.get(t, "/", 200), "Server status not known", "Open pull requests aren’t known")
}

func TestOverviewWhenDriftIsNotKnown(t *testing.T) {
	r := newResults(t)
	r.save(t, savedRun{kind: "drift", status: "succeeded", start: at(26, 8, 0), units: []unit{{name: "app", status: "no_changes"}}})
	r.save(t, savedRun{kind: "drift", status: "failed", start: at(26, 9, 0), units: []unit{{name: "app", status: "failed", err: "Error: no"}, {name: "dns", status: "no_changes"}}})
	page := r.get(t, "/", 200)
	inOrder(t, page, "Drift check failed in app", "nobody knows whether the infrastructure matches the code", "Needs attention", "View drift check")
	without(t, page, "All 2 units", "in sync")

	// What an older check found was before the apply.
	r.save(t, savedRun{kind: "apply", status: "succeeded", start: at(26, 10, 0), units: []unit{{name: "app", status: "applied", counts: counts{"update": 1}}}})
	inOrder(t, r.get(t, "/", 200), "The last apply succeeded", "1 unit applied today at 10:00. Drift hasn’t been checked since.")
}

func TestRunShowsPlansRiskiestFirst(t *testing.T) {
	r, plan, _ := mocks(t)
	page := r.get(t, "/runs/"+plan, 200)
	inOrder(t, page, "#192 Move guest Wi-Fi to its own VLAN", "High risk: 1 resource will be destroyed and 1 replaced. In all, 5 of 27 units change.",
		"View on GitHub", "9d41c7e merged into main", "Planned today at 14:03, took 1m 48s", "Terragrunt 1.2.0, OpenTofu 1.13.2",
		"To create 3", "To update 5", "To replace 1", "To destroy 1",
		"Units that change", "firewall 2 create 1 update 1 destroy", "dhcp/guest 1 update 1 replace", "router-rb5009",
		"Plans, riskiest first",
		"mikrotik/router-rb5009/services/firewall", "Provisional: ", `# routeros_ip_firewall_filter.rules["guest-to-lan"] will be destroyed`,
		"mikrotik/router-rb5009/services/dhcp/guest", "must be replaced",
		"mikrotik/router-rb5009/services/capsman", "1password/Badoink", "mikrotik/router-rb5009", "will be created",
		"22 units with no changes", "1password/kubernetes-home-ops-mikrotik")
	if !strings.Contains(page, `href="https://github.com/mirceanton/mikrotik-terraform/pull/192"`) {
		t.Error("no link to the pull request")
	}
	if n := strings.Count(page, "<details"); n != 6 {
		t.Errorf("got %d plans", n)
	}
}

func TestRunShowsErrors(t *testing.T) {
	r, _, apply := mocks(t)
	inOrder(t, r.get(t, "/runs/"+apply, 200), "Apply failed in wireguard/server", "1 unit failed and 2 units didn’t run.",
		"main at 7be10d2", "Yesterday at 20:52, took 6m 40s", "Attempt 3", "What happened",
		"wireguard/server Failed", "Error: failed to update", "i/o timeout",
		"2 units didn’t run Blocked by wireguard/server", "services/wireguard/peers", "1password/mikrotik-wireguard-keys",
		"dns-server Applied 1 update", "Shown as planned just before the apply.",
		"23 units with no changes", "Log")
}

func TestRunWithoutUnitsShowsItsLog(t *testing.T) {
	r := newResults(t)
	id := r.save(t, savedRun{kind: "plan", status: "failed", pr: 3, title: "Conflict", head: "a", commit: "a", start: at(26, 9, 0), log: "CONFLICT in \x1b[31mmain.tf\x1b[0m\n"})
	inOrder(t, r.get(t, "/runs/"+id, 200), "The plan failed: Nothing is known about its units. Its log may say why.", "CONFLICT in main.tf")
}

// What can't be read isn't missing, because someone could still look at it.
func TestFilesThatCannotBeRead(t *testing.T) {
	r := newResults(t)
	id := r.save(t, savedRun{kind: "plan", status: "failed", start: at(26, 9, 0), units: []unit{
		{name: "a", status: "failed"}, {name: "b", status: "blocked"}, {name: "c", status: "changes", counts: counts{"create": 1}}}})
	inOrder(t, r.get(t, "/runs/"+id, 200), "a Failed", "There is no error text for this unit", "1 unit didn’t run", "b",
		"c 1 create", "The text of this plan is missing", "No log was saved.")
	for _, name := range []string{"errors/a.txt", "errors/b.txt", "plans/a.txt", "plans/c.txt", "log.txt"} {
		// A directory can't be read as a file, whoever tries.
		if err := os.MkdirAll(filepath.Join(r.dir, "runs", id, "private", name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	page := r.get(t, "/runs/"+id, 200)
	inOrder(t, page, "a Failed", "The error of this unit can’t be read", "The plan of this unit can’t be read", "b Blocked", "The error of this unit can’t be read",
		"c 1 create", "The plan of this unit can’t be read, so only its counts are known.", "The log can’t be read.")
	without(t, page, "There is no error text", "is missing", "No log was saved")
	inOrder(t, r.get(t, "/", 200), "Recent runs")
}

// The end of a log says why the run failed.
func TestLogKeepsItsEnd(t *testing.T) {
	r := newResults(t)
	var log strings.Builder
	for i := range 100_000 {
		fmt.Fprintf(&log, "line %d\n", i)
	}
	log.WriteString("Error: the reason\n")
	id := r.save(t, savedRun{kind: "plan", status: "failed", start: at(26, 9, 0), log: log.String()})
	page := r.get(t, "/runs/"+id, 200)
	inOrder(t, page, "Only the end is shown", "line 99998", "line 99999", "Error: the reason")
	without(t, page, "line 1 ")

	// So does the end of a single line that is too long.
	id = r.save(t, savedRun{kind: "plan", status: "failed", start: at(26, 9, 1), log: strings.Repeat("<", 1<<20) + "é the reason"})
	page = r.get(t, "/runs/"+id, 200)
	inOrder(t, page, "Only the end is shown", "<<<é the reason")
	if len(page) > 2<<20 {
		t.Errorf("the page has %d bytes", len(page))
	}

	// A log that was cut when it was saved is nowhere in full.
	id = r.save(t, savedRun{kind: "plan", status: "failed", start: at(26, 9, 2), log: "the end\n", logCut: 1234})
	inOrder(t, r.get(t, "/runs/"+id, 200), "too long to be saved in full. 1234 bytes are missing", "the end")
}

// Rare kinds of change must not be missing from the totals, and a forgotten resource is a high risk.
func TestRareChanges(t *testing.T) {
	r := newResults(t)
	id := r.save(t, savedRun{kind: "plan", status: "succeeded", start: at(26, 9, 0), units: []unit{
		{name: "a", status: "changes", counts: counts{"import": 2, "move": 1}, plan: "x"}, {name: "b", status: "changes", counts: counts{"forget": 1, "output": 3}, plan: "x"}}})
	inOrder(t, r.get(t, "/runs/"+id, 200), "High risk: 1 resource will be forgotten without being destroyed.",
		"To destroy 0", "To forget 1", "To import 2", "To move 1", "To change outputs 3", "b 1 forget 3 output", "a 2 import 1 move")
}

func TestRunsThatAreNotComplete(t *testing.T) {
	good := []unit{{name: "app", status: "no_changes"}}
	for name, test := range map[string]struct {
		run    savedRun
		change func(*testing.T, results, string)
		badge  string
		page   []string
	}{
		"running":     {savedRun{status: "running", units: good}, nil, "Running", []string{"Running:", "Reload the page"}},
		"interrupted": {savedRun{status: "interrupted", units: good}, nil, "Interrupted", []string{"Plan was interrupted", "stopped before it finished"}},
		"not finished": {savedRun{status: "running", units: good}, func(t *testing.T, r results, _ string) {
			r.save(t, savedRun{kind: "drift", status: "running", start: at(26, 10, 0)})
		}, "Not finished", []string{"Not finished:", "Nothing is known about its result"}},
		"no files yet": {savedRun{status: "running"}, func(t *testing.T, r results, id string) {
			if err := os.Remove(filepath.Join(r.dir, "runs", id, "run.json")); err != nil {
				t.Fatal(err)
			}
		}, "Unknown", []string{"no known result", "run.json is missing"}},
		"damaged summary": {savedRun{status: "succeeded", units: good}, func(t *testing.T, r results, id string) {
			r.write(t, "runs/"+id+"/summary.json", `{"schema": 1, "units": [`)
		}, "Unknown", []string{"no known result", "summary.json is damaged"}},
		"newer version": {savedRun{status: "succeeded", units: good}, func(t *testing.T, r results, id string) {
			r.write(t, "runs/"+id+"/summary.json", `{"schema": 2, "result": "complete"}`)
		}, "Unknown", []string{"no known result", "another version of gruntled"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newResults(t)
			test.run.kind, test.run.start = "plan", at(26, 9, 0)
			id := r.save(t, test.run)
			if test.change != nil {
				test.change(t, r, id)
			}
			list := r.get(t, "/runs", 200)
			inOrder(t, list, "Showing", test.badge)
			page := r.get(t, "/runs/"+id, 200)
			inOrder(t, page, test.page...)
			filtered := r.get(t, "/runs?result="+url.QueryEscape(test.badge), 200)
			inOrder(t, filtered, "Showing 1 of", test.badge)
			if !strings.Contains(filtered, "<option selected>"+test.badge+"</option>") {
				t.Error("the filter doesn't offer what the page shows")
			}
			for _, page := range []string{list, page, r.get(t, "/", 200)} {
				if strings.Contains(page, "tint ok") || strings.Contains(page, "status ok") {
					t.Error("it looks successful")
				}
				without(t, page, "No changes", "no changes", "No risk", "units match")
			}
		})
	}
}

// The counts come from the summary, so a page must say when it can't show the text that belongs to them.
func TestTextsThatCannotBeShown(t *testing.T) {
	r := newResults(t)
	id := r.save(t, savedRun{kind: "plan", status: "succeeded", start: at(26, 9, 0), units: []unit{
		{name: "gone", status: "changes", counts: counts{"destroy": 1}},
		{name: "huge", status: "changes", counts: counts{"create": 1}, plan: strings.Repeat("a line of text\n", 100_000)},
	}})
	page := r.get(t, "/runs/"+id, 200)
	inOrder(t, page, "gone 1 destroy", "The text of this plan is missing", "huge 1 create", "This plan is too long to show in full")
	if len(page) > 10<<20 {
		t.Errorf("the page has %d bytes", len(page))
	}
}

func TestHistoryFiltersWithoutJavaScript(t *testing.T) {
	r, _, _ := mocks(t)
	page := r.get(t, "/runs", 200)
	inOrder(t, page, "Runs", "Kind", "All kinds PR plan Apply Drift check", "Result", "All results Planned Applied Clean Drifted Failed", "Showing 7 of 7 runs")
	if !strings.Contains(page, `<form action="/runs"`) || !strings.Contains(page, "<noscript><button") {
		t.Error("the form can't be sent without JavaScript")
	}
	for query, test := range map[string]struct {
		shown   string
		visible int
	}{
		"kind=Apply&result=Failed":           {"Showing 1 of 7 runs", 1},
		"kind=PR+plan&result=All+results":    {"Showing 3 of 7 runs", 3},
		"result=Drifted":                     {"Showing 1 of 7 runs", 1},
		"kind=Apply&result=Clean":            {"No runs match these filters. Choose “All” to see every run.", 0},
		"kind=%3Cscript%3E&result=something": {"Showing 7 of 7 runs", 7},
	} {
		page := r.get(t, "/runs?"+query, 200)
		inOrder(t, page, test.shown)
		if n := strings.Count(page, "<li data-kind") - strings.Count(page, `" hidden><a`); n != test.visible {
			t.Errorf("%s: %d runs are visible, want %d", query, n, test.visible)
		}
	}
	if page := r.get(t, "/runs?kind=Apply", 200); !strings.Contains(page, "<option selected>Apply</option>") {
		t.Error("the form forgets the filter")
	}
}

// Everything in a run can come from a pull request or a provider.
func TestHistorySaysHowLongRunsAreKept(t *testing.T) {
	const day = 24 * 60 * 60
	for want, periods := range map[string][]any{
		"Runs Applies are kept for 90 days, and other runs for 30. Kind":       {"retain_applies", 90 * day, "retain_runs", 30 * day},
		"Runs Applies are kept for 1 day, and other runs for 36 hours. Kind":   {"retain_applies", day, "retain_runs", 36 * 60 * 60},
		"Runs Applies are kept for 90 minutes, and other runs for 1 second. K": {"retain_applies", 90 * 60, "retain_runs", 1},
		"Runs Newest first. Kind": {"retain_runs", 30 * day},
	} {
		r, _, _ := mocks(t)
		r.serverStatus(t, now, nil, periods...)
		inOrder(t, r.get(t, "/runs", 200), want)
	}
}

func TestUntrustedTextIsEscaped(t *testing.T) {
	r := newResults(t)
	const attack = `</pre><script>alert(1)</script><img src=x onerror=alert(1)>" onclick="x`
	name := "a" + strings.NewReplacer("/", "", "\"", "'").Replace(attack)
	id := r.save(t, savedRun{kind: "plan", status: "failed", pr: 1, title: attack, head: attack + "x", commit: attack, start: at(26, 9, 0), log: attack, units: []unit{
		{name: name, status: "changes", counts: counts{"destroy": 1}, plan: "  # " + attack + " will be destroyed\n"},
		{name: "b", status: "failed", err: attack},
		{name: name + "2", status: "blocked"},
	}})
	drift := r.save(t, savedRun{kind: "drift", status: "succeeded", commit: attack, start: at(26, 10, 0), units: []unit{
		{name: name, status: "changes", counts: counts{"destroy": 1}, plan: "  # " + attack + " will be destroyed\n"}}})
	r.serverStatus(t, now, []openPR{{Number: 1, Title: attack, Head: attack + "x"}}, "repo", "x/"+attack, "branch", attack)
	check := func(page string) {
		t.Helper()
		if strings.Contains(page, "<script>") || strings.Contains(page, "<img") || strings.Contains(page, `" onclick="`) || strings.Contains(page, "github.com") {
			t.Errorf("a value was used as HTML:\n%s", page)
		}
		if !strings.Contains(page, html.EscapeString("<img src=x onerror=alert(1)>")) {
			t.Error("the text isn't shown at all")
		}
	}
	for _, target := range []string{"/", "/runs", "/runs/" + drift} {
		check(r.get(t, target, 200))
	}
	// This one has a link to GitHub, unless the name of the repo makes that impossible.
	check(r.get(t, "/runs/"+id, 200))
	r.serverStatus(t, now, nil, "blocked", map[string]any{"since": now, "units": []string{name}})
	page := r.get(t, "/", 200)
	if strings.Contains(page, "<script>") || strings.Contains(page, "<img") {
		t.Error("a value was used as HTML")
	}
}

// Text that runs from right to left, or that no one can see, could make a plan look harmless.
func TestHiddenCharactersAreShown(t *testing.T) {
	r := newResults(t)
	id := r.save(t, savedRun{kind: "plan", status: "succeeded", start: at(26, 9, 0), units: []unit{
		{name: "app", status: "changes", counts: counts{"update": 1}, plan: "a\u202eb\u200bc\x00de\x1b[1mf\r\n" +
			"a\u3164b\u180ec\u2028d\u2029e\U000e0041f\u115fg\u200dh\u2800i\ufe0fj"}}})
	inOrder(t, r.get(t, "/runs/"+id, 200), "a<U+202E>b<U+200B>c<U+0000>def",
		"a<U+3164>b<U+180E>c<U+2028>d<U+2029>e<U+E0041>f<U+115F>g<U+200D>h<U+2800>i\ufe0fj")
}

// Only colours may be left out. A terminal ignores everything up to the end of some other codes, which may never come.
func TestNoTextDisappears(t *testing.T) {
	r := newResults(t)
	for i, start := range []string{"\x1b]", "\x1b]0;", "\x1b]8;;http://x\x07", "\x1bP", "\x1b_", "\x1b^", "\x1bX", "\x1b[", "\x1b[31", "\x1b[2J", "\x1b[1A", "\x1b[8m", "\x9d", "\r", "\x1b"} {
		text := "before " + start + "same line\n  # db.main will be destroyed\n\x07\x1b\\after\n"
		id := r.save(t, savedRun{kind: "plan", status: "failed", start: at(26, 9, i), log: text, units: []unit{
			{name: "app", status: "failed", err: text, plan: text}}})
		page := r.get(t, "/runs/"+id, 200)
		if got := strings.Count(page, "db.main will be destroyed"); got != 3 || strings.Count(page, "same line") != 3 || strings.Count(page, "before") != 3 {
			t.Errorf("%q hides something:\n%s", start, page)
		}
	}
}

func TestHostilePaths(t *testing.T) {
	r, plan, _ := mocks(t)
	r.write(t, "secret.txt", "TOP-SECRET")
	r.write(t, "runs/secret/run.json", `{"run_id": "secret"}`)
	for _, target := range []string{
		"/runs/..%2f..%2fsecret.txt", "/runs/%2e%2e", "/runs/..", "/runs/secret", "/runs/" + plan + "%2f..%2fsecret", "/runs/" + plan + "/private/log.txt",
		"/runs/" + plan + "%00", "/runs/%3Cscript%3E", "/assets/../ui.go", "/assets/%2e%2e/ui.go", "/assets/", "/assets/licenses", "/status.json", "/runs/",
		"/runs/" + strings.Repeat("a", 5000), "/nope",
	} {
		w := request(r.handler(t, &strings.Builder{}), http.MethodGet, target)
		if w.Code != http.StatusNotFound && (w.Code < 300 || w.Code >= 400) {
			t.Errorf("%s: got %d", target, w.Code)
		}
		if strings.Contains(w.Body.String(), "TOP-SECRET") || strings.Contains(w.Body.String(), "<script>") {
			t.Errorf("%s: got %s", target, w.Body)
		}
	}
	if err := os.RemoveAll(filepath.Join(r.dir, "runs", plan)); err != nil {
		t.Fatal(err)
	}
	inOrder(t, r.get(t, "/runs/"+plan, 404), "Nothing here", "the run has been deleted")
}

func TestNothingCanBeChanged(t *testing.T) {
	r, plan, _ := mocks(t)
	before := snapshot(t, r.dir)
	handler := r.handler(t, &strings.Builder{})
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE", "PROPFIND"} {
		for _, target := range []string{"/", "/runs", "/runs/" + plan, "/assets/app.js", "/healthz", "/nope"} {
			if w := request(handler, method, target); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s: got %d", method, target, w.Code)
			}
		}
	}
	for _, target := range []string{"/", "/runs", "/runs/" + plan, "/healthz", "/assets/gruntled.css"} {
		if w := request(handler, http.MethodGet, target); w.Code != 200 {
			t.Errorf("%s: got %d", target, w.Code)
		}
	}
	if after := snapshot(t, r.dir); after != before {
		t.Errorf("the results changed from\n%s\nto\n%s", before, after)
	}
}

func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var all strings.Builder
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil {
			fmt.Fprintln(&all, path, info.Size(), info.ModTime().UnixNano(), info.Mode())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return all.String()
}

func TestHeaders(t *testing.T) {
	r, plan, _ := mocks(t)
	handler := r.handler(t, &strings.Builder{})
	for _, target := range []string{"/", "/runs/" + plan, "/nope", "/assets/app.js"} {
		header := request(handler, http.MethodGet, target).Header()
		for name, want := range map[string]string{
			"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "no-referrer",
			"Cross-Origin-Resource-Policy": "same-origin", "Cross-Origin-Opener-Policy": "same-origin",
		} {
			if header.Get(name) != want {
				t.Errorf("%s: %s is %q", target, name, header.Get(name))
			}
		}
		policy := header.Get("Content-Security-Policy")
		if !strings.HasPrefix(policy, "default-src 'none';") || strings.Contains(policy, "unsafe") || strings.Contains(policy, "http") ||
			!strings.Contains(policy, "frame-ancestors 'none'") {
			t.Errorf("%s: got policy %q", target, policy)
		}
	}
	if got := request(handler, http.MethodGet, "/runs/"+plan).Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("a plan can be cached: %q", got)
	}
	// The policy would block these, and they would load something from another host.
	for _, target := range []string{"/", "/runs", "/runs/" + plan} {
		page := r.get(t, target, 200)
		if found := regexp.MustCompile(`(?i)(style=|\son\w+=|<script>|<style|(src|href)="(https?:)?//[^g])`).FindString(page); found != "" {
			t.Errorf("%s contains %q", target, found)
		}
		for _, match := range regexp.MustCompile(`(?:src|href)="(/assets/[^"]+)"`).FindAllStringSubmatch(page, -1) {
			if w := request(handler, http.MethodGet, match[1]); w.Code != 200 || w.Header().Get("Content-Type") == "" {
				t.Errorf("%s: got %d", match[1], w.Code)
			}
		}
	}
}

func TestEverythingIsEmbedded(t *testing.T) {
	r := newResults(t)
	styles := r.get(t, "/assets/gruntled.css", 200)
	for _, match := range regexp.MustCompile(`url\(["']?([^"')]+)`).FindAllStringSubmatch(styles, -1) {
		if !strings.HasPrefix(match[1], "data:") {
			r.get(t, "/assets/"+match[1], 200)
		}
	}
	licenses := r.get(t, "/assets/licenses.txt", 200)
	for _, owner := range []string{"Ronan Berder", "The Geist Project Authors", "Lucide Icons", "Tailwind Labs"} {
		if !strings.Contains(licenses, owner) {
			t.Errorf("the licence of %s is missing", owner)
		}
	}
}

// Without its rule, a class does nothing. Tailwind only makes rules for what it finds in the templates and in app.js.
func TestEveryClassHasARule(t *testing.T) {
	r, plan, apply := mocks(t)
	failed := r.save(t, savedRun{kind: "plan", status: "failed", pr: 9, title: "x", head: "x", commit: "x", start: at(26, 9, 0), units: []unit{
		{name: "a", status: "unknown"}, {name: "b", status: "blocked"}, {name: "c", status: "failed", err: "Error: x"}}})
	rare := r.save(t, savedRun{kind: "plan", status: "succeeded", start: at(26, 9, 1), units: []unit{
		{name: "a", status: "changes", counts: counts{"import": 1, "move": 1, "forget": 1, "output": 1}, plan: "x"}}})
	other := r.save(t, savedRun{kind: "plan", status: "succeeded", start: at(26, 9, 2)})
	var pages strings.Builder
	for _, target := range []string{"/", "/runs", "/runs?result=Clean", "/runs/" + plan, "/runs/" + apply, "/runs/" + failed, "/runs/" + rare, "/runs/" + other} {
		pages.WriteString(r.get(t, target, 200))
	}
	pages.WriteString(r.get(t, "/nope", 404))
	r.serverStatus(t, now, nil, "blocked", map[string]any{"since": now, "units": []string{"mikrotik/switch-hex"}})
	pages.WriteString(r.get(t, "/", 200))
	pages.WriteString(newResults(t).get(t, "/", 200))
	// Some of these are only in branches that no page above takes.
	templates, err := filepath.Glob("templates/*.html")
	if err != nil || len(templates) == 0 {
		t.Fatal(templates, err)
	}
	for _, name := range append(templates, "assets/app.js") {
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		pages.WriteString(regexp.MustCompile(`{{.*?}}`).ReplaceAllString(string(source), " "))
	}
	styles := r.get(t, "/assets/gruntled.css", 200)
	classes := make(map[string]bool)
	for _, match := range regexp.MustCompile(`class(?:Name)?\s*=\s*["']([^"']*)["']`).FindAllStringSubmatch(html.UnescapeString(pages.String()), -1) {
		for _, class := range strings.Fields(match[1]) {
			classes[class] = true
		}
	}
	if len(classes) < 100 {
		t.Fatalf("found only %d classes", len(classes))
	}
	// app.js looks for this one.
	delete(classes, "index")
	for class := range classes {
		rule := regexp.MustCompile(`[^\w-]`).ReplaceAllString(class, `\$0`)
		if class[0] >= '0' && class[0] <= '9' {
			rule = `\3` + class[:1] + " " + rule[1:]
		}
		if !regexp.MustCompile(`\.` + regexp.QuoteMeta(rule) + `([^\w\\-]|$)`).MatchString(styles) {
			t.Errorf("the stylesheet has no rule for %s", class)
		}
	}
}

// Any website can give its own name the address 127.0.0.1, and read the UI through the browser of someone who can.
func TestUnknownHostsAreRefused(t *testing.T) {
	r, plan, _ := mocks(t)
	var log strings.Builder
	handler := r.handler(t, &log)
	for host, want := range map[string]int{
		"gruntled.example.invalid": 200, "GRUNTLED.example.invalid:443": 200, "localhost:8080": 200, "127.0.0.1:8080": 200, "[::1]:8080": 200,
		"10.0.0.7": 200, "evil.example": 421, "evil.example:8080": 421, "gruntled.example.invalid.evil.example": 421, "": 421,
	} {
		request, err := http.NewRequest(http.MethodGet, "/runs/"+plan, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = host
		w := newRecorder()
		handler.ServeHTTP(w, request)
		if w.Code != want || want != 200 && strings.Contains(w.Body.String(), "firewall") {
			t.Errorf("%q: got %d", host, w.Code)
		}
		request.URL.Path = "/healthz"
		w = newRecorder()
		handler.ServeHTTP(w, request)
		if w.Code != 200 || w.Body.String() != "ok\n" {
			t.Errorf("health on %q: got %d %s", host, w.Code, w.Body)
		}
	}
}

// Missing results must not look like a server without runs. The log can be public, so it gets only a fixed text, once.
func TestResultsThatCannotBeRead(t *testing.T) {
	r, plan, _ := mocks(t)
	var log strings.Builder
	handler := r.handler(t, &log)
	if err := os.Rename(r.dir, r.dir+"-gone"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/", "/runs", "/healthz", "/"} {
		w := request(handler, http.MethodGet, target)
		if w.Code != 503 || strings.Contains(w.Body.String(), "No runs yet") {
			t.Errorf("%s: got %d %s", target, w.Code, text(w.Body.String()))
		}
	}
	if err := os.Rename(r.dir+"-gone", r.dir); err != nil {
		t.Fatal(err)
	}
	if w := request(handler, http.MethodGet, "/runs/"+plan+"?secret=in-the-url"); w.Code != 200 {
		t.Errorf("got %d", w.Code)
	}
	if strings.Count(log.String(), "\n") != 2 || !strings.Contains(log.String(), "can't be read") || !strings.Contains(log.String(), "can be read again") {
		t.Errorf("got log %q", &log)
	}
	for _, private := range []string{r.dir, plan, "in-the-url", "firewall"} {
		if strings.Contains(log.String(), private) {
			t.Errorf("the log contains %q", private)
		}
	}
}

// A run that stays unreadable is one problem, and other pages that work don't mean that it is over.
func TestRunThatCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	r, plan, _ := mocks(t)
	var log strings.Builder
	handler := r.handler(t, &log)
	runs := filepath.Join(r.dir, "runs")
	// This still allows listing the runs, but not opening any.
	if err := os.Chmod(runs, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(runs, 0o700) })
	for range 3 {
		for target, want := range map[string]int{"/": 503, "/runs": 503, "/runs/" + plan: 503, "/healthz": 200, "/nope": 404} {
			if w := request(handler, http.MethodGet, target); w.Code != want {
				t.Errorf("%s: got %d", target, w.Code)
			}
		}
	}
	if strings.Count(log.String(), "\n") != 1 || !strings.Contains(log.String(), "can't be read") {
		t.Errorf("got log %q", &log)
	}
	if err := os.Chmod(runs, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if w := request(handler, http.MethodGet, "/"); w.Code != 200 {
			t.Errorf("got %d", w.Code)
		}
	}
	if strings.Count(log.String(), "\n") != 2 || !strings.Contains(log.String(), "can be read again") || strings.Contains(log.String(), plan) {
		t.Errorf("got log %q", &log)
	}
}

// Building a page can take a lot of memory, so only a few are built at once. Sending them isn't limited, because it takes
// as long as the reader likes.
func TestFewPagesAreBuiltAtOnce(t *testing.T) {
	r := newResults(t)
	var now, most atomic.Int32
	handler, err := ui.New(ui.Config{Results: r.dir, Now: func() time.Time {
		building := now.Add(1)
		defer now.Add(-1)
		for old := most.Load(); building > old && !most.CompareAndSwap(old, building); old = most.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		return at(26, 14, 6)
	}}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	var all sync.WaitGroup
	for i := range 20 {
		all.Go(func() {
			r := httptest.NewRequest(http.MethodGet, []string{"/", "/runs", "/nope"}[i%3], nil)
			r.Host = "localhost"
			handler.ServeHTTP(httptest.NewRecorder(), r)
		})
	}
	all.Wait()
	if most.Load() > 2 {
		t.Errorf("%d pages were built at once", most.Load())
	}
}

// Runs can be deleted at any time. On the page of a run, the clock is read once for the times of the run, and again when
// that run is known but its plans aren't.
func TestRunsDeletedWhileReading(t *testing.T) {
	for i, target := range []string{"/", "/runs", "/runs/PLAN", "/runs/PLAN"} {
		want, when := 200, 1
		if i >= 2 {
			want, when = 404, i-1
		}
		t.Run(fmt.Sprint(target, when), func(t *testing.T) {
			r, plan, _ := mocks(t)
			deleted := 0
			handler, err := ui.New(ui.Config{Results: r.dir, PublicURL: "https://gruntled.example.invalid", Now: func() time.Time {
				if deleted++; deleted == when {
					if err := os.RemoveAll(filepath.Join(r.dir, "runs", plan)); err != nil {
						t.Error(err)
					}
				}
				return now
			}}, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			w := request(handler, http.MethodGet, strings.Replace(target, "PLAN", plan, 1))
			if deleted < when {
				t.Fatal("nothing was deleted")
			}
			page := text(w.Body.String())
			if w.Code != want || strings.Contains(page, "is missing") {
				t.Errorf("got %d %s", w.Code, page)
			}
			if want == 404 {
				inOrder(t, w.Body.String(), "Nothing here", "the run has been deleted")
			}
		})
	}
}

func TestRepoLink(t *testing.T) {
	r := newResults(t)
	r.serverStatus(t, now, nil)
	if page := r.get(t, "/", 200); !strings.Contains(page, `<a href="https://github.com/mirceanton/mikrotik-terraform" `) {
		t.Error("the header doesn't link to the repo")
	}
	r.serverStatus(t, now, nil, "repo", "owner/name/../../other")
	if page := r.get(t, "/", 200); strings.Contains(page, "https://github.com/") {
		t.Error("the header links to something that isn't a repo")
	}
}

// Several UIs can share a host, so none of the links may leave the path.
func TestUnderAPath(t *testing.T) {
	for _, slash := range []string{"", "/"} {
		r := newResults(t)
		id := r.save(t, savedRun{kind: "apply", status: "failed", commit: "7be10d2", start: at(26, 10, 0), units: []unit{{name: "app", status: "failed", err: "Error: no"}}})
		r.serverStatus(t, now, nil)
		handler, err := ui.New(ui.Config{Results: r.dir, PublicURL: "https://gruntled.example.invalid/some/my-repo" + slash,
			Now: func() time.Time { return now }}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		links := 0
		for target, code := range map[string]int{"/": 200, "/runs": 200, "/runs/" + id: 200, "/nothing": 404} {
			w := request(handler, http.MethodGet, "/some/my-repo"+target)
			if w.Code != code {
				t.Errorf("%s: got %d", target, w.Code)
			}
			for _, match := range regexp.MustCompile(`(?:src|href|action)="(/[^"]*)"`).FindAllStringSubmatch(w.Body.String(), -1) {
				links++
				if !strings.HasPrefix(match[1], "/some/my-repo/") {
					t.Errorf("%s: %s leaves the path", target, match[1])
				} else if w := request(handler, http.MethodGet, match[1]); w.Code != 200 {
					t.Errorf("%s: %s: got %d", target, match[1], w.Code)
				}
			}
		}
		if links < 20 {
			t.Errorf("found only %d links", links)
		}
		for target, want := range map[string]string{
			"/some/my-repo":            "/some/my-repo/",
			"/some/my-repo//runs":      "/some/my-repo/runs",
			"/some/my-repo/../../runs": "/runs",
		} {
			if w := request(handler, http.MethodGet, target); w.Code/100 != 3 || w.Header().Get("Location") != want {
				t.Errorf("%s: got %d to %q", target, w.Code, w.Header().Get("Location"))
			}
		}
		for target, code := range map[string]int{"/healthz": 200, "/": 404, "/runs": 404, "/runs/" + id: 404, "/some/my-repository/": 404} {
			if w := request(handler, http.MethodGet, target); w.Code != code {
				t.Errorf("%s: got %d", target, w.Code)
			}
		}
	}
}
