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
	"strconv"
	"strings"
	"syscall"

	"github.com/mattn/go-shellwords"
)

// Neither plan JSON nor readable plans say that a plan was narrowed, for example with -target or -refresh=false. The
// saved plan says so for some arguments only, and can be encrypted. So Terragrunt is told to run gruntled in place of
// OpenTofu. It checks the arguments of each plan, wherever they come from, and then runs the real OpenTofu.

// StandInName is the name that makes gruntled stand in for OpenTofu.
const StandInName = "tofu"

const (
	standInDir = "bin"
	plansDir   = "plans"
	planFile   = "tfplan.tfplan"
	// checkSuffix makes the name of the file that says whether a plan is full. It is empty if so, and otherwise says why not.
	checkSuffix = ".check"
)

// ErrStandIn means that gruntled couldn't be put in place of OpenTofu, which has nothing to do with the project.
var ErrStandIn = errors.New("can't put gruntled in place of OpenTofu")

// createStandIn creates the stand-in in scratch and returns its path.
func createStandIn(scratch string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	path := filepath.Join(scratch, standInDir, StandInName)
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	return path, os.Symlink(self, path)
}

// StandIn becomes the real OpenTofu, after recording whether a plan is full. It takes the whole command line, and
// returns only if that fails.
func StandIn(args []string) error {
	if len(args) > 1 && args[1] == "plan" {
		plans := filepath.Join(filepath.Dir(filepath.Dir(args[0])), plansDir)
		if err := recordCheck(plans, args[2:]); err != nil {
			return err
		}
	}
	tofu, err := realTofu()
	if err != nil {
		return err
	}
	// realTofu doesn't notice a copy of gruntled, or a script that runs it. Those get here a second time.
	if os.Getenv(standInMarker) != "" {
		return errStandInLoop
	}
	return syscall.Exec(tofu, append([]string{tofu}, args[1:]...), append(os.Environ(), standInMarker+"=1"))
}

// standInMarker is a variable that is set for whatever the stand-in runs.
const standInMarker = "GRUNTLED_STAND_IN"

var errStandInLoop = errors.New("the tofu on the PATH is gruntled: put the real OpenTofu there")

// realTofu returns the path of OpenTofu. It returns an error if that is gruntled itself, which would run itself forever.
func realTofu() (string, error) {
	tofu, err := exec.LookPath("tofu")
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
	var text string
	if problem != nil {
		text = problem.Error()
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file+checkSuffix, []byte(text), 0o600)
}

// planCheck returns an error unless the saved plan in file is known to be full.
func planCheck(file string) error {
	problem, err := os.ReadFile(file + checkSuffix)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("the plan may not cover the whole unit: OpenTofu's arguments were not seen")
	case err != nil:
		return err
	case len(problem) > 0:
		return errors.New(string(problem))
	}
	return nil
}

// checkPlanArguments returns the file that a tofu plan command saves its plan to, and an error if the plan isn't full.
// It includes the arguments in TF_CLI_ARGS and TF_CLI_ARGS_plan, like OpenTofu does. env is used like in command.
//
// An argument that narrows the plan counts even if a later one undoes it. One that isn't recognised counts too.
func checkPlanArguments(env, args []string) (file string, err error) {
	var added []string
	for _, name := range []string{"TF_CLI_ARGS_plan", "TF_CLI_ARGS"} {
		words, parseErr := shellwords.Parse(getenv(env, name))
		if parseErr != nil {
			err = errors.Join(err, fmt.Errorf("the plan may not cover the whole unit: %s can't be read: %w", name, parseErr))
		}
		added = append(added, words...)
	}

	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	narrowed := func(argument string) {
		err = errors.Join(err, fmt.Errorf("the plan doesn't cover the whole unit, because of the argument %s", argument))
	}
	for _, name := range []string{"target", "target-file", "exclude", "exclude-file", "state"} {
		flags.Func(name, "", func(string) error {
			narrowed("-" + name)
			return nil
		})
	}
	for _, setting := range []struct {
		name    string
		narrows bool
	}{{"refresh", false}, {"refresh-only", true}, {"destroy", true}} {
		flags.BoolFunc(setting.name, "", func(text string) error {
			value, err := strconv.ParseBool(text)
			if err == nil && value == setting.narrows {
				narrowed(fmt.Sprintf("-%s=%t", setting.name, value))
			}
			return err
		})
	}
	// The rest can't hide a change.
	for _, name := range []string{
		"compact-warnings", "concise", "consolidate-errors", "consolidate-warnings", "detailed-exitcode", "input", "json",
		"lock", "no-color", "show-sensitive",
	} {
		flags.Bool(name, false, "")
	}
	for _, name := range []string{
		"backup", "deprecation", "generate-config-out", "json-into", "lint", "lock-timeout", "parallelism", "replace",
		"state-out", "var", "var-file",
	} {
		flags.String(name, "", "")
	}
	flags.StringVar(&file, "out", "", "")

	parseErr := flags.Parse(append(added, args...))
	if parseErr == nil && flags.NArg() > 0 {
		parseErr = fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if parseErr != nil {
		err = errors.Join(err, fmt.Errorf("the plan may not cover the whole unit: %w", parseErr))
		// Parsing may have stopped before -out, which Terragrunt writes like this.
		for _, arg := range args {
			if path, found := strings.CutPrefix(arg, "-out="); found {
				file = path
			}
		}
	}
	return file, err
}
