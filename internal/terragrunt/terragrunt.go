// Package terragrunt runs Terragrunt and reads the files it writes.
package terragrunt

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
)

// Unit is what Terragrunt recorded about one unit in a run.
type Unit struct {
	Name string
	// Result is empty if the unit is missing from the report, or the report is missing or invalid.
	Result Result
	// Plan is nil if the unit has no valid plan JSON.
	Plan *Plan
	// Dependencies names the units this one depends on directly.
	Dependencies []string
}

// Result is a unit's result in Terragrunt's report. The report can hold values other than these.
type Result string

const (
	Succeeded Result = "succeeded"
	Failed    Result = "failed"
	EarlyExit Result = "early exit"
)

// Plan is the part of OpenTofu's plan JSON that describes changes.
type Plan struct {
	FormatVersion   string `json:"format_version"`
	Errored         bool   `json:"errored"`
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

// ParsePlan parses plan JSON. A plan that stopped at an error is invalid, because it lacks some of the changes.
func ParsePlan(data []byte) (*Plan, error) {
	var plan Plan
	if err := json.Unmarshal(data, &plan); err != nil {
		return nil, err
	}
	if plan.FormatVersion == "" {
		return nil, errors.New("not plan JSON: no format_version")
	}
	if plan.Errored {
		return nil, errors.New("the plan is incomplete: errored is true")
	}
	return &plan, nil
}

// PlanAll plans every unit under dir and returns them sorted by name. A unit that fails to plan is not an error.
//
// Terragrunt's own output is dropped, because it can contain private values.
func PlanAll(dir string) (units []Unit, err error) {
	// Plan JSON holds sensitive values in plain text, so it must not outlive this function.
	scratch, err := os.MkdirTemp("", "gruntled-")
	if err != nil {
		return nil, err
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
		return nil, fmt.Errorf("terragrunt run: %w", err)
	}

	// The run generates the units of stacks, so look for units after it.
	dependencies, err := find(dir)
	if err != nil {
		return nil, err
	}
	names := slices.Collect(maps.Keys(dependencies))
	results := readReport(reportFile)
	for name := range results {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		units = append(units, Unit{
			Name:         name,
			Result:       results[name],
			Plan:         readPlan(filepath.Join(jsonDir, name, "tfplan.json")),
			Dependencies: dependencies[name],
		})
	}
	return units, nil
}

// find returns every unit under dir, with the names of the units it depends on directly.
func find(dir string) (map[string][]string, error) {
	cmd := exec.Command("terragrunt", "find", "--json", "--dependencies")
	cmd.Dir = dir
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("terragrunt find: %w", err)
	}
	var found []struct {
		Type, Path   string
		Dependencies []string
	}
	if err := json.Unmarshal(output, &found); err != nil {
		return nil, fmt.Errorf("terragrunt find: %w", err)
	}
	units := make(map[string][]string, len(found))
	for _, component := range found {
		// A stack is never planned itself, only the units it generates.
		if component.Type != "stack" {
			for i, path := range component.Dependencies {
				// A dependency on a unit's file is listed as that file. Terragrunt won't plan the dependent.
				if info, err := os.Stat(filepath.Join(dir, path)); err == nil && !info.IsDir() {
					component.Dependencies[i] = filepath.Dir(path)
				}
			}
			units[component.Path] = component.Dependencies
		}
	}
	if len(units) == 0 {
		return nil, fmt.Errorf("no units found in %s", dir)
	}
	return units, nil
}

// readReport returns the result of each unit in a report, or nothing if the report is missing or invalid.
func readReport(path string) map[string]Result {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var report []struct {
		Name   string
		Result Result
	}
	if err := json.Unmarshal(data, &report); err != nil {
		return nil
	}
	results := make(map[string]Result, len(report))
	for _, unit := range report {
		results[unit.Name] = unit.Result
	}
	return results
}

// readPlan returns nil if the plan JSON is missing or invalid.
func readPlan(path string) *Plan {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	plan, err := ParsePlan(data)
	if err != nil {
		return nil
	}
	return plan
}
