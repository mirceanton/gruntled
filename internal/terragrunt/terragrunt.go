// Package terragrunt runs Terragrunt and reads the files it writes.
package terragrunt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mirceanton/gruntled/internal/disk"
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
	// Applied is the result of applying the unit. Only ApplyAll sets it, and Result is then that of the plan before it. It is
	// Succeeded only if the whole unit is known to have been applied, and empty if nobody knows what happened.
	Applied Result
	// Lock is set if the unit wasn't applied because someone else holds the lock of its state.
	Lock *Lock
	// Unsaved is true if the state of the unit wasn't saved after an apply, or may not have been.
	Unsaved bool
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
// env is the environment of the tools, here, in PlanAll and in ApplyAll, or nil for the one of this process.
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
	var tofu string
	_, tofuErr := realTofu(StandInName, "")
	if tofuErr == nil {
		tofu, tofuErr = find("tofu")
		if tofuErr != nil && getenv(env, "TF_CLI_ARGS") != "" {
			tofuErr = fmt.Errorf("%w: TF_CLI_ARGS is added to every tofu command, not only plans. Unset it, or move arguments for plans to TF_CLI_ARGS_plan", tofuErr)
		}
	}
	return Versions{Terragrunt: terragrunt, OpenTofu: tofu}, errors.Join(terragruntErr, tofuErr)
}

// ErrUnsavedByHook means that a state may not be saved after a plan. A plan saves none itself, but a hook in it can apply something. The
// state can also be from another apply in the same project, which nobody can tell apart. If it is in the downloads, they stay.
var ErrUnsavedByHook = errors.New("a hook, or another apply in this project, may have left a state that couldn't be saved")

// PlanAll plans every unit under dir and returns them sorted by name. A unit that fails to plan is not an error.
//
// It leaves saved plans and plan JSON in scratch. Plan JSON holds sensitive values in plain text, so the caller must
// delete scratch. Nothing writes to it any more once PlanAll returns, even if ctx is cancelled. What the tools print
// goes to log, which is private. missingSubmodules holds the absolute paths of submodules that aren't checked out.
//
// With limited, plans and errors that are too long to be saved are left out or shortened. A unit without its plan never
// counts as planned. blocks is for the plan before an apply: if it says that there is a journal, hooks that apply something with tofu are
// recorded there.
func PlanAll(ctx context.Context, dir string, env []string, scratch string, blocks Blocks, missingSubmodules []string, limited bool, log io.Writer) (units []Unit, err error) {
	if err := errors.Join(checkConfigName(env), checkExcludesFile(dir)); err != nil {
		return nil, err
	}
	tofu, err := createStandIn(scratch)
	if err != nil {
		// It names files in scratch.
		fmt.Fprintln(log, err)
		return nil, ErrStandIn
	}
	downloads, err := createDownloadDir(dir, "gruntled-")
	if err != nil {
		fmt.Fprintln(log, err)
		return nil, errors.New("can't create a directory for downloads in the working directory")
	}
	defer func() {
		if files, searchErr := UnsavedState(downloads); len(files) > 0 || searchErr != nil {
			fmt.Fprintln(log, "A state couldn't be saved, or the search for it failed:", files, searchErr)
			err = errors.Join(err, ErrUnsavedByHook)
			return
		}
		if removeErr := removeDownloadDir(downloads); removeErr != nil {
			fmt.Fprintln(log, removeErr)
			err = errors.Join(err, errors.New("can't delete the downloaded sources in the working directory"))
		}
	}()
	plans := filepath.Join(scratch, plansDir)
	jsonDir := filepath.Join(scratch, jsonPlansDir)
	reportFile := filepath.Join(scratch, "report.json")

	cmd := command(ctx, dir, env, "terragrunt", "run", "--all",
		"--no-filters-file", "--tf-path", tofu, "--download-dir", downloads,
		"--out-dir", plans, "--json-out-dir", jsonDir,
		"--report-file", reportFile, "--report-format", "json",
		"--", "plan", "-lock=false")
	if blocks.Journal {
		cmd.Env, err = putStandInFirst(cmd.Env, tofu)
		if err == nil {
			err = saveApplyContext(scratch, dir, downloads, blocks, cmd)
		}
		if err != nil {
			fmt.Fprintln(log, err)
			return nil, ErrStandIn
		}
	}
	// The exit code can't be trusted either way, so all that matters here is whether Terragrunt ran to its end.
	var exitError *exec.ExitError
	if err := runWithLog(cmd, log); err != nil && (!errors.As(err, &exitError) || !exitError.Exited()) {
		return nil, fmt.Errorf("terragrunt run: %w", err)
	}

	found, err := findUnits(ctx, dir, env, reportFile, missingSubmodules, log)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("no units found in %s", dir)
	}

	most := int64(math.MaxInt64)
	if limited {
		most = maxPlanTexts
	}
	var used atomic.Int64
	units = make([]Unit, len(found))
	var wait sync.WaitGroup
	slots := make(chan struct{}, runtime.NumCPU())
	for i, unit := range found {
		units[i] = Unit{Name: unit.name, Dependencies: unit.dependencies}
		if unit.problem != "" {
			units[i].ErrorText = unit.problem + "\n"
			continue
		}
		units[i].Result = unit.report.Result
		units[i].Plan = readPlan(filepath.Join(jsonDir, unit.path, "tfplan.json"))
		units[i].ErrorText = unit.report.errorText()
		wait.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			file := filepath.Join(plans, unit.path, planFile)
			show(ctx, dir, env, file, &used, most, &units[i])
			if err := planCheck(file); err != nil && units[i].Result == Succeeded {
				units[i].Plan = nil
				units[i].ErrorText += err.Error() + "\n"
			}
		})
	}
	wait.Wait()
	if limited {
		limitErrors(units)
	}
	return units, ctx.Err()
}

