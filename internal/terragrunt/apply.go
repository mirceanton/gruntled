package terragrunt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/process"
)

// An interrupt must give OpenTofu all the time it needs to save its state and release its lock. Terragrunt kills OpenTofu 30
// seconds after an interrupt, and may interrupt it twice, which makes it stop without saving. So gruntled doesn't
// interrupt Terragrunt while anything is being applied. Its stand-ins for OpenTofu stop the applies, start no others, and
// record how each apply really ended. Only then is Terragrunt interrupted.

const (
	appliesDir = "applies"
	// recordSuffix makes the name of the file that says how an apply ended. It is empty after a success.
	recordSuffix = ".apply"
	// permitFile exists as long as applies may start and go on. Deleting it stops them, which works even on a full disk.
	permitFile = "permit"
	// runningFile is locked by every stand-in that is applying something.
	runningFile = "running"
	// cleanupGrace is how long Terragrunt may take to stop once nothing is being applied. It gives a hook 30 seconds.
	cleanupGrace = 40 * time.Second
)

// ApplyAll applies every unit under dir in the order of their dependencies, and returns them sorted by name. planned holds
// what PlanAll returned, with the same scratch. Each unit keeps its plan, but its result only comes from the apply. A unit
// that fails to apply is not an error.
//
// If ctx is cancelled, OpenTofu gets all the time it needs to stop. ApplyAll then returns ctx's error, unless everything
// was applied anyway. When it returns units along with an error, some of them may have been applied.
//
// It deletes the directory with the downloaded sources only if every unit was applied. Otherwise that can hold state that
// couldn't be saved.
func ApplyAll(ctx context.Context, dir string, env []string, scratch string, missingSubmodules []string, planned []Unit, log *os.File) ([]Unit, error) {
	if err := errors.Join(checkConfigName(env), checkExcludesFile(dir), deletePlans(scratch)); err != nil {
		return nil, err
	}
	scratch = filepath.Join(scratch, "apply")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return nil, err
	}
	tofu, err := createStandIn(scratch)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStandIn, err)
	}
	downloads, err := createDownloadDir(dir, "gruntled-apply-")
	if err != nil {
		fmt.Fprintln(log, err)
		return nil, errors.New("can't create a directory for downloads in the working directory")
	}
	applies := filepath.Join(scratch, appliesDir)
	reportFile := filepath.Join(scratch, "report.json")

	cmd := command(context.WithoutCancel(ctx), dir, env, "terragrunt", "run", "--all", "--non-interactive",
		"--no-filters-file", "--tf-path", tofu, "--download-dir", downloads,
		// There are no saved plans here. This only makes Terragrunt tell the stand-in which unit it applies.
		"--out-dir", applies,
		"--report-file", reportFile, "--report-format", "json",
		"--", "apply", "-auto-approve", "-lock-timeout=5m")
	cmd.Env = withoutSettings(cmd.Env, applySettings)
	cmd.Stdout, cmd.Stderr = log, log
	fmt.Fprintln(log, "Applying every unit.")
	started, err := runApplies(ctx, cmd, scratch)
	if !started {
		return nil, errors.Join(fmt.Errorf("terragrunt run: %w", err), removeDownloadDir(downloads))
	}
	// Like for a plan, the exit code can't be trusted either way.
	var exitError *exec.ExitError
	if errors.As(err, &exitError) && exitError.Exited() {
		err = nil
	}
	if err != nil {
		err = fmt.Errorf("terragrunt run: %w", err)
	}

	// What was applied must be reported even after an interrupt.
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	found, findErr := findUnits(after, dir, env, reportFile, missingSubmodules, log)
	if findErr != nil {
		// The report is all there is, so nobody knows whether these are all the units.
		err = errors.Join(err, findErr)
		for name, entry := range readReport(reportFile) {
			found = append(found, foundUnit{name: name, path: name, report: entry})
		}
	}
	units := applyResults(found, planned, applies)
	complete := err == nil && len(units) > 0 && !slices.ContainsFunc(units, func(u Unit) bool { return u.Applied != Succeeded })
	if complete {
		if err := removeDownloadDir(downloads); err != nil {
			fmt.Fprintln(log, err)
			return units, errors.New("can't delete the downloaded sources in the working directory")
		}
		return units, nil
	}
	fmt.Fprintf(log, "Not every unit was applied. If OpenTofu couldn't save a unit's state, it is in a file called %s in %s\n",
		unsavedState, downloads)
	return units, errors.Join(err, ctx.Err())
}

