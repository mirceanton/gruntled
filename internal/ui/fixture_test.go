package ui_test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/ui"
)

// now is when every page in these tests is opened. It isn't in UTC, because readers rarely are.
var now = time.Date(2026, 12, 26, 14, 6, 20, 0, time.FixedZone("EET", 2*60*60))

// results is a results directory. Its files are written as section 6 of docs/design.md describes them, and not by the
// code that saves runs, because the pages must also cope with files that this version never writes.
type results struct{ dir string }

func newResults(t *testing.T) results {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	return results{dir}
}

type counts map[string]int

type unit struct {
	name, status string
	counts       counts
	provisional  bool
	plan, err    string
	// notPlanned is for a unit that was applied although nothing says what would change.
	notPlanned bool
}

type savedRun struct {
	kind, status, title, commit, head string
	pr, attempt                       int
	start                             time.Time
	took                              time.Duration
	units                             []unit
	log                               string
	removedUnits                      []string
	notPlanned                        string
	logCut                            int64
}

func (r results) write(t *testing.T, name string, value any) {
	t.Helper()
	data, isText := value.(string)
	if !isText {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		data = string(encoded)
	}
	path := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// save writes a run and returns its ID.
func (r results) save(t *testing.T, run savedRun) string {
	t.Helper()
	if run.pr != 0 && run.commit == "" {
		run.commit = run.head[:min(7, len(run.head))]
	}
	id := run.start.UTC().Format("20060102T150405Z") + "-" + run.kind
	record := map[string]any{
		"kind": run.kind, "attempt": max(run.attempt, 1), "status": run.status, "started_at": run.start.UTC(),
		"commit": run.commit, "head": run.head,
	}
	if run.pr != 0 {
		id += fmt.Sprintf("-pr%d", run.pr)
		record["pr"], record["title"] = run.pr, run.title
	}
	record["run_id"] = id
	if run.removedUnits != nil {
		record["removed_units"] = run.removedUnits
	}
	if run.notPlanned != "" {
		record["not_planned"] = run.notPlanned
	}
	if run.logCut != 0 {
		record["log_cut"] = run.logCut
	}
	if run.status != "running" {
		record["ended_at"] = run.start.Add(run.took).UTC()
	}
	dir := "runs/" + id + "/"
	r.write(t, dir+"run.json", record)
	if run.log != "" {
		r.write(t, dir+"private/log.txt", run.log)
	}
	if run.units == nil {
		return id
	}
	outcome, changed, risk := "complete", false, 0
	var units []map[string]any
	for _, u := range run.units {
		saved := map[string]any{"name": u.name, "status": u.status, "provisional": u.provisional}
		all := map[string]int{"create": 0, "update": 0, "replace": 0, "destroy": 0, "import": 0, "forget": 0, "move": 0, "output": 0}
		for kind, n := range u.counts {
			all[kind] = n
		}
		switch u.status {
		case "changes":
			changed = true
			saved["counts"] = all
		case "no_changes":
			saved["counts"] = all
		case "applied":
			if !u.notPlanned {
				saved["planned_counts"] = all
			}
		default:
			outcome = "incomplete"
			if u.counts != nil {
				saved["planned_counts"] = all
			}
		}
		switch {
		case !slices.Contains([]string{"changes", "no_changes", "applied"}, u.status) || all["destroy"]+all["replace"]+all["forget"] > 0:
			risk = max(risk, 3)
		case all["update"]+all["import"]+all["move"] > 0:
			risk = max(risk, 2)
		case all["create"]+all["output"] > 0:
			risk = max(risk, 1)
		}
		units = append(units, saved)
		if u.plan != "" {
			r.write(t, dir+"private/plans/"+u.name+".txt", u.plan)
		}
		if u.err != "" {
			r.write(t, dir+"private/errors/"+u.name+".txt", u.err)
		}
	}
	if run.kind == "drift" && outcome == "complete" {
		outcome = map[bool]string{true: "drifted", false: "clean"}[changed]
	}
	summary := map[string]any{
		"schema": 1, "run_id": id, "kind": run.kind, "result": outcome, "risk": []string{"none", "low", "medium", "high"}[risk],
		"pr": run.pr, "commit": run.commit,
		"tools": map[string]string{"terragrunt": "1.2.0", "opentofu": "1.13.2"}, "units": units,
	}
	if run.removedUnits != nil {
		summary["removed_units"] = run.removedUnits
	}
	r.write(t, dir+"summary.json", summary)
	return id
}

type openPR struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	Head    string `json:"head"`
	Skipped string `json:"skipped,omitempty"`
}

func (r results) serverStatus(t *testing.T, polled time.Time, prs []openPR, more ...any) {
	t.Helper()
	if prs == nil {
		prs = []openPR{}
	}
	status := map[string]any{"schema": 1, "repo": "mirceanton/mikrotik-terraform", "branch": "main", "polled_at": polled.UTC(), "pull_requests": prs}
	for i := 0; i < len(more); i += 2 {
		status[more[i].(string)] = more[i+1]
	}
	r.write(t, "status.json", status)
}

