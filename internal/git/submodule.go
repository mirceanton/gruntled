package git

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// ErrSubmodules means that git couldn't tell which submodules are checked out.
var ErrSubmodules = errors.New("can't tell whether all submodules are checked out")

// submodulesError keeps what git printed, which can name files, out of the error and writes it to log.
func submodulesError(err error, log io.Writer) error {
	fmt.Fprintln(log, err)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return fmt.Errorf("%w: git: %w", ErrSubmodules, exit)
	}
	return fmt.Errorf("%w: git can't be run", ErrSubmodules)
}

// MissingSubmodules returns the absolute path of every submodule that isn't checked out, in the whole repo that dir is in
// and its submodules. If that repo is a submodule itself, it starts from the outermost one. The part of dir that is in a
// missing submodule doesn't need to exist, and inside reports whether there is one. Without a repo it returns nothing.
//
// The error is safe to publish. It is an ErrSubmodules if git failed. log is private and has the details.
func MissingSubmodules(ctx context.Context, dir string, log io.Writer) (missing []string, inside bool, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, false, err
	}
	rest := ""
	for {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			dir = real
			break
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
			return nil, false, errors.New("can't look for submodules: the working directory can't be read")
		}
		dir, rest = filepath.Dir(dir), filepath.Join(filepath.Base(dir), rest)
	}
	root := ""
	for next := dir; next != ""; {
		root, err = run(ctx, next, "rev-parse", "--show-toplevel")
		if err != nil {
			return nil, false, unlessSubmodules(next, err, log)
		}
		if next, err = run(ctx, root, "rev-parse", "--show-superproject-working-tree"); err != nil {
			return nil, false, submodulesError(err, log)
		}
	}
	missing, err = missingSubmodules(ctx, root, log)
	inside = slices.ContainsFunc(missing, func(path string) bool {
		return strings.HasPrefix(filepath.Join(dir, rest)+"/", path+"/")
	})
	return missing, inside, err
}

// unlessSubmodules returns nothing if git failed because dir isn't in a repo, or if it can't read the repo but that has
// no submodules. That happens when only a worktree is mounted into a container.
func unlessSubmodules(dir string, err error, log io.Writer) error {
	for ; ; dir = filepath.Dir(dir) {
		if _, statErr := os.Lstat(filepath.Join(dir, ".gitmodules")); statErr == nil {
			return submodulesError(err, log)
		}
		if _, statErr := os.Lstat(filepath.Join(dir, ".git")); statErr == nil || filepath.Dir(dir) == dir {
			return nil
		}
	}
}

func missingSubmodules(ctx context.Context, root string, log io.Writer) ([]string, error) {
	files, err := run(ctx, root, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, submodulesError(err, log)
	}
	var missing []string
	for file := range strings.SplitSeq(files, "\x00") {
		// Each is "<mode> <hash> <stage>\t<path>".
		path, found := strings.CutPrefix(file, "160000 ")
		if !found {
			continue
		}
		_, path, _ = strings.Cut(path, "\t")
		path = filepath.Join(root, path)
		if !checkedOut(path) {
			missing = append(missing, path)
			continue
		}
		nested, err := missingSubmodules(ctx, path, log)
		if err != nil {
			return nil, err
		}
		missing = append(missing, nested...)
	}
	return missing, nil
}

// checkedOut reports whether a submodule has its own repo and at least one file.
func checkedOut(path string) bool {
	if _, err := os.Lstat(filepath.Join(path, ".git")); err != nil {
		return false
	}
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) > 1
}