// deletePlans deletes what PlanAll left in scratch, because plan JSON holds sensitive values in plain text and an apply can
// take long.
func deletePlans(scratch string) error {
	return errors.Join(os.RemoveAll(filepath.Join(scratch, plansDir)), os.RemoveAll(filepath.Join(scratch, jsonPlansDir)))
}

// applyResults combines the units found after an apply with those of the plan before it. Units can come and go in between,
// for example those of a stack, so a unit in either is a unit.
func applyResults(found []foundUnit, planned []Unit, applies string) []Unit {
	planned = slices.Clone(planned)
	reported := slices.ContainsFunc(found, func(u foundUnit) bool { return u.report.Name != "" })
	var units []Unit
	for _, f := range found {
		unit := Unit{Name: f.name}
		if i := slices.IndexFunc(planned, func(u Unit) bool { return u.Name == f.name }); i >= 0 {
			unit = planned[i]
			planned = slices.Delete(planned, i, i+1)
		}
		unit.Dependencies = f.dependencies
		planError := unit.ErrorText
		unit.ErrorText = f.report.errorText()
		if holder := lockHolder(f.report.Cause); holder != "" {
			unit.ErrorText = fmt.Sprintf("The state is locked by %s, so this unit wasn't applied.\n%s", holder, unit.ErrorText)
		}
		switch {
		case f.problem != "":
			unit.ErrorText = f.problem + "\n"
		case f.report.Name == "" && reported:
			unit.ErrorText = "Terragrunt didn't report what happened to this unit.\n"
		case f.report.Result == Succeeded:
			// It also says so if an error was ignored, or if a setting kept it from running OpenTofu.
			if err := applyCheck(filepath.Join(applies, f.path, planFile)); err != nil {
				unit.ErrorText += err.Error() + "\n"
			} else {
				unit.Applied = Succeeded
			}
		default:
			unit.Applied = f.report.Result
		}
		if planError != "" && planError != unit.ErrorText {
			unit.ErrorText += "Error from the plan before the apply:\n" + planError
		}
		units = append(units, unit)
	}
	for _, unit := range planned {
		unit.ErrorText += "This unit was in the plan, but the apply didn't mention it.\n"
		units = append(units, unit)
	}
	slices.SortFunc(units, func(a, b Unit) int { return strings.Compare(a.Name, b.Name) })
	return units
}

var lockOwner = regexp.MustCompile(`(?m)^[^\w\n]*Who:[ \t]+(\S.*?)[ \t]*$`)

// lockHolder returns who holds the lock that an error of OpenTofu is about, or nothing if it is about something else.
func lockHolder(text string) string {
	_, info, found := strings.Cut(text, "Error acquiring the state lock")
	if !found {
		return ""
	}
	if match := lockOwner.FindStringSubmatch(info); match != nil {
		return match[1]
	}
	return ""
}

// Locked reports whether the unit wasn't applied because someone else holds the lock of its state. Its ErrorText says who.
func (u Unit) Locked() bool {
	return u.Applied == Failed && strings.HasPrefix(u.ErrorText, "The state is locked by ")
}

// LockIdentity returns the name that OpenTofu puts in the locks it takes. It is private. env is OpenTofu's environment, used
// like in command.
func LockIdentity(env []string) string {
	host, _ := os.Hostname()
	return userName(env) + "@" + host
}

// userName returns the user name that OpenTofu sees. On Linux that comes from its own environment if the user isn't listed,
// which is common in containers. user.Current would use the environment of this process.
func userName(env []string) string {
	if runtime.GOOS != "linux" {
		current, err := user.Current()
		if err != nil {
			return ""
		}
		return current.Username
	}
	users, _ := os.ReadFile("/etc/passwd")
	for line := range strings.Lines(string(users)) {
		if fields := strings.Split(line, ":"); len(fields) > 2 && fields[2] == strconv.Itoa(os.Getuid()) {
			return fields[0]
		}
	}
	if getenv(env, "HOME") == "" {
		return ""
	}
	return getenv(env, "USER")
}

