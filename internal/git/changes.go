package git

import (
	"context"
	"errors"
	"strconv"
	"strings"
)

// Changes is what differs between two commits, such as a branch and the same branch after a merge.
type Changes struct {
	Files []ChangedFile
	// Links holds the target of each symbolic link in the later commit, whether it changed or not. The target is empty if
	// the link can't be followed.
	Links map[string]string
	// Incomplete means that there were too many files to look at, so the others can lack anything.
	Incomplete bool
}

// ChangedFile is a file, link or submodule that was added, changed or deleted. A renamed one counts as two.
type ChangedFile struct {
	Path    string
	Deleted bool
	// Indirect means that it is or was a link or a submodule, so it can stand for a whole directory.
	Indirect bool
}

// maxTarget is the longest target of a link that is read. No system that gruntled runs on can follow a longer one.
const maxTarget = 4096

// CompareMerged compares a branch of the bare repo in dir with the same branch after merging commit. The commit's own
// changes aren't enough, because a merge can move them to files that the branch has renamed.
func CompareMerged(ctx context.Context, dir, branch, commit string) (*Changes, error) {
	branch = "refs/heads/" + branch
	// Merging and comparing need memory for every file, so look first whether there are too many.
	if err := countFiles(ctx, dir, commit); err != nil {
		return unlessTooMuch(&Changes{}, err)
	}
	tree, err := mergeTree(ctx, dir, branch, commit)
	if err != nil {
		return nil, err
	}
	return compareTrees(ctx, dir, branch, tree)
}

// Compare compares two commits of the bare repo in dir.
func Compare(ctx context.Context, dir, from, to string) (*Changes, error) {
	if err := countFiles(ctx, dir, to); err != nil {
		return unlessTooMuch(&Changes{}, err)
	}
	return compareTrees(ctx, dir, from, to)
}

func compareTrees(ctx context.Context, dir, from, to string) (*Changes, error) {
	changes := &Changes{}
	var err error
	if changes.Links, err = links(ctx, dir, to); err != nil {
		if changes, err = unlessTooMuch(changes, err); err != nil {
			return nil, err
		}
	}
	// Each file is ":<old mode> <new mode> <old hash> <new hash> <status>" and a path. The repo's .gitmodules must not hide a submodule that changed.
	cmd := command(ctx, dir, "diff-tree", "-r", "-z", "--no-renames", "--raw", "--ignore-submodules=none", from, to)
	var about []string
	err = eachRecord(cmd, outputLimit, func(record string) error {
		if about == nil {
			about = strings.Fields(strings.TrimPrefix(record, ":"))
			if len(about) != 5 {
				return errors.New("git diff-tree: unrecognised output")
			}
			return nil
		}
		indirect := func(mode string) bool { return mode == "120000" || mode == "160000" }
		changes.Files = append(changes.Files, ChangedFile{
			Path: record, Deleted: about[4] == "D", Indirect: indirect(about[0]) || indirect(about[1]),
		})
		about = nil
		return nil
	})
	if err == nil && about != nil {
		err = errors.New("git diff-tree: unrecognised output")
	}
	if err != nil {
		return unlessTooMuch(changes, err)
	}
	return changes, nil
}

// unlessTooMuch returns incomplete changes if that is because the commit has too many files, and err after anything else.
func unlessTooMuch(changes *Changes, err error) (*Changes, error) {
	if !errors.Is(err, errTooMuch) {
		return nil, err
	}
	changes.Incomplete = true
	return changes, nil
}

func countFiles(ctx context.Context, dir, tree string) error {
	return eachRecord(command(ctx, dir, "ls-tree", "-r", "-z", tree), outputLimit, func(string) error { return nil })
}

func links(ctx context.Context, dir, tree string) (map[string]string, error) {
	// Many links can have the same target.
	paths := make(map[string]string)
	var hashes []string
	known := make(map[string]bool)
	err := eachRecord(command(ctx, dir, "ls-tree", "-r", "-z", tree), outputLimit, func(file string) error {
		// Each is "<mode> <type> <hash>", a tab and the name.
		attributes, path, _ := strings.Cut(file, "\t")
		if hash, found := strings.CutPrefix(attributes, "120000 blob "); found {
			paths[path] = hash
			if !known[hash] {
				known[hash] = true
				hashes = append(hashes, hash)
			}
		}
		return nil
	})
	if err != nil || len(paths) == 0 {
		return nil, err
	}
	targets, err := readTargets(ctx, dir, hashes)
	if err != nil {
		return nil, err
	}
	for path, hash := range paths {
		paths[path] = targets[hash]
	}
	return paths, nil
}

// readTargets returns the targets with these hashes. One that can't be followed is left out, because it is too long, or
// because it contains a NUL, where git cuts it off in a checkout.
func readTargets(ctx context.Context, dir string, hashes []string) (map[string]string, error) {
	const unrecognised = "git cat-file: unrecognised output"
	objects := func(option string, hashes []string) (string, error) {
		cmd := command(ctx, dir, "cat-file", option)
		// The last one doesn't exist, so the output ends with a message instead of a target that could end in a space.
		cmd.Stdin = strings.NewReader(strings.Join(hashes, "\n") + "\n" + strings.Repeat("0", 40) + "\n")
		return output(cmd)
	}
	// Each header is "<hash> blob <size>" and a line end.
	header := func(text, hash string) (size int, rest string, err error) {
		line, rest, _ := strings.Cut(text, "\n")
		length, found := strings.CutPrefix(line, hash+" blob ")
		size, err = strconv.Atoi(length)
		if !found || err != nil || size < 0 {
			return 0, "", errors.New(unrecognised)
		}
		return size, rest, nil
	}
	text, err := objects("--batch-check", hashes)
	if err != nil {
		return nil, err
	}
	var short []string
	total := 0
	for _, hash := range hashes {
		var size int
		if size, text, err = header(text, hash); err != nil {
			return nil, err
		}
		if size <= maxTarget {
			short = append(short, hash)
			total += size
		}
	}
	if total > outputLimit {
		return nil, errTooMuch
	}
	if len(short) == 0 {
		return nil, nil
	}
	if text, err = objects("--batch", short); err != nil {
		return nil, err
	}
	targets := make(map[string]string, len(short))
	for _, hash := range short {
		var size int
		if size, text, err = header(text, hash); err != nil {
			return nil, err
		}
		// A line end follows the target.
		if size >= len(text) {
			return nil, errors.New(unrecognised)
		}
		if target := text[:size]; !strings.Contains(target, "\x00") {
			targets[hash] = target
		}
		text = text[size+1:]
	}
	return targets, nil
}
