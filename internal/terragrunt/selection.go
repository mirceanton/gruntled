package terragrunt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Every run covers every unit as its sources are now, but Terragrunt has many settings that leave some units out, and then its report and its list of
// units often agree that those don't exist. gruntled removes the settings it knows, and looks for units itself in case
// there are others.

// coverageSettings holds the Terragrunt variables that can change which units run, or replace their sources with other or
// older ones, without their TG_ or TERRAGRUNT_ prefix.
// Some are deprecated or hidden from Terragrunt's help. They were tested with Terragrunt 1.2.0.
var coverageSettings = []string{
	"ALL", "CONFIG", "DISCOVERY_BOUNDARY", "FILTER", "FILTERS_FILE", "FILTER_AFFECTED", "GRAPH", "GRAPH_ROOT", "NO_FILTERS_FILE",
	"NO_HIDDEN", "NO_STACK_GENERATE", "QUEUE_CONSTRUCT_AS", "QUEUE_EXCLUDES_FILE", "QUEUE_EXCLUDE_DIR", "QUEUE_EXCLUDE_EXTERNAL",
	"QUEUE_INCLUDE_DIR", "QUEUE_INCLUDE_EXTERNAL", "QUEUE_INCLUDE_UNITS_READING", "QUEUE_STRICT_INCLUDE", "UNITS_THAT_INCLUDE",
	"WORKING_DIR",
	"SOURCE", "SOURCE_MAP", "CAS_OFFLINE", "CAS_PROBE_TTL",
	// These exist only with the TERRAGRUNT_ prefix.
	"EXCLUDES_FILE", "EXCLUDE_DIR", "IGNORE_EXTERNAL_DEPENDENCIES", "INCLUDE_DIR", "INCLUDE_EXTERNAL_DEPENDENCIES",
	"MODULES_THAT_INCLUDE", "STRICT_INCLUDE",
}

// applySettings holds more variables like that, which are removed only for an apply. They make it use saved plans or mock
// values, ignore failed dependencies or the order, or delete state that couldn't be saved.
var applySettings = []string{
	"OUT_DIR", "JSON_OUT_DIR", "NO_DEPENDENCY_OUTPUTS", "QUEUE_IGNORE_ERRORS", "QUEUE_IGNORE_DAG_ORDER", "SOURCE_UPDATE",
	// These exist only with the TERRAGRUNT_ prefix.
	"IGNORE_DEPENDENCY_ERRORS", "IGNORE_DEPENDENCY_ORDER",
}

// withoutCoverageSettings returns an environment without coverageSettings, and without TF_DATA_DIR, which can make OpenTofu
// use modules that it installed in an earlier run.
func withoutCoverageSettings(environment []string) []string {
	return slices.DeleteFunc(withoutSettings(environment, coverageSettings), func(variable string) bool {
		return strings.HasPrefix(variable, "TF_DATA_DIR=")
	})
}

// withoutSettings returns an environment without the given Terragrunt settings, whichever prefix they have.
func withoutSettings(environment, settings []string) []string {
	return slices.DeleteFunc(slices.Clone(environment), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		setting, found := strings.CutPrefix(name, "TG_")
		if !found {
			setting, found = strings.CutPrefix(name, "TERRAGRUNT_")
		}
		return found && slices.Contains(settings, setting)
	})
}

// checkExcludesFile returns an error if dir has a file that leaves units out. Unlike a .terragrunt-filters file, it
// can't be turned off for terragrunt find.
func checkExcludesFile(dir string) error {
	const name = ".terragrunt-excludes"
	_, err := os.Lstat(filepath.Join(dir, name))
	if err == nil {
		return fmt.Errorf("%s can leave units out, but every run must cover all of them: delete it", name)
	}
	// Without the directory, Terragrunt fails anyway.
	return nil
}

// checkConfigName returns an error if Terragrunt is told to use another name for unit files. It would then run those units
// as well, but gruntled doesn't pass the setting on and doesn't look for them.
func checkConfigName(env []string) error {
	for _, name := range []string{"TG_CONFIG", "TERRAGRUNT_CONFIG"} {
		if value := getenv(env, name); value != "" && filepath.Base(value) != unitFile {
			return fmt.Errorf("%s names another file, but gruntled only runs units in %s files: unset it and rename the files", name, unitFile)
		}
	}
	return nil
}

// CheckSettings returns an error if a variable in env, which is used like in PlanAll, keeps every unit from being planned
// in full. The error is private.
func CheckSettings(env []string) error {
	_, err := checkPlanArguments(env, nil)
	return errors.Join(checkConfigName(env), err)
}

const (
	unitFile  = "terragrunt.hcl"
	stackFile = "terragrunt.stack.hcl"
	cacheDir  = ".terragrunt-cache"
	// Terragrunt puts this file in every directory that it generates for a stack, including their subdirectories.
	manifestFile = ".terragrunt-stack-manifest"
)

