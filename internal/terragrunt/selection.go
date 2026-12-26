package terragrunt

import (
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

// unitsOnDisk returns the names of the units under dir. It skips the same directories as Terragrunt, and doesn't follow
// links to directories either.
func unitsOnDisk(dir string) ([]string, error) {
	var units []string
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir():
			if slices.Contains([]string{".git", ".terraform", ".terragrunt-cache"}, entry.Name()) {
				return filepath.SkipDir
			}
		case entry.Name() == "terragrunt.hcl":
			unit, err := filepath.Rel(dir, filepath.Dir(path))
			if err != nil {
				return err
			}
			units = append(units, unit)
		}
		return nil
	})
	return units, err
}
