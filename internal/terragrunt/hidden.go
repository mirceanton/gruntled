package terragrunt

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// What Terragrunt runs besides OpenTofu can apply something without the stand-in, for example in a script or with an absolute path. So
// it has to be known before the first such command can run. Asking Terragrunt would run some of them already. Instead, this searches
// the text of every file for the words that a configuration needs for that, because any file can be included under any name.
var (
	runsCommands = regexp.MustCompile(`before_hook|after_hook|error_hook|run_cmd`)
	// escapedLetter is a way to write such a word in JSON that nobody has a reason to use.
	escapedLetter = regexp.MustCompile(`\\u00(5[fF]|[67])`)
	stackSource   = regexp.MustCompile(`(?m)\bsource[ \t]*=[ \t]*(.*)$`)
	// localSource starts one that is in the same repo, so its files are searched too.
	localSource = regexp.MustCompile(`^"(\.{1,2}/|\$\{(get_repo_root|get_terragrunt_dir|get_parent_terragrunt_dir)\(\)\}/)`)
)

// longestWord is as long as the longest match of runsCommands and escapedLetter.
const longestWord = 11

// HidesChanges reports whether Terragrunt may run something in a checkout that gruntled can't see, such as a hook. If it returns an
// error, nobody knows.
func HidesChanges(checkout string) (bool, error) {
	root, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return true, err
	}
	hides := false
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.Name() == ".git":
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		case entry.IsDir():
			return nil
		case entry.Type()&fs.ModeSymlink != 0:
			target, err := filepath.EvalSymlinks(path)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			// What it leads to in the checkout is searched anyway.
			hides = hides || !within(root, target)
		case !entry.Type().IsRegular():
			hides = true
		case strings.EqualFold(filepath.Ext(path), ".md"):
			// Documentation mentions hooks without having any.
			return nil
		default:
			found, err := hidesChanges(path)
			if err != nil {
				return err
			}
			hides = hides || found
		}
		if hides {
			return fs.SkipAll
		}
		return nil
	})
	return hides || err != nil, err
}

func hidesChanges(path string) (bool, error) {
	if filepath.Base(path) == "terragrunt.stack.hcl" {
		text, err := os.ReadFile(path)
		if err != nil {
			return true, err
		}
		for _, source := range stackSource.FindAllSubmatch(text, -1) {
			// Terragrunt downloads the unit during the run, or nobody knows where it is.
			if !localSource.Match(source[1]) {
				return true, nil
			}
		}
	}
	file, err := os.Open(path)
	if err != nil {
		return true, err
	}
	defer func() { _ = file.Close() }()
	json := strings.EqualFold(filepath.Ext(path), ".json")
	// A file can be large, so it is read piece by piece. Each starts with the end of the one before.
	piece, kept := make([]byte, 1<<20), 0
	for {
		n, err := io.ReadFull(file, piece[kept:])
		text := piece[:kept+n]
		if runsCommands.Match(text) || json && escapedLetter.Match(text) {
			return true, nil
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if err != nil {
			return true, err
		}
		kept = copy(piece, bytes.Clone(text[len(text)-longestWord:]))
	}
}
