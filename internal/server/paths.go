package server

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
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
		if problem := patternProblem(pattern); problem != "" {
			return nil, fmt.Errorf("GRUNTLED_INFRA_PATHS contains %q, but %s", pattern, problem)
		}
		if !slices.Contains(patterns, pattern) {
			patterns = append(patterns, pattern)
		}
	}
	return patterns, nil
}

// patternProblem returns why a pattern could never match, or nothing if it can.
func patternProblem(pattern string) string {
	switch {
	case pattern == "":
		return "every comma must be between two paths"
	case path.IsAbs(pattern):
		return "paths must be relative to the root of the repo"
	case pattern == ".":
		return "the whole repo is written as **"
	case path.Clean(pattern) != pattern:
		return fmt.Sprintf("this must be written as %q", path.Clean(pattern))
	case pattern == ".." || strings.HasPrefix(pattern, "../"):
		return "paths can't lead out of the repo"
	case strings.HasPrefix(pattern, "!") || strings.ContainsAny(pattern, "{}"):
		return "paths can't be left out with !, and alternatives in braces must be written as paths of their own"
	}
	for part := range strings.SplitSeq(pattern, "/") {
		if part != "**" && strings.Contains(part, "**") {
			return "** can only stand between slashes, such as in modules/**/*.tf"
		}
		// What follows a backslash stands for itself.
		plain := escaped.ReplaceAllString(part, "")
		if strings.HasSuffix(plain, `\`) {
			return `a backslash must stand before the character that it makes literal, which can't be a comma or a slash`
		}
		if _, err := path.Match(part, ""); err != nil {
			return "its square brackets are invalid. They can't contain a comma or a slash"
		}
		if strings.Contains(plain, "[!") {
			return "square brackets that leave out characters start with [^ and not [!"
		}
	}
	return ""
}

var escaped = regexp.MustCompile(`\\.`)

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

// longestPath is the longest path that is looked at. No system that gruntled runs on can check out a longer one, and looking at
// every directory on the way takes much longer for long paths.
const longestPath = 4096

// parent returns the directory that a clean, relative path is in. Unlike path.Dir, it doesn't read the whole path again.
func parent(file string) string {
	if end := strings.LastIndexByte(file, '/'); end >= 0 {
		return file[:end]
	}
	return "."
}

// changesInfrastructure reports whether changes can affect a plan. In doubt, or if ctx ends first, it returns true.
func changesInfrastructure(ctx context.Context, patterns []string, changes *git.Changes) bool {
	if changes.Incomplete {
		return true
	}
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
		if ctx.Err() != nil || len(link) > longestPath {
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
		joined := path.Join(parent(link), target)
		// Git knows nothing about files outside the repo, and .. after a link leads somewhere else than it seems. The target is
		// empty if git couldn't follow the link either.
		if target != path.Clean(target) || path.IsAbs(target) || joined == "." || len(joined) > longestPath || !filepath.IsLocal(joined) {
			return true
		}
		if linked.covers(joined) {
			continue
		}
		linked.add(joined)
		if linked.size > maxPathSet {
			return true
		}
		// The target can be a link, be behind one or contain some.
		for dir := joined; dir != "."; dir = parent(dir) {
			if _, isLink := changes.Links[dir]; isLink {
				follow(dir)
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
		if ctx.Err() != nil || len(file.Path) > longestPath || path.Base(file.Path) == ".gitattributes" || belongs(file.Path, file.Indirect) || linked.touches(file.Path) {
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
	// size is about how many bytes all of this needs.
	size int
}

// maxPathSet is how large a pathSet may get. A few links can lead through very many directories.
const maxPathSet = 64 << 20

func newPathSet() *pathSet { return &pathSet{paths: map[string]bool{}, parents: map[string]bool{}} }

func (s *pathSet) add(file string) {
	const entry = 64
	s.paths[file] = true
	s.size += len(file) + entry
	for dir := parent(file); dir != "." && !s.parents[dir]; dir = parent(dir) {
		s.parents[dir] = true
		s.size += entry
	}
}

// covers reports whether a path is in the set.
func (s *pathSet) covers(file string) bool {
	for ; file != "."; file = parent(file) {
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
		if len(real) > longestPath {
			return dir
		}
		link := real
		for link != "." && links[link] == "" {
			link = parent(link)
		}
		if link == "." {
			return real
		}
		real = path.Join(parent(link), links[link], strings.TrimPrefix(real, link))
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
