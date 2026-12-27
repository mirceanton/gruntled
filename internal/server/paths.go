package server

import (
	"errors"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// parseInfraPaths returns the patterns in GRUNTLED_INFRA_PATHS, and one for the working directory, which always counts.
func parseInfraPaths(value, workingDir string) ([]string, error) {
	patterns := []string{literal(filepath.ToSlash(workingDir)) + "/**"}
	for pattern := range strings.SplitSeq(value, ",") {
		pattern = strings.TrimSpace(pattern)
		_, err := path.Match(pattern, "")
		if err != nil || pattern == "" || pattern == "." || path.IsAbs(pattern) || path.Clean(pattern) != pattern || strings.HasPrefix(pattern, "../") {
			return nil, errors.New("GRUNTLED_INFRA_PATHS must be a list such as root.hcl,infrastructure/**, relative to the root of the repo")
		}
		if !slices.Contains(patterns, pattern) {
			patterns = append(patterns, pattern)
		}
	}
	return patterns, nil
}

// literal returns a pattern that matches only this path.
func literal(file string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(file)
}

// matches reports whether a file belongs to a pattern. ** stands for any number of directories. In doubt it does: a
// pattern for a directory covers everything in it, and a file in place of a directory on the way to a pattern, such as a
// link, can stand for everything behind it.
func matches(pattern, file string) bool {
	return matchParts(strings.Split(pattern, "/"), strings.Split(file, "/"), true)
}

func matchParts(pattern, file []string, onTheWay bool) bool {
	switch {
	case len(pattern) == 0:
		return true
	case pattern[0] == "**":
		// Any file could be on the way to what follows.
		for skipped := range len(file) + 1 {
			if matchParts(pattern[1:], file[skipped:], false) {
				return true
			}
		}
		return false
	case len(file) == 0:
		return onTheWay
	}
	// The patterns were checked before.
	matched, _ := path.Match(pattern[0], file[0])
	return matched && matchParts(pattern[1:], file[1:], onTheWay)
}

// changesInfrastructure reports whether changes can affect a plan. In doubt it returns true.
func changesInfrastructure(patterns []string, changes *git.Changes) bool {
	patterns = slices.Clone(patterns)
	belongs := func(file string) bool {
		return slices.ContainsFunc(patterns, func(pattern string) bool { return matches(pattern, file) })
	}
	// What infrastructure files link to is read with them, wherever it is. It can have links of its own.
	followed := make(map[string]bool)
	for found := true; found; {
		found = false
		for link, target := range changes.Links {
			if followed[link] || !belongs(link) {
				continue
			}
			joined := path.Join(path.Dir(link), target)
			// Git knows nothing about files outside the repo, and .. after a link leads somewhere else than it seems.
			if target != path.Clean(target) || path.IsAbs(target) || joined == "." || !filepath.IsLocal(joined) {
				return true
			}
			patterns = append(patterns, literal(joined))
			followed[link], found = true, true
		}
	}
	return slices.ContainsFunc(changes.Files, func(file git.ChangedFile) bool {
		// Attributes can change the content of any other file when it is checked out.
		return path.Base(file.Path) == ".gitattributes" || belongs(file.Path)
	})
}

// removedUnits returns the names of the units and stacks whose files are deleted.
func removedUnits(workingDir string, changes *git.Changes) []string {
	var removed []string
	for _, file := range changes.Files {
		name, inside := strings.CutPrefix(file.Path, filepath.ToSlash(workingDir)+"/")
		if !inside || !file.Deleted || !terragrunt.IsUnitFile(name) {
			continue
		}
		unit := path.Dir(name)
		if unit == "." {
			// That is what Terragrunt's report calls it.
			unit = path.Base(filepath.ToSlash(workingDir))
		}
		removed = append(removed, unit)
	}
	return removed
}
