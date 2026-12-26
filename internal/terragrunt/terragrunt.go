// Package terragrunt runs Terragrunt and reads the files it writes.
package terragrunt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// Unit is what Terragrunt recorded about one unit in a run.
type Unit struct {
	Name string
	// Result is empty if the unit isn't in the report exactly once, or the report is missing or invalid.
	Result Result
	// Plan is nil if the unit has no valid plan JSON, or succeeded but its plan can't be shown or isn't known to be full.
	Plan *Plan
	// PlanText is the readable plan. It is private, because it hides only the values marked sensitive.
	PlanText string
	// ErrorText is why the unit didn't succeed. It is private.
	ErrorText string
	// Dependencies names the units this one depends on directly.
	Dependencies []string
}

// Versions holds the versions of the tools used.
type Versions struct {
	Terragrunt string `json:"terragrunt"`
	OpenTofu   string `json:"opentofu"`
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

// ToolVersions returns the versions of the tools that run in dir.
func ToolVersions(ctx context.Context, dir string, log io.Writer) (Versions, error) {
	var versions Versions
	text, err := output(ctx, dir, log, "terragrunt", "--version")
	if err != nil {
		return versions, err
	}
	// For example "terragrunt version v1.2.0".
	fields := strings.Fields(string(text))
	if len(fields) != 3 {
		return versions, errors.New("terragrunt --version: unrecognised output")
	}
	versions.Terragrunt = strings.TrimPrefix(fields[2], "v")

	text, err = output(ctx, dir, log, "tofu", "version", "-json")
	if err != nil {
		return versions, err
	}
	var tofu struct {
		Version string `json:"terraform_version"`
	}
	if err := json.Unmarshal(text, &tofu); err != nil {
		return versions, fmt.Errorf("tofu version: %w", err)
	}
	versions.OpenTofu = tofu.Version
	return versions, nil
}

// PlanAll plans every unit under dir and returns them sorted by name. A unit that fails to plan is not an error.
//
// It leaves saved plans and plan JSON in scratch. Plan JSON holds sensitive values in plain text, so the caller must
// delete scratch. Nothing writes to it any more once PlanAll returns, even if ctx is cancelled. What the tools print
// goes to log, which is private.
func PlanAll(ctx context.Context, dir, scratch string, log *os.File) ([]Unit, error) {
	if err := checkExcludesFile(dir); err != nil {
		return nil, err
	}
	tofu, err := createStandIn(scratch)
	if err != nil {
		return nil, err
	}
	plans := filepath.Join(scratch, plansDir)
	jsonDir := filepath.Join(scratch, "json")
	reportFile := filepath.Join(scratch, "report.json")

	cmd := command(ctx, dir, "terragrunt", "run", "--all",
		"--no-filters-file", "--tf-path", tofu,
		"--out-dir", plans, "--json-out-dir", jsonDir,
		"--report-file", reportFile, "--report-format", "json",
		"--", "plan", "-lock=false")
	cmd.Stdout, cmd.Stderr = log, log
	// The exit code can't be trusted either way, so only a failure to run Terragrunt at all matters here.
	var exitError *exec.ExitError
	if err := run(cmd); err != nil && !errors.As(err, &exitError) {
		return nil, fmt.Errorf("terragrunt run: %w", err)
	}

	// The run generates the units of stacks, so look for units after it.
	dependencies, err := find(ctx, dir, log)
	if err != nil {
		return nil, err
	}
	names := slices.Collect(maps.Keys(dependencies))
	report := readReport(reportFile)
	onDisk, err := unitsOnDisk(dir)
	if err != nil {
		return nil, err
	}
	leftOut := make(map[string]bool)
	for _, name := range slices.Concat(slices.Collect(maps.Keys(report)), onDisk) {
		if !slices.Contains(names, name) {
			_, reported := report[name]
			leftOut[name] = !reported
			names = append(names, name)
		}
	}
	slices.Sort(names)
	units := make([]Unit, len(names))
	var wait sync.WaitGroup
	slots := make(chan struct{}, runtime.NumCPU())
	for i, name := range names {
		units[i] = Unit{
			Name:         name,
			Result:       report[name].Result,
			Plan:         readPlan(filepath.Join(jsonDir, name, "tfplan.json")),
			ErrorText:    report[name].errorText(),
			Dependencies: dependencies[name],
		}
		if leftOut[name] {
			units[i].ErrorText = "Terragrunt left this unit out of the run.\n"
			continue
		}
		wait.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			file := filepath.Join(plans, name, planFile)
			show(ctx, dir, file, &units[i])
			if err := planCheck(file); err != nil && units[i].Result == Succeeded {
				units[i].Plan = nil
				units[i].ErrorText += err.Error() + "\n"
			}
		})
	}
	wait.Wait()
	return units, ctx.Err()
}

// show sets the unit's readable plan. A failed unit can have a partial plan or none, but a unit that succeeded must
// have one that can be reviewed.
//
// It runs tofu itself, because Terragrunt can't show a plan that was made with a dependency's mock outputs.
func show(ctx context.Context, dir, file string, unit *Unit) {
	var stderr bytes.Buffer
	text, err := output(ctx, dir, &stderr, "tofu", "show", "-no-color", file)
	if err == nil {
		unit.PlanText = strings.TrimSpace(string(text)) + "\n"
	} else if unit.Result == Succeeded {
		unit.Plan = nil
		unit.ErrorText += fmt.Sprintf("%v\n%s", err, &stderr)
	}
}

// find returns every unit under dir, with the names of the units it depends on directly.
func find(ctx context.Context, dir string, log io.Writer) (map[string][]string, error) {
	text, err := output(ctx, dir, log, "terragrunt", "find", "--json", "--dependencies", "--no-filters-file")
	if err != nil {
		return nil, err
	}
	var found []struct {
		Type, Path   string
		Dependencies []string
	}
	if err := json.Unmarshal(text, &found); err != nil {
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

// reportEntry is one unit in Terragrunt's report.
type reportEntry struct {
	Name          string
	Result        Result
	Reason, Cause string
}

func (e reportEntry) errorText() string {
	if e.Reason == "" && e.Cause == "" {
		return ""
	}
	return e.Reason + ": " + strings.TrimSpace(e.Cause) + "\n"
}

// readReport returns the entry of each unit in a report, or nothing if the report is missing or invalid.
func readReport(path string) map[string]reportEntry {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var report []reportEntry
	if err := json.Unmarshal(data, &report); err != nil {
		return nil
	}
	entries := make(map[string]reportEntry, len(report))
	for _, entry := range report {
		if _, found := entries[entry.Name]; found {
			entry = reportEntry{Name: entry.Name, Reason: "invalid report", Cause: "Terragrunt reported this unit more than once."}
		}
		entries[entry.Name] = entry
	}
	return entries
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
