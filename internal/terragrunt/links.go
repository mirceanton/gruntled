package terragrunt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// linkedEntriesLimit is how many files and directories to look at behind one link, which can lead to a whole disk.
var linkedEntriesLimit = 100_000

var (
	errUnitsBehindLink  = errors.New("units or stacks")
	errTooManyEntries   = errors.New("too many files")
	errMissingSubmodule = errors.New("a submodule that isn't checked out")
)

// linkScanner looks for units and stacks behind links. Many links can lead to the same directories, so it reads each one
// only once.
type linkScanner struct {
	missingSubmodules []string
	directories       map[string]*linkedDirectory
	// results holds what is wrong with each directory that a link led to directly.
	results map[string]error
}

// linkedDirectory is what is directly in one directory.
type linkedDirectory struct {
	entries       int
	hasConfigFile bool
	// next holds the directories in this one and those that its links lead to. All are absolute and without links.
	next []string
	err  error
}

func newLinkScanner(missingSubmodules []string) *linkScanner {
	return &linkScanner{missingSubmodules, make(map[string]*linkedDirectory), make(map[string]error)}
}

// check returns what is wrong with a link, or nothing if no unit or stack can be behind it. Terragrunt doesn't follow
// links to directories. isUnit reports whether the link leads to a unit or a stack itself, so its name is that of a unit.
func (s *linkScanner) check(ctx context.Context, link string) (problem string, isUnit bool) {
	target, err := linkedPath(link)
	if err == nil {
		if target == "" {
			return "", false
		}
		known := false
		if err, known = s.results[target]; !known {
			err = s.search(ctx, target)
			s.results[target] = err
		}
	}
	switch {
	case err == nil:
		return "", false
	case errors.Is(err, errUnitsBehindLink):
		return "to a directory with units or stacks, which Terragrunt doesn't run. Replace the link with the directory itself.",
			s.read(target).hasConfigFile
	case errors.Is(err, errTooManyEntries):
		return "to a directory with too many files to look for units in. Link to a smaller one, or remove the link.", false
	case errors.Is(err, errMissingSubmodule):
		return "to a submodule that isn't checked out, or to a directory with one, so there may be units behind it: " + CheckOutSubmodules + ".", false
	default:
		return fmt.Sprintf("that can't be followed, so there may be units behind it. Fix it or remove it: %v", err), false
	}
}

// linkedPath returns the directory that a link leads to, or nothing if it leads to a file.
func linkedPath(link string) (string, error) {
	target, err := filepath.EvalSymlinks(link)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(target)
	if err != nil || !info.IsDir() {
		return "", err
	}
	return target, nil
}

// search looks for units and stacks in a directory, at any depth and behind any other link.
func (s *linkScanner) search(ctx context.Context, start string) error {
	for _, submodule := range s.missingSubmodules {
		if strings.HasPrefix(start+"/", submodule+"/") {
			return errMissingSubmodule
		}
	}
	visited := map[string]bool{start: true}
	remaining := linkedEntriesLimit
	for queue := []string{start}; len(queue) > 0; queue = queue[1:] {
		if err := ctx.Err(); err != nil {
			return err
		}
		directory := s.read(queue[0])
		if directory.hasConfigFile {
			return errUnitsBehindLink
		}
		if directory.err != nil {
			return directory.err
		}
		if remaining -= directory.entries; remaining < 0 {
			return errTooManyEntries
		}
		for _, next := range directory.next {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}
	return nil
}

func (s *linkScanner) read(path string) *linkedDirectory {
	if directory := s.directories[path]; directory != nil {
		return directory
	}
	directory := &linkedDirectory{}
	s.directories[path] = directory
	entries, err := os.ReadDir(path)
	directory.entries, directory.err = len(entries), err
	for _, entry := range entries {
		if !entry.IsDir() && isConfigFile(entry.Name()) {
			directory.hasConfigFile = true
			return directory
		}
	}
	for _, submodule := range s.missingSubmodules {
		// Not every directory on the way to a missing submodule has to exist.
		if rest, below := strings.CutPrefix(submodule, path+"/"); below && !containsIgnored(rest) {
			directory.err = errors.Join(directory.err, errMissingSubmodule)
		}
	}
	for _, entry := range entries {
		child := filepath.Join(path, entry.Name())
		switch {
		case ignoredDirectory(entry.Name()):
		case entry.IsDir():
			directory.next = append(directory.next, child)
		case entry.Type()&fs.ModeSymlink != 0:
			target, err := linkedPath(child)
			directory.err = errors.Join(directory.err, err)
			if target != "" {
				directory.next = append(directory.next, target)
			}
		}
	}
	return directory
}
