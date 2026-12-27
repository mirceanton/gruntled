package git

import (
	"context"
	"errors"
	"strconv"
	"strings"
)

// Changes is what merging a commit would change in a branch.
type Changes struct {
	Files []ChangedFile
	// Links holds the target of each symbolic link in the merged commit, whether it changed or not.
	Links map[string]string
}

// ChangedFile is a file, link or submodule that a merge adds, changes or deletes. A renamed one counts as two.
type ChangedFile struct {
	Path    string
	Deleted bool
	// Indirect means that it is or was a link or a submodule, so it can stand for a whole directory.
	Indirect bool
}

// CompareMerged compares a branch of the bare repo in dir with the same branch after merging commit. The commit's own
// changes aren't enough, because a merge can move them to files that the branch has renamed.
func CompareMerged(ctx context.Context, dir, branch, commit string) (*Changes, error) {
	branch = "refs/heads/" + branch
	tree, err := mergeTree(ctx, dir, branch, commit)
	if err != nil {
		return nil, err
	}
	// Each file is ":<old mode> <new mode> <old hash> <new hash> <status>" and a path. The repo's .gitmodules must not hide a submodule that changed.
	text, err := run(ctx, dir, "diff-tree", "-r", "-z", "--no-renames", "--raw", "--ignore-submodules=none", branch, tree)
	if err != nil {
		return nil, err
	}
	fields := strings.Split(strings.TrimSuffix(text, "\x00"), "\x00")
	if text == "" {
		fields = nil
	}
	if len(fields)%2 != 0 {
		return nil, errors.New("git diff-tree: unrecognised output")
	}
	changes := &Changes{}
	for i := 0; i < len(fields); i += 2 {
		about := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(about) != 5 {
			return nil, errors.New("git diff-tree: unrecognised output")
		}
		indirect := func(mode string) bool { return mode == "120000" || mode == "160000" }
		changes.Files = append(changes.Files, ChangedFile{
			Path: fields[i+1], Deleted: about[4] == "D", Indirect: indirect(about[0]) || indirect(about[1]),
		})
	}
	changes.Links, err = links(ctx, dir, tree)
	return changes, err
}

func links(ctx context.Context, dir, tree string) (map[string]string, error) {
	files, err := run(ctx, dir, "ls-tree", "-r", "-z", tree)
	if err != nil {
		return nil, err
	}
	var paths, hashes []string
	for file := range strings.SplitSeq(files, "\x00") {
		// Each is "<mode> <type> <hash>", a tab and the name.
		attributes, path, _ := strings.Cut(file, "\t")
		if hash, found := strings.CutPrefix(attributes, "120000 blob "); found {
			paths, hashes = append(paths, path), append(hashes, hash)
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	cmd := command(ctx, dir, "cat-file", "--batch")
	// The last one doesn't exist, so the output ends with a message instead of a target that could end in a space.
	cmd.Stdin = strings.NewReader(strings.Join(hashes, "\n") + "\n" + strings.Repeat("0", 40) + "\n")
	text, err := output(cmd)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]string, len(paths))
	for i, path := range paths {
		// Each is "<hash> blob <size>", a line end, the target and another line end.
		header, rest, _ := strings.Cut(text, "\n")
		length, found := strings.CutPrefix(header, hashes[i]+" blob ")
		size, err := strconv.Atoi(length)
		if !found || err != nil || size < 0 || size >= len(rest) {
			return nil, errors.New("git cat-file: unrecognised output")
		}
		targets[path], text = rest[:size], rest[size+1:]
	}
	return targets, nil
}