// foundUnit is a unit or a directory that may hold one, and what Terragrunt's report says about it.
type foundUnit struct {
	// path is relative to the working directory. name is the same, except for a unit in the working directory itself.
	name, path string
	// problem says why the unit can't have been run properly. It is private.
	problem string
	// report is empty if the report doesn't mention the unit.
	report       reportEntry
	dependencies []string
}

// findUnits returns every unit under dir after a run, sorted by name. The run generates the units of stacks, so an earlier
// search would miss them.
func findUnits(ctx context.Context, dir string, env []string, reportFile string, missingSubmodules []string, log io.Writer) ([]foundUnit, error) {
	found, err := scanDisk(ctx, dir, missingSubmodules, log)
	if err != nil {
		return nil, err
	}
	dependencies, stacks, err := find(ctx, dir, env, log)
	if err != nil {
		return nil, err
	}
	root, err := rootName(dir)
	if err != nil {
		return nil, err
	}
	report := readReport(reportFile)
	// Terragrunt calls a unit in dir itself "." everywhere except in the report.
	if _, found := dependencies["."]; found {
		report["."] = report[root]
		if _, found := dependencies[root]; !found {
			delete(report, root)
		}
	}

	names := make(map[string]bool)
	for _, name := range slices.Concat(slices.Collect(maps.Keys(dependencies)), slices.Collect(maps.Keys(report))) {
		names[name] = true
	}
	for _, name := range slices.Concat(found.units, found.stacks) {
		if !names[name] && !stacks[name] {
			found.problems[name] = "Terragrunt left this unit or stack out of the run."
		}
	}
	for name := range found.problems {
		names[name] = true
	}

	publicName := func(path string) string {
		if path == "." {
			return root
		}
		return path
	}
	var units []foundUnit
	for path := range names {
		unit := foundUnit{name: publicName(path), path: path, problem: found.problems[path], report: report[path]}
		for _, dependency := range dependencies[path] {
			unit.dependencies = append(unit.dependencies, publicName(dependency))
		}
		units = append(units, unit)
	}
	slices.SortFunc(units, func(a, b foundUnit) int { return strings.Compare(a.name, b.name) })
	return units, nil
}