func (r results) handler(t *testing.T, log io.Writer) http.Handler {
	t.Helper()
	handler, err := ui.New(ui.Config{Results: r.dir, PublicURL: "https://gruntled.example.invalid", Now: func() time.Time { return now }},
		slog.New(slog.NewTextHandler(log, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

func request(handler http.Handler, method, target string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	r.Host = "gruntled.example.invalid"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

// get returns a page's HTML and fails unless its status is code.
func (r results) get(t *testing.T, target string, code int) string {
	t.Helper()
	var log strings.Builder
	w := request(r.handler(t, &log), http.MethodGet, target)
	if w.Code != code || log.Len() > 0 {
		t.Fatalf("%s: got %d, log %q\n%s", target, w.Code, &log, w.Body)
	}
	return w.Body.String()
}

// sampleUnits returns the units of the mocks: those in the pull request's plan, with their plans.
func sampleUnits(t *testing.T) (all []string, changed []unit) {
	t.Helper()
	data, err := os.ReadFile("testdata/sample.json")
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Units   []string
		Changed []struct {
			Name        string
			Counts      counts
			Provisional bool
			Plan        string
		}
	}
	if err := json.Unmarshal(data, &sample); err != nil {
		t.Fatal(err)
	}
	for _, c := range sample.Changed {
		changed = append(changed, unit{name: c.Name, status: "changes", counts: c.Counts, provisional: c.Provisional, plan: c.Plan})
	}
	return sample.Units, changed
}

const (
	services = "mikrotik/router-rb5009/services/"
	head192  = "9d41c7e000000000000000000000000000000192"
	head190  = "1111111000000000000000000000000000000190"
	head193  = "3333333000000000000000000000000000000193"
)

// with returns every unit of the sample, in which only some are special.
func with(all []string, status string, special ...unit) []unit {
	var units []unit
	for _, name := range all {
		next := unit{name: name, status: status}
		for _, s := range special {
			if s.name == name {
				next = s
			}
		}
		units = append(units, next)
	}
	return units
}

func at(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, now.Location())
}

// mocks saves the runs that docs/ui shows, and returns the IDs of the plan of #192 and of the failed apply.
func mocks(t *testing.T) (r results, planID, applyID string) {
	t.Helper()
	r = newResults(t)
	all, changed := sampleUnits(t)
	dns := unit{name: services + "dns-server", status: "changes", counts: counts{"update": 1}, plan: `  # routeros_ip_dns_record.this["printer"] will be updated in-place
  ~ resource "routeros_ip_dns_record" "this" {
        id            = "*B"
      ~ address       = "192.0.2.30" -> "192.0.2.31"
    }

Plan: 0 to add, 1 to change, 0 to destroy.
`}
	dhcp := unit{name: services + "dhcp/trusted", status: "changes", counts: counts{"create": 1}, plan: `  # routeros_ip_dhcp_server_lease.this["laptop"] will be created
  + resource "routeros_ip_dhcp_server_lease" "this" {
      + address       = "192.0.2.40"
    }

Plan: 1 to add, 0 to change, 0 to destroy.
`}
	r.save(t, savedRun{kind: "drift", status: "succeeded", commit: "41fa9c3", start: at(25, 14, 24), took: 87 * time.Second, units: with(all, "no_changes")})
	applyID = r.save(t, savedRun{kind: "apply", status: "failed", commit: "7be10d2", attempt: 3, start: at(25, 20, 52), took: 400 * time.Second,
		log: "failed\n", units: with(all, "applied",
			unit{name: services + "wireguard/server", status: "failed", counts: counts{"update": 1}, err: `Error: failed to update routeros_interface_wireguard.this

  with routeros_interface_wireguard.this,
  on main.tf line 1, in resource "routeros_interface_wireguard" "this":
   1: resource "routeros_interface_wireguard" "this" {

dial tcp 192.0.2.1:8729: i/o timeout
`},
			unit{name: services + "wireguard/peers", status: "blocked"},
			unit{name: "1password/mikrotik-wireguard-keys", status: "blocked"},
			unit{name: services + "dns-server", status: "applied", counts: counts{"update": 1}, plan: `  # routeros_ip_dns_record.this["nas"] will be updated in-place
  ~ resource "routeros_ip_dns_record" "this" {
        id            = "*A"
      ~ address       = "192.0.2.20" -> "192.0.2.21"
    }
`})})
	r.save(t, savedRun{kind: "apply", status: "succeeded", commit: "c15c54e", start: at(25, 21, 10), took: 192 * time.Second,
		units: with(all, "applied", unit{name: services + "dns-server", status: "applied", counts: counts{"update": 2}, plan: dns.plan})})
	r.save(t, savedRun{kind: "drift", status: "succeeded", commit: "c15c54e", start: at(26, 6, 24), took: 89 * time.Second,
		units: with(all, "no_changes", dns, dhcp)})
	r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 190, title: "Allow the media player to reach the NAS", commit: head190[:7], head: head190,
		start: at(26, 13, 41), took: 91 * time.Second, units: with(all, "no_changes",
			unit{name: services + "firewall", status: "changes", counts: counts{"create": 1}, plan: "  # a.b will be created\n"})})
	planID = r.save(t, savedRun{kind: "plan", status: "succeeded", pr: 192, title: "Move guest Wi-Fi to its own VLAN", commit: head192[:7], head: head192,
		start: at(26, 14, 3), took: 108 * time.Second, units: with(all, "no_changes", changed...)})
	r.save(t, savedRun{kind: "plan", status: "running", pr: 193, title: "Update the routeros provider", commit: head193[:7], head: head193, start: at(26, 14, 6)})
	r.serverStatus(t, now.Add(-20*time.Second), []openPR{
		{Number: 193, Title: "Update the routeros provider", Head: head193},
		{Number: 192, Title: "Move guest Wi-Fi to its own VLAN", Head: head192},
		{Number: 190, Title: "Allow the media player to reach the NAS", Head: head190},
	})
	return r, planID, applyID
}
