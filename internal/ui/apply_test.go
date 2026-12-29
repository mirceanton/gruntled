package ui_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
)

// The pages must believe what applies really save. Only Terragrunt and OpenTofu are fake here: app has a plan, but dns
// couldn't be planned before the apply.
func TestSavedApplies(t *testing.T) {
	const applied = `[{"Name": "app", "Result": "succeeded"}, {"Name": "dns", "Result": "succeeded"}]`
	for _, test := range []struct {
		name, report, cleanup string
		status                store.Status
		outcome               store.Outcome
		completion            result.Completion
		overview, page, row   []string
		not                   []string
	}{
		{
			name: "success", report: applied, status: store.Succeeded, outcome: store.Applied, completion: result.Complete,
			overview: []string{"The last apply succeeded", "2 units applied"},
			page: []string{"Applied to 2 units", "The plan just before had 1 to create. What changed in 1 unit isn’t known.",
				"dns Applied", "It couldn’t be planned before the apply", "app Applied 1 create", "Shown as planned just before the apply.", "a.b will be created"},
			row: []string{"Applied 1 create rest not known"},
			not: []string{"Needs attention", "can’t be relied on"},
		},
		{
			name: "partial failure", status: store.Failed, outcome: store.DidFail, completion: result.Incomplete,
			report:   `[{"Name": "app", "Result": "succeeded"}, {"Name": "dns", "Result": "failed", "Reason": "run error", "Cause": "Error: no such zone"}]`,
			overview: []string{"Apply failed in dns", "1 unit failed.", "Needs attention", "may differ until an apply succeeds", "Error: no such zone"},
			page:     []string{"Apply failed in dns", "1 unit failed.", "dns Failed", "Error: no such zone", "app Applied 1 create", "Log"},
			row:      []string{"Failed 1 create rest not known"},
			not:      []string{"Every unit was applied", "can’t be relied on"},
		},
		{
			name: "failed cleanup", report: applied, status: store.Failed, outcome: store.DidFail, completion: result.Complete,
			cleanup:  `mkdir "$out/kept"; touch "$out/kept/file"; chmod 500 "$out/kept"`,
			overview: []string{"Apply failed", "Every unit was applied, but something went wrong after that.", "Needs attention", "Every unit was applied, but something went wrong after that.", "View apply"},
			page:     []string{"Apply failed", "Every unit was applied, but something went wrong after that. The log may say why.", "dns Applied", "app Applied 1 create", "Log", "Applying every unit."},
			row:      []string{"Failed 1 create rest not known"},
			not:      []string{"may differ until", "can’t be relied on"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.cleanup != "" && os.Getuid() == 0 {
				t.Skip("root can delete everything")
			}
			r := newResults(t)
			outcome := saveApply(t, r.dir, test.report, test.cleanup)
			if outcome.Status != test.status || outcome.Summary.Result != test.completion {
				t.Fatalf("got status %s and result %s", outcome.Status, outcome.Summary.Result)
			}
			// The pages are opened just after the apply.
			clock := now
			now = time.Now()
			defer func() { now = clock }()
			runs, err := store.OpenRuns(r.dir, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := runs.Get(outcome.Summary.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if saved.Outcome() != test.outcome || saved.Problem != "" || len(saved.Units) != 2 {
				t.Errorf("got %s with %d units and problem %q", saved.Outcome(), len(saved.Units), saved.Problem)
			}
			for target, want := range map[string][]string{"/": test.overview, "/runs/" + saved.ID: test.page, "/runs": test.row} {
				page := r.get(t, target, 200)
				inOrder(t, page, want...)
				without(t, page, test.not...)
			}
		})
	}
}

// saveApply applies two units and saves the run in results. report is Terragrunt's, and cleanup runs at the end of the apply.
func saveApply(t *testing.T, results, report, cleanup string) *run.Outcome {
	t.Helper()
	dir := t.TempDir()
	bin, repo := filepath.Join(dir, "bin"), filepath.Join(dir, "repo")
	for path, text := range map[string]string{
		filepath.Join(repo, "app/terragrunt.hcl"): "",
		filepath.Join(repo, "dns/terragrunt.hcl"): "",
		filepath.Join(bin, "tofu"): `#!/bin/sh
case "$1" in
  --version) echo OpenTofu v1.13.2 ;;
  -chdir=*) case "$1" in */app/*) echo '  # a.b will be created' ;; *) exit 1 ;; esac ;;
esac
`,
		filepath.Join(bin, "terragrunt"): `#!/bin/sh
case "$*" in
  --version) echo "terragrunt version v1.2.0"; exit ;;
  find*) echo '[{"type": "unit", "path": "app"}, {"type": "unit", "path": "dns"}]'; exit ;;
esac
while [ $# -gt 0 ]; do
  case "$1" in
    --out-dir) out=$2 ;;
    --json-out-dir) json=$2 ;;
    --report-file) report=$2 ;;
    plan | apply) command=$1 ;;
  esac
  shift
done
mkdir -p "$out/app" "$out/dns"
if [ "$command" = plan ]; then
  mkdir -p "$json/app"
  echo '{"format_version": "1.2", "resource_changes": [{"address": "a.b", "change": {"actions": ["create"]}}]}' >"$json/app/tfplan.json"
  printf ok >"$out/app/tfplan.tfplan.check"
  echo '[{"Name": "app", "Result": "succeeded"}, {"Name": "dns", "Result": "failed", "Reason": "run error", "Cause": "no outputs yet"}]' >"$report"
  exit 1
fi
printf ok >"$out/app/tfplan.tfplan.apply"
printf ok >"$out/dns/tfplan.tfplan.apply"
echo '` + report + `' >"$report"
` + cleanup + "\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	config := run.Config{Repo: repo, Results: results, Scratch: filepath.Join(dir, "scratch")}
	t.Cleanup(func() {
		kept, _ := filepath.Glob(filepath.Join(config.Scratch, "*/apply/applies/kept"))
		for _, path := range kept {
			_ = os.Chmod(path, 0o700)
		}
	})
	outcome, err := run.Execute(t.Context(), config, result.KindApply)
	if outcome == nil || (err != nil) != (cleanup != "") {
		t.Fatalf("got outcome %v and error %v", outcome, err)
	}
	return outcome
}