// CheckOutSubmodules says how to fix a missing submodule.
const CheckOutSubmodules = "run git submodule update --init --recursive"

// onDisk is what scanDisk found. All names are relative to the directory that Terragrunt runs in.
type onDisk struct {
	// units and stacks hold the directories that Terragrunt should find.
	units, stacks []string
	// problems says why units in a directory can't be run or can't be ruled out. The names are published, but the texts
	// are private. So a name must never be that of a file, or of a link to anything but a unit.
	problems map[string]string
}

func (d *onDisk) addProblem(name, problem string) {
	if d.problems[name] != "" {
		problem = d.problems[name] + "\n" + problem
	}
	d.problems[name] = problem
}

// scanDisk looks for units and stacks under dir. It skips the same directories as Terragrunt. missingSubmodules holds the
// absolute paths of submodules that aren't checked out. The error is safe to publish. log is private and has the details.
func scanDisk(ctx context.Context, dir string, missingSubmodules []string, log io.Writer) (onDisk, error) {
	found := onDisk{problems: make(map[string]string)}
	generated := make(map[string]bool)
	skipped := make(map[string]string)
	links := newLinkScanner(missingSubmodules)
	// WalkDir doesn't follow dir itself if it is a link.
	realDir, err := filepath.Abs(dir)
	if err == nil {
		realDir, err = filepath.EvalSymlinks(realDir)
	}
	if err == nil {
		err = filepath.WalkDir(realDir, func(path string, entry fs.DirEntry, err error) error {
			if err = errors.Join(err, ctx.Err()); err != nil {
				return err
			}
			name, err := filepath.Rel(realDir, path)
			if err != nil {
				return err
			}
			parent := filepath.Dir(name)
			switch {
			case ignoredDirectory(entry.Name()):
				if entry.IsDir() {
					return filepath.SkipDir
				}
			case entry.IsDir():
			case entry.Name() == unitFile:
				found.units = append(found.units, parent)
			case entry.Name() == stackFile:
				found.stacks = append(found.stacks, parent)
			case entry.Name() == manifestFile:
				generated[parent] = true
			case isConfigFile(entry.Name()):
				skipped[parent] = entry.Name()
			case entry.Type()&fs.ModeSymlink != 0:
				if problem, isUnit := links.check(ctx, path); isUnit {
					found.addProblem(name, fmt.Sprintf("%s is a link %s", name, problem))
				} else if problem != "" {
					found.addProblem(parent, fmt.Sprintf("%s is a link %s", name, problem))
				}
			}
			return nil
		})
	}
	if err != nil {
		fmt.Fprintln(log, err)
		return found, fmt.Errorf("can't read every directory in %s", dir)
	}
	for _, path := range missingSubmodules {
		name, err := filepath.Rel(realDir, path)
		if err != nil {
			return found, errors.New("can't compare the paths of submodules")
		}
		if filepath.IsLocal(name) && !containsIgnored(name) {
			found.addProblem(name, fmt.Sprintf("%s is a submodule that isn't checked out, so there may be units in it: %s.", name, CheckOutSubmodules))
		}
	}
	hasUnit := func(name string) bool {
		return slices.Contains(found.units, name) || slices.Contains(found.stacks, name)
	}
	for name, file := range skipped {
		// Terragrunt uses the right file if there is one, so the other doesn't matter.
		if !hasUnit(name) {
			found.addProblem(name, fmt.Sprintf("Terragrunt doesn't run %s: name it %s or %s, and write it in HCL.", file, unitFile, stackFile))
		}
	}
	for name := range generated {
		// Only no_validation in the stack file allows this.
		if !generated[filepath.Dir(name)] && skipped[name] == "" && !hasUnit(name) {
			found.addProblem(name, fmt.Sprintf("A stack generated this without a %s or %s, so Terragrunt doesn't run it: add one to its source.", unitFile, stackFile))
		}
	}
	for _, unit := range found.units {
		if slices.Contains(found.stacks, unit) {
			err = errors.Join(err, fmt.Errorf("%s contains both %s and %s: remove one of them", unit, unitFile, stackFile))
		}
	}
	return found, err
}

// ignoredDirectory reports whether Terragrunt never looks for units in directories with this name.
func ignoredDirectory(name string) bool {
	return name == ".git" || name == ".terraform" || name == cacheDir
}

// isConfigFile reports whether a file is meant to be a unit or a stack, even if Terragrunt skips it because it is JSON or
// because of upper case letters.
func isConfigFile(name string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), ".json")
	return name == unitFile || name == stackFile
}

// containsIgnored reports whether part of a path is an ignored directory.
func containsIgnored(path string) bool {
	return slices.ContainsFunc(strings.Split(path, "/"), ignoredDirectory)
}

// IsUnitFile reports whether Terragrunt looks for a unit or a stack in a file, whose path is relative to the working
// directory.
func IsUnitFile(path string) bool {
	name := filepath.Base(path)
	return (name == unitFile || name == stackFile) && !containsIgnored(path)
}
