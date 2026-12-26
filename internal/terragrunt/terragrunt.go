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
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/mirceanton/gruntled/internal/process"
)

// Unit is what Terragrunt recorded about one unit in a run.
type Unit struct {
	Name string
	// Result is empty if the unit is missing from the report, or the report is missing or invalid.
	Result Result
	// Plan is nil if the unit has no valid plan JSON, or succeeded but its plan can't be shown.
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

var versionNumber = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+\S*)`)

// ToolVersions returns the versions of the tools that run in dir, without a leading v. If it can't tell the version of
// one, it leaves that empty, still looks for the other and returns an error.
//
// env is the environment of the tools, here and in PlanAll, or nil for the one of this process.
func ToolVersions(ctx context.Context, dir string, env []string, log io.Writer) (Versions, error) {
	find := func(tool string) (string, error) {
		text, err := output(ctx, dir, env, log, tool, "--version")
		if err != nil {
			return "", err
		}
		match := versionNumber.FindSubmatch(text)
		if match == nil {
			return "", fmt.Errorf("%s --version: unrecognised output", tool)
		}
		return string(match[1]), nil
	}
	terragrunt, terragruntErr := find("terragrunt")
	tofu, tofuErr := find("tofu")
	return Versions{Terragrunt: terragrunt, OpenTofu: tofu}, errors.Join(terragruntErr, tofuErr)
}

// PlanAll plans every unit under dir and returns them sorted by name. A unit that fails to plan is not an error.
//
// It leaves saved plans and plan JSON in scratch. Plan JSON holds sensitive values in plain text, so the caller must
// delete scratch. Nothing writes to it any more once PlanAll returns, even if ctx is cancelled. What the tools print
// goes to log, which is private.
func PlanAll(ctx context.Context, dir string, env []string, scratch string, log *os.File) ([]Unit, error) {
	plansDir := filepath.Join(scratch, "plans")
	jsonDir := filepath.Join(scratch, "json")
	reportFile := filepath.Join(scratch, "report.json")

	cmd := command(ctx, dir, env, "terragrunt", "run", "--all",
		"--out-dir", plansDir, "--json-out-dir", jsonDir,
		"--report-file", reportFile, "--report-format", "json",
		"--", "plan", "-lock=false")
	cmd.Stdout, cmd.Stderr = log, log
	// The exit code can't be trusted either way, so all that matters here is whether Terragrunt ran to its end.
	var exitError *exec.ExitError
	if err := process.Run(cmd); err != nil && (!errors.As(err, &exitError) || !exitError.Exited()) {
		return nil, fmt.Errorf("terragrunt run: %w", err)
	}

	// The run generates the units of stacks, so look for units after it.
	dependencies, err := find(ctx, dir, env, log)
	if err != nil {
		return nil, err
	}
	names := slices.Collect(maps.Keys(dependencies))
	report := readReport(reportFile)
	for name := range report {
		if !slices.Contains(names, name) {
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
		wait.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			show(ctx, dir, env, filepath.Join(plansDir, name, "tfplan.tfplan"), &units[i])
		})
	}
	wait.Wait()
	return units, ctx.Err()
}

// show sets the unit's readable plan. A failed unit can have a partial plan or none, but a unit that succeeded must
// have one that can be reviewed.
//
// It runs tofu itself, because Terragrunt can't show a plan that was made with a dependency's mock outputs.
func show(ctx context.Context, dir string, env []string, file string, unit *Unit) {
	var stderr bytes.Buffer
	text, err := output(ctx, dir, env, &stderr, "tofu", "show", "-no-color", file)
	if err == nil {
		unit.PlanText = strings.TrimSpace(string(text)) + "\n"
	} else if unit.Result == Succeeded {
		unit.Plan = nil
		unit.ErrorText += fmt.Sprintf("%v\n%s", err, &stderr)
	}
}

// find returns every unit under dir, with the names of the units it depends on directly.
func find(ctx context.Context, dir string, env []string, log io.Writer) (map[string][]string, error) {
	text, err := output(ctx, dir, env, log, "terragrunt", "find", "--json", "--dependencies")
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
