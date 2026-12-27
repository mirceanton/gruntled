package server

import (
	"context"
	"errors"
	"maps"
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
		if pattern == "" || pattern == "." || path.IsAbs(pattern) || path.Clean(pattern) != pattern || strings.HasPrefix(pattern, "../") {
			return nil, errors.New("GRUNTLED_INFRA_PATHS must be a list such as root.hcl,infrastructure/**, relative to the root of the repo")
		}
		if strings.HasPrefix(pattern, "!") || strings.ContainsAny(pattern, "{}") {
			return nil, errors.New("GRUNTLED_INFRA_PATHS can't leave out paths with ! or list alternatives in braces. Write each path on its own")
		}
		for part := range strings.SplitSeq(pattern, "/") {
			if part != "**" && strings.Contains(part, "**") {
				return nil, errors.New("GRUNTLED_INFRA_PATHS can use ** only between slashes, such as modules/**/*.tf")
			}
			if _, err := path.Match(part, ""); err != nil {
				return nil, errors.New("GRUNTLED_INFRA_PATHS has an invalid pattern. A range in square brackets can't contain a comma or a slash")
			}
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
// pattern for a directory covers everything in it, and a file in place of a directory on the way to a pattern can stand
// for everything behind it. Any directory can be on the way to what follows **, so there only links and submodules count,
// which indirect says that the file is.
func matches(pattern, file string, indirect bool) bool {
	parts := strings.Split(pattern, "/")
	// reached[n] says that the first n parts of the pattern can match what has been read of the file. ** can match nothing.
	reached := make([]bool, len(parts)+1)
	reach := func(n int) {
		reached[n] = true
		for ; n < len(parts) && parts[n] == "**"; n++ {
			reached[n+1] = true
		}
	}
	reach(0)
	read := 0
	for name := range strings.SplitSeq(file, "/") {
		if reached[len(parts)] {
			return true
		}
		before := reached
		reached = make([]bool, len(parts)+1)
		for n, part := range parts {
			if !before[n] {
				continue
			}
			if part == "**" {
				reach(n)
			} else if matched, err := path.Match(part, name); matched || err != nil {
				reach(n + 1)
			}
		}
		read++
	}
	if reached[len(parts)] || indirect && slices.Contains(reached, true) {
		return true
	}
	return read < len(parts) && reached[read] && !slices.Contains(parts[:read], "**")
}

// changesInfrastructure reports whether changes can affect a plan. In doubt, or if ctx ends first, it returns true.
func changesInfrastructure(ctx context.Context, patterns []string, changes *git.Changes) bool {
	belongs := func(file string, indirect bool) bool {
		return slices.ContainsFunc(patterns, func(pattern string) bool { return matches(pattern, file, indirect) })
	}
	links := slices.Sorted(maps.Keys(changes.Links))
	// What infrastructure files link to is read with them, wherever it is. It can have links of its own. The pull request
	// controls how many there are, so each one is followed only once.
	linked := newPathSet()
	followed := make(map[string]bool)
	var waiting []string
	follow := func(link string) {
		if !followed[link] {
			followed[link] = true
			waiting = append(waiting, link)
		}
	}
	for _, link := range links {
		if ctx.Err() != nil {
			return true
		}
		if belongs(link, true) {
			follow(link)
		}
	}
	for len(waiting) > 0 {
		if ctx.Err() != nil {
			return true
		}
		link := waiting[len(waiting)-1]
		waiting = waiting[:len(waiting)-1]
		target := changes.Links[link]
		joined := path.Join(path.Dir(link), target)
		// Git knows nothing about files outside the repo, and .. after a link leads somewhere else than it seems.
		if target != path.Clean(target) || path.IsAbs(target) || joined == "." || !filepath.IsLocal(joined) {
			return true
		}
		if linked.covers(joined) {
			continue
		}
		linked.add(joined)
		// The target can be a link, be behind one or contain some.
		for parent := joined; parent != "."; parent = path.Dir(parent) {
			if _, isLink := changes.Links[parent]; isLink {
				follow(parent)
			}
		}
		first, _ := slices.BinarySearch(links, joined+"/")
		for _, inside := range links[first:] {
			if !strings.HasPrefix(inside, joined+"/") {
				break
			}
			follow(inside)
		}
	}
	for _, file := range changes.Files {
		// Attributes can change the content of any other file when it is checked out.
		if ctx.Err() != nil || path.Base(file.Path) == ".gitattributes" || belongs(file.Path, file.Indirect) || linked.touches(file.Path) {
			return true
		}
	}
	return false
}

// pathSet holds files and directories. A directory stands for everything in it.
type pathSet struct {
	paths map[string]bool
	// parents holds every directory that contains one of the paths.
	parents map[string]bool
}

func newPathSet() *pathSet { return &pathSet{map[string]bool{}, map[string]bool{}} }

func (s *pathSet) add(file string) {
	s.paths[file] = true
	for parent := path.Dir(file); parent != "." && !s.parents[parent]; parent = path.Dir(parent) {
		s.parents[parent] = true
	}
}

// covers reports whether a path is in the set.
func (s *pathSet) covers(file string) bool {
	for ; file != "."; file = path.Dir(file) {
		if s.paths[file] {
			return true
		}
	}
	return false
}

// touches reports whether a path is in the set, or is a file in place of a directory that contains something in it.
func (s *pathSet) touches(file string) bool { return s.parents[file] || s.covers(file) }

// realDir returns where a directory of the merged commit is once its links are followed. If that can't be told, it returns
// the directory itself.
func realDir(dir string, links map[string]string) string {
	real := dir
	for range 40 {
		link := real
		for link != "." && links[link] == "" {
			link = path.Dir(link)
		}
		if link == "." {
			return real
		}
		real = path.Join(path.Dir(link), links[link], strings.TrimPrefix(real, link))
	}
	return dir
}

// removedUnits returns the names of the units and stacks whose files are deleted.
func removedUnits(workingDir string, changes *git.Changes) []string {
	dir := realDir(filepath.ToSlash(workingDir), changes.Links)
	var removed []string
	for _, file := range changes.Files {
		name, inside := strings.CutPrefix(file.Path, dir+"/")
		if !inside || !file.Deleted || !terragrunt.IsUnitFile(name) {
			continue
		}
		unit := path.Dir(name)
		if unit == "." {
			// That is what Terragrunt's report calls it.
			unit = path.Base(dir)
		}
		removed = append(removed, unit)
	}
	return removed
}
