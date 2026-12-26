// Package terragrunt runs Terragrunt and reads the files it writes.
package terragrunt

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
)

// Run is what Terragrunt recorded about one run over all units.
type Run struct {
	// Units holds the name of every unit in the project or in the report, sorted.
	Units []string
	// Results holds the report's result for each unit. It is empty if the report is missing or invalid.
	Results map[string]string
	// Plans holds the plan of each unit that has valid plan JSON.
	Plans map[string]Plan
}

// Plan is the part of OpenTofu's plan JSON that describes changes.
type Plan struct {
	FormatVersion   string `json:"format_version"`
	ResourceChanges []struct {
		PreviousAddress string `json:"previous_address"`
		Change          struct {
			Actions   []string  `json:"actions"`
			Importing *struct{} `json:"importing"`
		} `json:"change"`
	} `json:"resource_changes"`
	OutputChanges map[string]struct {
		Actions []string `json:"actions"`
	} `json:"output_changes"`
}

// PlanAll plans every unit under dir. A unit that fails to plan is not an error: Run says what happened to each one.
//
// Terragrunt's own output is dropped, because it can contain private values.
func PlanAll(dir string) (run Run, err error) {
	units, err := find(dir)
	if err != nil {
		return Run{}, err
	}

	// Plan JSON holds sensitive values in plain text, so it must not outlive this function.
	scratch, err := os.MkdirTemp("", "gruntled-")
	if err != nil {
		return Run{}, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()
	jsonDir := filepath.Join(scratch, "json")
	reportFile := filepath.Join(scratch, "report.json")

	cmd := exec.Command("terragrunt", "run", "--all",
		"--out-dir", filepath.Join(scratch, "plans"), "--json-out-dir", jsonDir,
		"--report-file", reportFile, "--report-format", "json",
		"--", "plan", "-lock=false")
	cmd.Dir = dir
	// The exit code can't be trusted either way, so only a failure to run Terragrunt at all matters here.
	var exitError *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exitError) {
		return Run{}, fmt.Errorf("terragrunt run: %w", err)
	}

	run = Run{Units: units, Results: readReport(reportFile), Plans: map[string]Plan{}}
	for name := range run.Results {
		if !slices.Contains(run.Units, name) {
			run.Units = append(run.Units, name)
		}
	}
	slices.Sort(run.Units)
	for _, name := range run.Units {
		if plan, ok := readPlan(filepath.Join(jsonDir, name, "tfplan.json")); ok {
			run.Plans[name] = plan
		}
	}
	return run, nil
}

// find returns the name of every unit under dir.
func find(dir string) ([]string, error) {
	cmd := exec.Command("terragrunt", "find", "--json")
	cmd.Dir = dir
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("terragrunt find: %w", err)
	}
	var found []struct{ Path string }
	if err := json.Unmarshal(output, &found); err != nil {
		return nil, fmt.Errorf("terragrunt find: %w", err)
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("no units found in %s", dir)
	}
	units := make([]string, len(found))
	for i, unit := range found {
		units[i] = unit.Path
	}
	return units, nil
}

// readReport returns the result of each unit in a report, or nothing if the report is missing or invalid.
func readReport(path string) map[string]string {
	var report []struct{ Name, Result string }
	if err := readJSON(path, &report); err != nil {
		return nil
	}
	results := make(map[string]string, len(report))
	for _, unit := range report {
		results[unit.Name] = unit.Result
	}
	return results
}

// readPlan reports false if the plan JSON is missing or invalid.
func readPlan(path string) (Plan, bool) {
	var plan Plan
	err := readJSON(path, &plan)
	return plan, err == nil && plan.FormatVersion != ""
}

func readJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}
