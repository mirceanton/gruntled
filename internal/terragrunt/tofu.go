package terragrunt

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/mattn/go-shellwords"
)

// Neither plan JSON nor readable plans say that a plan was narrowed, for example with -target or -refresh=false. The
// saved plan says so for some arguments only, and can be encrypted. So Terragrunt is told to run gruntled in place of
// OpenTofu. It checks the arguments of each plan, wherever they come from, and then runs the real OpenTofu.

// StandInName is the name that makes gruntled stand in for OpenTofu. otherName is for hooks that call it like that.
const (
	StandInName = "tofu"
	otherName   = "terraform"
)

// IsStandIn reports whether gruntled was started to stand in for OpenTofu. args is the whole command line.
func IsStandIn(args []string) bool {
	name := filepath.Base(args[0])
	return name == StandInName || name == otherName && os.Getenv(standInDirVariable) != ""
}

// standInDirVariable holds the directory with the stand-in while that is on the PATH. Then its command line lacks the directory.
const standInDirVariable = "GRUNTLED_STAND_IN_DIR"

const (
	standInDir   = "bin"
	plansDir     = "plans"
	jsonPlansDir = "json"
	planFile     = "tfplan.tfplan"
	// checkSuffix makes the name of the record that says whether a plan is full.
	checkSuffix = ".check"
	// showSuffix makes the name of the directory in which OpenTofu shows a plan, see linkModules.
	showSuffix = ".show"
)

// ErrStandIn means that gruntled couldn't be put in place of OpenTofu, which has nothing to do with the project.
var ErrStandIn = errors.New("can't put gruntled in place of OpenTofu")

// createStandIn creates the stand-in in scratch and returns its path.
func createStandIn(scratch string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	path, err := filepath.Abs(filepath.Join(scratch, standInDir, StandInName))
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	return path, os.Symlink(self, path)
}

// putStandInFirst returns an environment in which hooks and scripts that call tofu or terraform get the stand-in too. path is that of
// the stand-in.
func putStandInFirst(env []string, path string) ([]string, error) {
	dir, paths := filepath.Dir(path), getenv(env, "PATH")
	// Without a real one, it should be missing as before.
	if _, err := lookPath(otherName, paths, dir); err == nil {
		if err := os.Symlink(StandInName, filepath.Join(dir, otherName)); err != nil {
			return nil, err
		}
	}
	env = slices.DeleteFunc(slices.Clone(env), func(variable string) bool { return strings.HasPrefix(variable, "PATH=") })
	return append(env, "PATH="+dir+string(filepath.ListSeparator)+paths, standInDirVariable+"="+dir), nil
}

