package terragrunt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Every run covers every unit, but Terragrunt has many settings that leave some out, and then its report and its list of
// units often agree that those don't exist. gruntled removes the settings it knows, and looks for units itself in case
// there are others.

// unitSelection holds the Terragrunt variables that can change which units run, without their TG_ or TERRAGRUNT_ prefix.
// Some are deprecated or hidden from Terragrunt's help. They were tested with Terragrunt 1.2.0.
var unitSelection = []string{
	"ALL", "CONFIG", "DISCOVERY_BOUNDARY", "FILTER", "FILTERS_FILE", "FILTER_AFFECTED", "GRAPH", "GRAPH_ROOT", "NO_FILTERS_FILE",
	"NO_HIDDEN", "NO_STACK_GENERATE", "QUEUE_CONSTRUCT_AS", "QUEUE_EXCLUDES_FILE", "QUEUE_EXCLUDE_DIR", "QUEUE_EXCLUDE_EXTERNAL",
	"QUEUE_INCLUDE_DIR", "QUEUE_INCLUDE_EXTERNAL", "QUEUE_INCLUDE_UNITS_READING", "QUEUE_STRICT_INCLUDE", "UNITS_THAT_INCLUDE",
	"WORKING_DIR",
	// These exist only with the TERRAGRUNT_ prefix.
	"EXCLUDES_FILE", "EXCLUDE_DIR", "IGNORE_EXTERNAL_DEPENDENCIES", "INCLUDE_DIR", "INCLUDE_EXTERNAL_DEPENDENCIES",
	"MODULES_THAT_INCLUDE", "STRICT_INCLUDE",
}

// withoutUnitSelection returns an environment without the variables that can change which units run.
func withoutUnitSelection(environment []string) []string {
	return slices.DeleteFunc(slices.Clone(environment), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		setting, found := strings.CutPrefix(name, "TG_")
		if !found {
			setting, found = strings.CutPrefix(name, "TERRAGRUNT_")
		}
		return found && slices.Contains(unitSelection, setting)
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
func checkConfigName() error {
	for _, name := range []string{"TG_CONFIG", "TERRAGRUNT_CONFIG"} {
		if value := os.Getenv(name); value != "" && filepath.Base(value) != unitFile {
			return fmt.Errorf("%s names another file, but gruntled only runs units in %s files: unset it and rename the files", name, unitFile)
		}
	}
	return nil
}

const (
	unitFile  = "terragrunt.hcl"
	stackFile = "terragrunt.stack.hcl"
	// Terragrunt puts this file in every directory that it generates for a stack, including their subdirectories.
	manifestFile = ".terragrunt-stack-manifest"
)

// disk is what scanDisk found. All names are relative to the directory that Terragrunt runs in.
type disk struct {
	// units and stacks hold the directories that Terragrunt should find.
	units, stacks []string
	// problems says why units in a directory, or behind a link, can't be run or can't be ruled out.
	problems map[string]string
}

// scanDisk looks for units and stacks under dir. It skips the same directories as Terragrunt.
func scanDisk(ctx context.Context, dir string) (disk, error) {
	found := disk{problems: make(map[string]string)}
	generated := make(map[string]bool)
	// WalkDir doesn't follow dir itself if it is a link.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return found, err
	}
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return err
		}
		name, err := filepath.Rel(dir, path)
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
			found.problems[parent] = fmt.Sprintf("Terragrunt doesn't run %s: name it %s or %s, and write it in HCL.", entry.Name(), unitFile, stackFile)
		case entry.Type()&fs.ModeSymlink != 0:
			if problem := checkLink(ctx, path); problem != "" {
				found.problems[name] = fmt.Sprintf("%s is a link %s", name, problem)
			}
		}
		return nil
	})
	for name := range generated {
		// Only no_validation in the stack file allows this.
		if !generated[filepath.Dir(name)] && found.problems[name] == "" && !slices.Contains(found.units, name) && !slices.Contains(found.stacks, name) {
			found.problems[name] = fmt.Sprintf("A stack generated this without a %s or %s, so Terragrunt doesn't run it: add one to its source.", unitFile, stackFile)
		}
	}
	for _, unit := range found.units {
		if slices.Contains(found.stacks, unit) {
			err = errors.Join(err, fmt.Errorf("%s contains both %s and %s: remove one of them", unit, unitFile, stackFile))
		}
		if !slices.Contains(found.stacks, unit) {
			// Terragrunt uses the right file, so the other one doesn't matter.
			delete(found.problems, unit)
		}
	}
	return found, err
}

// ignoredDirectory reports whether Terragrunt never looks for units in directories with this name.
func ignoredDirectory(name string) bool {
	return name == ".git" || name == ".terraform" || name == ".terragrunt-cache"
}

// isConfigFile reports whether a file is meant to be a unit or a stack, even if Terragrunt skips it because it is JSON or
// because of upper case letters.
func isConfigFile(name string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), ".json")
	return name == unitFile || name == stackFile
}

// linkedEntriesLimit is how many files and directories to look at behind one link, which can lead to a whole disk.
var linkedEntriesLimit = 100_000

var errTooManyEntries = errors.New("too many files")

// checkLink returns what is wrong with a link, or nothing if no unit or stack can be behind it. Terragrunt doesn't follow
// links to directories.
func checkLink(ctx context.Context, path string) string {
	remaining := linkedEntriesLimit
	found, err := hasConfigFile(ctx, path, make(map[string]bool), &remaining)
	switch {
	case errors.Is(err, errTooManyEntries):
		return "to a directory with too many files to look for units in. Link to a smaller one, or remove the link."
	case err != nil:
		return fmt.Sprintf("that can't be followed, so there may be units behind it. Fix it or remove it: %v", err)
	case found:
		return "to a directory with units or stacks, which Terragrunt doesn't run. Replace the link with the directory itself."
	}
	return ""
}

// hasConfigFile reports whether a unit or a stack is in the directory that path leads to, at any depth and behind any
// other link. It is false for a file. visited holds the directories that were looked at already.
func hasConfigFile(ctx context.Context, path string, visited map[string]bool, remaining *int) (bool, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() || visited[path] {
		return false, err
	}
	visited[path] = true
	entries, err := os.ReadDir(path)
	if err != nil {
		return false, err
	}
	if *remaining -= len(entries); *remaining < 0 {
		return false, errTooManyEntries
	}
	for _, entry := range entries {
		if !entry.IsDir() && isConfigFile(entry.Name()) {
			return true, nil
		}
	}
	for _, entry := range entries {
		if ignoredDirectory(entry.Name()) || !entry.IsDir() && entry.Type()&fs.ModeSymlink == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if found, err := hasConfigFile(ctx, filepath.Join(path, entry.Name()), visited, remaining); found || err != nil {
			return found, err
		}
	}
	return false, nil
}
