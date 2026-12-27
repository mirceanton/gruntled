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
		"a long plan":              {40 * time.Minute, nil, "Planning #7. Checked GitHub 40 minutes ago"},
		"killed during a plan":     {6 * 24 * time.Hour, nil, "No news from the server. It last checked GitHub 6 days ago"},
		"blocked during a plan":    {35 * time.Second, blocked, "Applies blocked. Checked GitHub 35 seconds ago"},
		"blocked and then silence": {3 * time.Hour, blocked, "No news from the server. It last checked GitHub 3 hours ago"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newResults(t)
			r.save(t, savedRun{kind: "plan", status: "running", pr: 7, head: "abc", start: now.Add(-test.polled)})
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

func TestPullRequestsThatAreNeverPlanned(t *testing.T) {
	r := newResults(t)
	r.serverStatus(t, now, []openPR{{Number: 1, Title: "a", Head: "a", Skipped: "fork"}, {Number: 2, Title: "b", Head: "b", Skipped: "other_branch"}, {Number: 3, Title: "c", Head: "c", Skipped: "new"}})
	inOrder(t, r.get(t, "/", 200), "#1 a From a fork Not planned", "#2 b Targets another branch Not planned", "#3 c", "for a reason that this version of gruntled doesn’t know", "Not planned")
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