// lookPath finds a program in a PATH like exec.LookPath, except in one directory.
func lookPath(name, paths, except string) (string, error) {
	for _, dir := range filepath.SplitList(paths) {
		if dir == except {
			continue
		}
		// An empty one is the current directory.
		path := filepath.Join(dir, name)
		if !filepath.IsAbs(path) {
			continue
		}
		if found, err := exec.LookPath(path); err == nil {
			return found, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// StandIn becomes the real OpenTofu, after recording whether a plan is full. An apply is different, see runApply. It takes
// the whole command line, and returns only if that fails.
func StandIn(args []string) error {
	dir := filepath.Dir(args[0])
	if !strings.ContainsRune(args[0], filepath.Separator) {
		// It was found on the PATH.
		if dir = os.Getenv(standInDirVariable); dir == "" {
			return errStandInLoop
		}
	}
	scratch := filepath.Dir(dir)
	if len(args) > 1 && args[1] == "plan" {
		if err := recordCheck(filepath.Join(scratch, plansDir), args[2:]); err != nil {
			return err
		}
	}
	tofu, err := realTofu(filepath.Base(args[0]), dir)
	if err != nil {
		return err
	}
	inside := os.Getenv(standInMarker)
	// realTofu doesn't notice a copy of gruntled, or a script that runs it. Those get here again. What OpenTofu runs can call the stand-in
	// too, but only by its own path, and not over and over.
	if inside != "" && dir != os.Getenv(standInDirVariable) || len(inside) > 9 {
		return errStandInLoop
	}
	if mayChangeState(args[1:]) {
		project, err := readApplyContext(scratch)
		// Without a context, nothing is being applied, only planned.
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// Only a run with a journal cares about more than the applies that Terragrunt starts.
		_, noApply := os.Stat(filepath.Join(scratch, runningFile))
		if project.Blocks.Journal || args[1] == "apply" && inside == "" && noApply == nil {
			return runApply(scratch, tofu, args[1:])
		}
	}
	return syscall.Exec(tofu, append([]string{tofu}, args[1:]...), standInEnvironment())
}

// standInMarker is a variable that is set for whatever the stand-in runs. It is longer for each one inside of another.
const standInMarker = "GRUNTLED_STAND_IN"

func standInEnvironment() []string {
	return append(withoutHandedOver(os.Environ()), standInMarker+"="+os.Getenv(standInMarker)+"1")
}

var errStandInLoop = errors.New("the tofu on the PATH is gruntled: put the real OpenTofu there")

// realTofu returns the path of OpenTofu, or of Terraform. It returns an error if that is gruntled itself, which would run itself forever.
// dir is where the stand-in is.
func realTofu(name, dir string) (string, error) {
	tofu, err := lookPath(name, os.Getenv("PATH"), dir)
	if err != nil {
		return "", err
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	tofuInfo, err := os.Stat(tofu)
	if err != nil {
		return "", err
	}
	selfInfo, err := os.Stat(self)
	if err != nil {
		return "", err
	}
	if os.SameFile(tofuInfo, selfInfo) {
		return "", errStandInLoop
	}
	return tofu, nil
}

// recordCheck checks the arguments of a plan and saves the result next to it, for planCheck.
func recordCheck(plans string, args []string) error {
	file, problem := checkPlanArguments(nil, args)
	if !strings.HasPrefix(file, plans+string(filepath.Separator)) {
		// This isn't the plan of a unit. If it should have been, planCheck finds nothing, so the unit becomes unknown.
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return errors.Join(saveRecord(file+checkSuffix, problem), linkModules(".", file+showSuffix))
}

// linkModules creates a directory with links to the directories in unit, where a plan is made. A saved plan has the code of its
// modules, but since version 1.13.12 OpenTofu can only show it if their directories exist as well. Without links to files, it still
// doesn't read the unit's own code, which would need the unit's variables.
func linkModules(unit, links string) error {
	unit, err := filepath.Abs(unit)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(unit)
	if err != nil {
		return err
	}
	// Terragrunt may try a plan again.
	if err := os.RemoveAll(links); err != nil {
		return err
	}
	if err := os.Mkdir(links, 0o700); err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(unit, entry.Name())
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			continue
		}
		if err := os.Symlink(path, filepath.Join(links, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

const (
	// recordOK is all that the record of a success holds. An empty file isn't one, because a full disk leaves those behind.
	recordOK = "ok"
	// newSuffix makes the name under which a file is written before it replaces the old one.
	newSuffix = ".new"
)

// saveRecord saves a problem, or that there is none, for readRecord. If it fails, an older record stays as it was.
func saveRecord(file string, problem error) error {
	text := recordOK
	if problem != nil {
		text = "problem: " + problem.Error()
	}
	return replaceFile(file, text)
}

func replaceFile(file, text string) error {
	if err := os.WriteFile(file+newSuffix, []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(file+newSuffix, file)
}

// readRecord returns the problem in a record, or nil if that says there is none. Without a record, the problem is missing.
func readRecord(file, missing string) error {
	text, err := readFile(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errors.New(missing)
	case err != nil:
		return err
	case string(text) == recordOK:
		return nil
	}
	if problem, found := strings.CutPrefix(string(text), "problem: "); found {
		return errors.New(problem)
	}
	return errors.New("gruntled couldn't record what OpenTofu did, maybe because the scratch directory is full")
}

// planCheck returns an error unless the saved plan in file is known to be full.
func planCheck(file string) error {
	return readRecord(file+checkSuffix, "the plan may not cover the whole unit: OpenTofu's arguments were not seen")
}

// checkPlanArguments returns the file that a tofu plan command saves its plan to, and an error if the plan isn't full.
//
// An argument that narrows the plan counts even if a later one undoes it. One that isn't recognised counts too.
func checkPlanArguments(env, args []string) (file string, err error) {
	flags, err := checkArguments("plan", env, args)
	if out := flags.Lookup("out"); out != nil {
		file = out.Value.String()
	}
	if err != nil {
		// Parsing may have stopped before -out, which Terragrunt writes like this.
		for _, arg := range args {
			if path, found := strings.CutPrefix(arg, "-out="); found {
				file = path
			}
		}
	}
	return file, err
}

// checkArguments parses the arguments of a tofu plan or apply command, and returns an error unless it is known to cover
// the whole unit. It includes the arguments in TF_CLI_ARGS and the command's own variable, like OpenTofu does.
// env is used like in command.
func checkArguments(command string, env, args []string) (flags *flag.FlagSet, err error) {
	var added []string
	for _, name := range []string{"TF_CLI_ARGS_" + command, "TF_CLI_ARGS"} {
		words, parseErr := shellwords.Parse(getenv(env, name))
		if parseErr != nil {
			err = errors.Join(err, fmt.Errorf("the %s may not cover the whole unit: %s can't be read: %w", command, name, parseErr))
		}
		added = append(added, words...)
	}

	flags = flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	narrowed := func(argument string) {
		err = errors.Join(err, fmt.Errorf("the %s doesn't cover the whole unit, because of the argument %s", command, argument))
	}
	narrowing := []string{"target", "target-file", "exclude", "exclude-file", "state"}
	settings := []struct {
		name    string
		narrows bool
	}{{"refresh", false}, {"refresh-only", true}, {"destroy", true}}
	// The rest can't hide a change.
	harmless := []string{
		"compact-warnings", "concise", "consolidate-errors", "consolidate-warnings", "input", "json", "no-color", "show-sensitive",
	}
	harmlessValues := []string{
		"backup", "deprecation", "json-into", "lint", "lock-timeout", "parallelism", "replace", "var", "var-file",
	}
	if command == "apply" {
		flags.BoolFunc("lock", "", func(text string) error {
			value, parseErr := strconv.ParseBool(text)
			if parseErr == nil && !value {
				err = errors.Join(err, errors.New("another apply could run at the same time, because of the argument -lock=false"))
			}
			return parseErr
		})
		flags.Func("state-out", "", func(string) error {
			err = errors.Join(err, errors.New("the next apply wouldn't find the state, because of the argument -state-out"))
			return nil
		})
		harmless = append(harmless, "auto-approve", "suppress-forget-errors")
	} else {
		harmless = append(harmless, "detailed-exitcode", "lock")
		harmlessValues = append(harmlessValues, "generate-config-out", "out", "state-out")
	}
	for _, name := range narrowing {
		flags.Func(name, "", func(string) error {
			narrowed("-" + name)
			return nil
		})
	}
	for _, setting := range settings {
		flags.BoolFunc(setting.name, "", func(text string) error {
			value, err := strconv.ParseBool(text)
			if err == nil && value == setting.narrows {
				narrowed(fmt.Sprintf("-%s=%t", setting.name, value))
			}
			return err
		})
	}
	for _, name := range harmless {
		flags.Bool(name, false, "")
	}
	for _, name := range harmlessValues {
		flags.String(name, "", "")
	}

	parseErr := flags.Parse(append(added, args...))
	if parseErr == nil && flags.NArg() > 0 {
		parseErr = fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if parseErr != nil {
		err = errors.Join(err, fmt.Errorf("the %s may not cover the whole unit: %w", command, parseErr))
	}
	return flags, err
}