// createDownloadDir returns a new directory for the sources that Terragrunt downloads and the modules that OpenTofu
// installs. Terragrunt's own ones can hold outdated copies, which it uses without a word. --source-update would delete
// those, but also any state in them.
//
// It isn't in scratch, which can be in memory. Terragrunt doesn't look for units in it.
func createDownloadDir(dir, prefix string) (string, error) {
	path, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	path = filepath.Join(path, cacheDir)
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(path, prefix)
}

func removeDownloadDir(path string) error {
	// It must go after a cancelled run too.
	err := disk.RemoveAll(context.Background(), path, nil)
	// This fails if the directory wasn't there only for gruntled. A link to another place never was.
	parent := filepath.Dir(path)
	if info, statErr := os.Lstat(parent); statErr == nil && info.IsDir() {
		_ = os.Remove(parent)
	}
	return err
}

// rootName returns the name of a unit in dir itself, which is what Terragrunt's report calls it.
func rootName(dir string) (string, error) {
	path, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	path, err = filepath.EvalSymlinks(path)
	return filepath.Base(path), err
}

// show sets the unit's readable plan. A failed unit can have a partial plan or none, but a unit that succeeded must
// have one that can be reviewed.
//
// It runs tofu itself, because Terragrunt can't show a plan that was made with a dependency's mock outputs. The texts of all
// units may take up most bytes together, and used counts them.
func show(ctx context.Context, dir string, env []string, file string, used *atomic.Int64, most int64, unit *Unit) {
	text, stderr := limitedBuffer{most: most}, limitedBuffer{most: int64(maxErrorText)}
	err := outputTo(ctx, dir, env, &text, &stderr, "tofu", "-chdir="+file+showSuffix, "show", "-no-color", file)
	if err == nil && (text.over || !takeSpace(used, int64(text.Len()), most)) {
		err = errPlanTooLong
		if unit.Result != Succeeded {
			unit.ErrorText += err.Error() + "\n"
		}
	}
	if err == nil {
		unit.PlanText = strings.TrimSpace(text.String()) + "\n"
	} else if unit.Result == Succeeded {
		unit.Plan = nil
		unit.ErrorText += fmt.Sprintf("%v\n%s", err, stderr.String())
	}
}

// find returns every unit under dir, with the names of the units it depends on directly, and every stack.
func find(ctx context.Context, dir string, env []string, log io.Writer) (units map[string][]string, stacks map[string]bool, err error) {
	text, err := output(ctx, dir, env, log, "terragrunt", "find", "--json", "--dependencies", "--no-filters-file")
	if err != nil {
		return nil, nil, err
	}
	var found []struct {
		Type, Path   string
		Dependencies []string
	}
	if err := json.Unmarshal(text, &found); err != nil {
		return nil, nil, fmt.Errorf("terragrunt find: %w", err)
	}
	units, stacks = make(map[string][]string, len(found)), make(map[string]bool)
	for _, component := range found {
		// A stack is never planned itself, only the units it generates.
		if component.Type == "stack" {
			stacks[component.Path] = true
		} else {
			for i, path := range component.Dependencies {
				// A dependency on a unit's file is listed as that file. Terragrunt won't plan the dependent.
				if info, err := os.Stat(filepath.Join(dir, path)); err == nil && !info.IsDir() {
					component.Dependencies[i] = filepath.Dir(path)
				}
			}
			units[component.Path] = component.Dependencies
		}
	}
	return units, stacks, nil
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
	entries := make(map[string]reportEntry)
	data, err := readFile(path)
	if err != nil {
		return entries
	}
	var report []reportEntry
	if err := json.Unmarshal(data, &report); err != nil {
		return entries
	}
	for _, entry := range report {
		if _, found := entries[entry.Name]; found {
			entry = reportEntry{Name: entry.Name, Reason: "invalid report", Cause: "Terragrunt reported this unit more than once."}
		}
		entries[entry.Name] = entry
	}
	return entries
}

// readFile is os.ReadFile for files in scratch, where a project's code can write too. Reading a pipe would never end.
func readFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("not a file")
	}
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// readPlan returns nil if the plan JSON is missing or invalid.
func readPlan(path string) *Plan {
	data, err := readFile(path)
	if err != nil {
		return nil
	}
	plan, err := ParsePlan(data)
	if err != nil {
		return nil
	}
	return plan
}