// runApplies runs Terragrunt until neither it nor any apply is left, and reports whether it started at all. If ctx is
// cancelled it stops the applies, waits for as long as they need, and then stops Terragrunt.
func runApplies(ctx context.Context, cmd *exec.Cmd, scratch string) (started bool, err error) {
	running, err := os.Create(filepath.Join(scratch, runningFile))
	if err != nil {
		return false, err
	}
	defer func() { _ = running.Close() }()
	if err := os.WriteFile(filepath.Join(scratch, permitFile), nil, 0o600); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := cmd.Start(); err != nil {
		return false, err
	}
	group := cmd.Process.Pid
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	select {
	case err = <-exited:
		// Something may have killed it while OpenTofu was still busy.
		err = errors.Join(err, waitForApplies(ctx, running, scratch))
	case <-ctx.Done():
		stopErr := waitForApplies(ctx, running, scratch)
		_ = syscall.Kill(-group, syscall.SIGINT)
		select {
		case err = <-exited:
		case <-time.After(cleanupGrace):
			_ = syscall.Kill(-group, syscall.SIGKILL)
			err = <-exited
		}
		err = errors.Join(err, stopErr)
	}
	process.KillGroup(group)
	return true, err
}

// waitForApplies returns once nothing is being applied. If ctx is cancelled it also stops the applies, and none can start
// any more once it returns.
func waitForApplies(ctx context.Context, running *os.File, scratch string) error {
	stopping := false
	for {
		if ctx.Err() != nil && !stopping {
			if err := os.Remove(filepath.Join(scratch, permitFile)); err != nil {
				return fmt.Errorf("can't stop the applies: %w", err)
			}
			stopping = true
		}
		// A stand-in takes the lock before it looks for the permit, so it can't slip through.
		err := syscall.Flock(int(running.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return syscall.Flock(int(running.Fd()), syscall.LOCK_UN)
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return fmt.Errorf("can't tell whether the applies have ended: %w", err)
		}
		time.Sleep(pollInterval)
	}
}

const pollInterval = 100 * time.Millisecond

// runApply is the stand-in's part of an apply. It refuses an apply that isn't safe or can't be complete, runs OpenTofu and
// records how that ended. It returns only if OpenTofu didn't run.
func runApply(scratch, tofu string, args []string) error {
	running, err := os.Open(filepath.Join(scratch, runningFile))
	if errors.Is(err, fs.ErrNotExist) {
		// A hook does this during a plan.
		return syscall.Exec(tofu, append([]string{tofu, "apply"}, args...), standInEnvironment())
	}
	if err != nil {
		return err
	}
	// The lock is gone when this process is.
	if err := syscall.Flock(int(running.Fd()), syscall.LOCK_SH); err != nil {
		return err
	}
	permit := filepath.Join(scratch, permitFile)
	if _, err := os.Stat(permit); err != nil {
		return errors.New("gruntled was interrupted, so it starts no more applies")
	}

	record := func(string) error { return nil }
	applies := filepath.Join(scratch, appliesDir) + string(filepath.Separator)
	// Without this argument it is a hook that applies something, which says nothing about the unit.
	if last := len(args) - 1; last >= 0 && strings.HasPrefix(args[last], applies) && filepath.Base(args[last]) == planFile {
		file := args[last]
		args = args[:last]
		record = func(text string) error { return os.WriteFile(file+recordSuffix, []byte(text), 0o600) }
		if err := checkApply(args); err != nil {
			return errors.Join(err, record(err.Error()))
		}
	}
	if err := record("OpenTofu was started, but nobody knows how it ended."); err != nil {
		return err
	}

	signals := make(chan os.Signal, 1)
	// Terragrunt may be gone before OpenTofu has saved its state, so writing to it must not be deadly either.
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	cmd := exec.Command(tofu, append([]string{"apply"}, args...)...)
	cmd.Env = standInEnvironment()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, forgivingWriter{os.Stdout}, forgivingWriter{os.Stderr}
	// Nothing but this process may interrupt it, because a second interrupt makes it stop without saving its state.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// This is for what OpenTofu may leave running, not for OpenTofu itself.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return errors.Join(err, record(err.Error()))
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	interrupted := false
	for {
		select {
		case <-exited: //nolint:errcheck // ProcessState says more.
			process.KillGroup(cmd.Process.Pid)
			result := ""
			if !cmd.ProcessState.Success() {
				result = fmt.Sprintf("OpenTofu's apply failed: %s", cmd.ProcessState)
			}
			if err := record(result); err != nil {
				return err
			}
			if !cmd.ProcessState.Exited() {
				os.Exit(1)
			}
			os.Exit(cmd.ProcessState.ExitCode())
		case <-signals:
			if !interrupted {
				_ = cmd.Process.Signal(syscall.SIGINT)
			}
			interrupted = true
		case <-time.After(pollInterval):
			if _, err := os.Stat(permit); errors.Is(err, fs.ErrNotExist) && !interrupted {
				_ = cmd.Process.Signal(syscall.SIGINT)
				interrupted = true
			}
		}
	}
}

// forgivingWriter pretends that everything can be written.
type forgivingWriter struct{ io.Writer }

func (w forgivingWriter) Write(data []byte) (int, error) {
	_, _ = w.Writer.Write(data)
	return len(data), nil
}

// applyCheck returns an error unless the stand-in saw the last apply of a unit succeed. file is what Terragrunt passes as
// the unit's saved plan.
func applyCheck(file string) error {
	problem, err := os.ReadFile(file + recordSuffix)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errors.New("the unit wasn't applied by OpenTofu, although Terragrunt reported a success")
	case err != nil:
		return err
	case len(problem) > 0:
		return errors.New(string(problem))
	}
	return nil
}

