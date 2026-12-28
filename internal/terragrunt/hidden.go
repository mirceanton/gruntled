package terragrunt

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// What Terragrunt runs besides OpenTofu can apply something without the stand-in, for example in a script or with an absolute path. So
// it has to be known before the first such command can run. Asking Terragrunt would run some of them already. Instead, this searches
// the text of every file for the words that a configuration needs for that, because any file can be included under any name.
var (
	runsCommands = regexp.MustCompile(`before_hook|after_hook|error_hook|run_cmd`)
	// escapedLetter is a way to write such a word in JSON that nobody has a reason to use.
	escapedLetter = regexp.MustCompile(`\\u00(5[fF]|[67])`)
	// stackBlock is a block that makes Terragrunt create units, in any file that a stack can include, and in JSON.
	stackBlock = regexp.MustCompile(`(?m)(^|[^"\w.-])(unit|stack)[ \t]*("([^"\\\n]|\\.)*"[ \t]*(\{|/\*)|/\*|[\w-]+[ \t]*(\{|/\*))|"(unit|stack)"\s*:\s*[\[{]`)
	// Only the file of a stack with nothing but these is known to use what is in the repo.
	unitBlock  = regexp.MustCompile(`(?m)^unit[ \t]+"[^"\n]*"[ \t]*\{[ \t\r]*$`)
	unitSource = regexp.MustCompile(`(?m)^[ \t]*source[ \t]*=[ \t]*"(\$\{get_repo_root\(\)\}/|\.\.?/)([\w./-]+)"[ \t\r]*$`)
	// stackWords are all the words that can have to do with where units come from.
	stackWords = regexp.MustCompile(`unit|stack|source|include`)
)

// longestMatch is more than any match in a real file has.
const longestMatch = 4096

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
			found, err := hidesChanges(root, path)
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

func hidesChanges(root, path string) (bool, error) {
	if filepath.Base(path) == stackFile {
		text, err := os.ReadFile(path)
		if err != nil || !isLocalStack(root, filepath.Dir(path), text) {
			return true, err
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
		if runsCommands.Match(text) || json && escapedLetter.Match(text) || filepath.Base(path) != stackFile && stackBlock.Match(text) {
			return true, nil
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		if err != nil {
			return true, err
		}
		kept = copy(piece, bytes.Clone(text[len(text)-longestMatch:]))
	}
}

// isLocalStack reports whether every unit of a stack is certainly a directory in the checkout, so that its files are searched too. It
// doesn't understand the language. So it wants to know every word that matters, and anything unusual counts as no.
func isLocalStack(root, dir string, text []byte) bool {
	units, sources := unitBlock.FindAll(text, -1), unitSource.FindAllSubmatch(text, -1)
	if len(units) != len(sources) {
		return false
	}
	rest := unitSource.ReplaceAll(unitBlock.ReplaceAll(text, nil), nil)
	if stackWords.Match(rest) {
		return false
	}
	for _, source := range sources {
		from := filepath.Join(dir, string(source[1]))
		if strings.HasPrefix(string(source[1]), "$") {
			from = root
		}
		target, err := filepath.EvalSymlinks(filepath.Join(from, string(source[2])))
		if err != nil || !within(root, target) || slices.Contains(strings.Split(target, string(filepath.Separator)), ".git") {
			return false
		}
		if info, err := os.Stat(target); err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}