// checkApply returns an error if a unit must not be applied. It runs in the directory that OpenTofu runs in.
func checkApply(args []string) error {
	if err := checkApplyArguments(nil, args); err != nil {
		return fmt.Errorf("gruntled refused to apply this unit: %w", err)
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, unsavedState)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("gruntled refused to apply this unit: an earlier apply couldn't save its state, which is in %s",
			filepath.Join(dir, unsavedState))
	}
	return checkStateLocation(dir)
}

// unsavedState is the file in which OpenTofu keeps state that it couldn't save.
const unsavedState = "errored.tfstate"

// checkApplyArguments returns an error unless a tofu apply command locks the state and is known to apply the whole unit
// without a saved plan. env is used like in command.
func checkApplyArguments(env, args []string) error {
	flags, err := checkArguments("apply", env, args)
	if flags.NArg() > 0 {
		err = errors.Join(err, errors.New("an apply must not use a saved plan, which may have been made with mock values"))
	}
	return err
}

// checkStateLocation returns an error if a unit's state would be saved in Terragrunt's cache. gruntled uses a new one in
// every run, so it would never see that state again and would create everything another time. dir is where OpenTofu runs.
func checkStateLocation(dir string) error {
	inCache := errors.New("gruntled refused to apply this unit: its state would be lost with Terragrunt's cache, " +
		"so configure a backend for it")
	within := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(dir, path)
	}
	data := os.Getenv("TF_DATA_DIR")
	if data == "" {
		data = ".terraform"
	}
	text, err := os.ReadFile(filepath.Join(within(data), "terraform.tfstate"))
	if err != nil {
		return inCache
	}
	var saved struct {
		Backend struct {
			Type   string
			Config json.RawMessage
		}
	}
	if err := json.Unmarshal(text, &saved); err != nil || saved.Backend.Type == "" {
		return inCache
	}
	if saved.Backend.Type != "local" {
		return nil
	}
	var config struct {
		Path      string
		Workspace string `json:"workspace_dir"`
	}
	if err := json.Unmarshal(saved.Backend.Config, &config); err != nil {
		return inCache
	}
	path := config.Path
	if workspace := os.Getenv("TF_WORKSPACE"); workspace != "" && workspace != "default" {
		path = config.Workspace
	}
	if path == "" || slices.Contains(strings.Split(within(path), string(filepath.Separator)), cacheDir) {
		return inCache
	}
	return nil
}
