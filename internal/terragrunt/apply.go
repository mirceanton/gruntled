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
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/process"
)

// An interrupt must give OpenTofu all the time it needs to save its state and release its lock. Terragrunt kills OpenTofu 30
// seconds after an interrupt, and may interrupt it twice, which makes it stop without saving. So gruntled doesn't
// interrupt Terragrunt while anything is being applied. Its stand-ins for OpenTofu stop the applies, start no others, and
// record how each apply really ended. Only then is Terragrunt interrupted.

const (
	appliesDir = "applies"
	// recordSuffix makes the name of the file that says how an apply ended, see saveRecord.
	recordSuffix = ".apply"
	// dirSuffix makes the name of the file that says in which directory OpenTofu runs for a unit.
	dirSuffix = ".dir"
	// permitFile exists as long as applies may start and go on. Deleting it stops them, which works even on a full disk.
	permitFile = "permit"
	// runningFile is locked as long as something is being applied. OpenTofu shares the lock of its stand-in, so it stays locked
	// even if something kills only the stand-in.
	runningFile = "running"
	// cleanupGrace is how long Terragrunt may take to stop once nothing is being applied. It gives a hook 30 seconds.
	cleanupGrace = 40 * time.Second
)

// Applied is what an apply did.
type Applied struct {
	// Started is false if nothing can have been applied.
	Started bool
	// Complete is true if every unit was applied and no unsaved state is left. An error is then only about cleaning up.
	Complete bool
	// Units is sorted by name.
	Units   []Unit
	Unsaved Unsaved
	// NoSpace means that a unit failed, and each one that did was only refused because there was too little space.
	NoSpace bool
}

// Unsaved is what is known about states that an apply didn't save. Until someone recovers them, another apply can create
// resources a second time.
type Unsaved struct {
	// Possible is false only if every state is known to be saved.
	Possible bool
	// Files holds the files with state that OpenTofu couldn't save. It is private, and nothing deletes them. It can be empty
	// although a state is lost: OpenTofu can fail to write that file too, something can kill it, or the search can fail.
	Files []string
	// Recorded is true if a block is already saved for it.
	Recorded bool
}

// Blocks says where the stand-in records that a state may not be saved, see package block.
type Blocks struct {
	// State is a directory, and RunID the run that applies.
	State, RunID string
	// Journal means that block.StartJournal was called for the run, so the stand-in also records what it applies there.
	Journal bool
	// Identity is what LockIdentity returns for the run.
	Identity string
	// Left holds the locks that earlier runs may have left, and that the stand-in can clear.
	Left []LeftLocks
}

// journal returns what one more apply writes to, or nil if the run has no journal.
func (b Blocks) journal() *block.Journal {
	if !b.Journal {
		return nil
	}
	return block.OpenJournal(b.State, b.RunID)
}

// ApplyAll applies every unit under dir in the order of their dependencies. planned holds what PlanAll returned, with the
// same scratch. Each unit keeps its plan, but its result only comes from the apply. A unit that fails to apply is not an
// error.
//
// If ctx is cancelled, OpenTofu gets all the time it needs to stop. ApplyAll then returns ctx's error, unless everything
// was applied anyway. An error doesn't mean that nothing was applied, only Applied says so.
//
// Every state that may be lost has a block in the end, unless Applied says that it isn't recorded.
//
// It deletes the directory with the downloaded sources only if every unit was applied and no unsaved state is left.
func ApplyAll(ctx context.Context, dir string, env []string, scratch string, blocks Blocks, missingSubmodules []string, planned []Unit, log *os.File) (Applied, error) {
	// Errors about files name them, which is private.
	private := func(public error, err error) error {
		if err == nil {
			return nil
		}
		fmt.Fprintln(log, err)
		return public
	}
	if err := errors.Join(checkConfigName(env), checkExcludesFile(dir)); err != nil {
		return Applied{}, err
	}
	if err := private(errors.New("can't delete the plans before the apply"), deletePlans(scratch)); err != nil {
		return Applied{}, err
	}
	scratch = filepath.Join(scratch, "apply")
	if err := private(errScratch, os.Mkdir(scratch, 0o700)); err != nil {
		return Applied{}, err
	}
	tofu, err := createStandIn(scratch)
	if err != nil {
		return Applied{}, private(ErrStandIn, err)
	}
	downloads, err := createDownloadDir(dir, "gruntled-apply-")
	if err != nil {
		return Applied{}, private(errors.New("can't create a directory for downloads in the working directory"), err)
	}
	removeDownloads := func() error {
		return private(errors.New("can't delete the downloaded sources in the working directory"), removeDownloadDir(downloads))
	}
	applies := filepath.Join(scratch, appliesDir)
	if err := private(errScratch, os.Mkdir(applies, 0o700)); err != nil {
		return Applied{}, errors.Join(err, removeDownloads())
	}
	reportFile := filepath.Join(scratch, "report.json")

	arguments := []string{"run", "--all", "--non-interactive"}
	if most := mostAtOnce(blocks.State, env, len(planned)); most > 0 {
		fmt.Fprintf(log, "There is little space left, so at most %d units are applied at once.\n", most)
		arguments = append(arguments, "--parallelism", strconv.Itoa(most))
	}
	cmd := command(context.WithoutCancel(ctx), dir, env, "terragrunt", append(arguments,
		"--no-filters-file", "--tf-path", tofu, "--download-dir", downloads,
		// There are no saved plans here. This only makes Terragrunt tell the stand-in which unit it applies.
		"--out-dir", applies,
		"--report-file", reportFile, "--report-format", "json",
		"--", "apply", "-auto-approve", "-lock-timeout=5m")...)
	// Without this, Terragrunt reads the outputs of some dependencies in a way that terragrunt render can't, which checkMocks
	// uses. It would also fill in the mocks of a stack's units one by one, which render doesn't show.
	cmd.Env = append(withoutSettings(cmd.Env, applySettings), "TG_NO_DEPENDENCY_FETCH_OUTPUT_FROM_STATE=true")
	if blocks.Journal {
		if cmd.Env, err = putStandInFirst(cmd.Env, tofu); err != nil {
			return Applied{}, errors.Join(private(ErrStandIn, err), removeDownloads())
		}
	}
	cmd.Env = handOver(cmd.Env)
	cmd.Stdout, cmd.Stderr = log, log
	if err := private(errScratch, saveApplyContext(scratch, dir, downloads, blocks, cmd)); err != nil {
		return Applied{}, errors.Join(err, removeDownloads())
	}
	fmt.Fprintln(log, "Applying every unit.")
	started, err := runApplies(ctx, cmd, scratch, log)
	if !started {
		if ctx.Err() == nil {
			public := errors.New("can't start Terragrunt")
			if errors.Is(err, syscall.E2BIG) {
				public = errors.New("can't start Terragrunt, because the environment is too large: an apply needs twice the space of a plan")
			}
			err = private(public, err)
		}
		return Applied{}, errors.Join(err, removeDownloads())
	}
	saveLostOutput(blocks, applies, log)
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
	result := Applied{Started: true, Units: applyResults(found, planned, applies)}
	result.NoSpace = onlyLackedSpace(found, result.Units, applies)
	unsaved, searchErr := UnsavedState(dir)
	err = errors.Join(err, private(errors.New("can't tell whether every state was saved"), searchErr))
	for _, file := range unsaved {
		fmt.Fprintf(log, "OpenTofu couldn't save a state. %s\n", whereStateIs(file))
	}
	recorded, listErr := block.List(blocks.State)
	err = errors.Join(err, private(errors.New("can't tell whether applies are blocked"), listErr))
	recorded = slices.DeleteFunc(recorded, func(b block.Block) bool { return b.RunID != blocks.RunID })
	knowsOwners := blameBlocked(found, result.Units, recorded, log)
	// This comes last, because the text about a file says more.
	knowsOwners = blameUnits(found, result.Units, unsaved, dir, applies) && knowsOwners
	result.Unsaved = Unsaved{
		Possible: len(unsaved) > 0 || searchErr != nil || listErr != nil || len(recorded) > 0,
		Files:    unsaved, Recorded: len(recorded) > 0,
	}
	if !knowsOwners {
		err = errors.Join(err, errors.New("a state couldn't be saved, or may not have been"))
	}

	notApplied := func(u Unit) bool { return u.Applied != Succeeded }
	if err == nil && !result.Unsaved.Possible && len(result.Units) > 0 && !slices.ContainsFunc(result.Units, notApplied) {
		result.Complete = true
		return result, removeDownloads()
	}
	fmt.Fprintf(log, "The apply isn't complete, so the downloaded sources stay in %s\n", downloads)
	return result, errors.Join(err, ctx.Err())
}

// mostAtOnce returns how many units can be applied at the same time, or 0 if the space for that doesn't matter. Each needs some of its
// own, and there must be enough left once they all have it. Otherwise units would be refused only because others were quicker.
func mostAtOnce(state string, env []string, units int) int {
	// The directory may not exist yet, but it will be on the same volume.
	for ; filepath.Dir(state) != state; state = filepath.Dir(state) {
		if _, err := os.Stat(state); !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	free, err := disk.Free(state)
	if err != nil || free >= disk.ForApply+uint64(units)*block.Reserved {
		return 0
	}
	most := 1
	if free > disk.ForApply {
		most = max(1, int((free-disk.ForApply)/block.Reserved))
	}
	if wanted, err := strconv.Atoi(getenv(env, "TG_PARALLELISM")); err == nil && wanted > 0 && wanted <= most {
		return 0
	}
	return most
}

// onlyLackedSpace reports whether units failed, but each only because the stand-in refused it for lack of space.
func onlyLackedSpace(found []foundUnit, units []Unit, applies string) bool {
	lacked := false
	for _, f := range found {
		i := slices.IndexFunc(units, func(u Unit) bool { return u.Name == f.name })
		if i < 0 || units[i].Applied == Succeeded || units[i].Applied != Failed && f.report.Name != "" {
			// One that depends on a unit that failed isn't tried.
			continue
		}
		if err := readRecord(filepath.Join(applies, f.path, planFile)+recordSuffix, ""); err == nil || err.Error() != errNoSpace.Error() {
			return false
		}
		lacked = true
	}
	return lacked
}

var errScratch = errors.New("can't write to the scratch directory")

// ErrNoDirectory means that the directory to search doesn't exist, and that nothing else is wrong.
var ErrNoDirectory = errors.New("there is no such directory")

// UnsavedState returns the files under dir in which OpenTofu saved state that it couldn't save in the right place, whichever
// run it was. If there is an error too, there can be more of them.
func UnsavedState(dir string) ([]string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	var files []string
	var problems, missing error
	root := realPath(dir)
	searched := make(map[string]bool)
	var search func(dir string)
	search = func(dir string) {
		// WalkDir doesn't follow dir itself if it is a link.
		dir = realPath(dir)
		if searched[dir] {
			return
		}
		searched[dir] = true
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			switch {
			case errors.Is(err, fs.ErrNotExist) && path != dir:
				// Another run, such as a plan, has just deleted its own downloads.
			case errors.Is(err, fs.ErrNotExist) && path == root:
				missing = err
			case err != nil:
				// Go on with the rest.
				problems = errors.Join(problems, err)
			case !entry.IsDir() && entry.Name() == unsavedState:
				files = append(files, path)
			case entry.Name() == cacheDir && entry.Type()&fs.ModeSymlink != 0:
				// Terragrunt's cache can be on another volume.
				search(path)
			}
			return nil
		})
		problems = errors.Join(problems, err)
	}
	search(root)
	if missing != nil && problems == nil {
		problems = ErrNoDirectory
	}
	slices.Sort(files)
	return slices.Compact(files), errors.Join(problems, missing)
}

// whereStateIs says where to find a state that OpenTofu couldn't save. On a full disk, it leaves an empty or incomplete file
// behind and prints the state instead.
func whereStateIs(file string) string {
	var state map[string]json.RawMessage
	if text, err := os.ReadFile(file); err == nil && json.Unmarshal(text, &state) == nil && len(state) > 0 {
		return "It is in " + file
	}
	return "The file " + file + " is empty or damaged, so the state isn't in it. OpenTofu has probably printed the state, so look " +
		"in the log for it"
}

// blameBlocked marks every unit as failed that has a block, because nobody knows whether its state was saved. It returns false
// if it doesn't know the unit of a block.
func blameBlocked(found []foundUnit, units []Unit, blocks []block.Block, log io.Writer) bool {
	all := true
	for _, b := range blocks {
		fmt.Fprintf(log, "A state may not have been saved. If OpenTofu printed it, it is also in one of these files: %q\n", b.Outputs())
		i := -1
		if f := slices.IndexFunc(found, func(u foundUnit) bool { return u.path == b.Unit }); f >= 0 && b.Unit != "" {
			i = slices.IndexFunc(units, func(u Unit) bool { return u.Name == found[f].name })
		}
		if i < 0 {
			all = false
			continue
		}
		units[i].stateUnsaved("The state of this unit may not have been saved, because OpenTofu said so or didn't end normally. "+
			"If it printed the state, that is in one of these files, and in the log:\n%s\n"+
			"Compare the real resources with the state before the next apply, which could create resources a second time otherwise.\n",
			strings.Join(b.Outputs(), "\n"))
	}
	return all
}

// stateUnsaved marks a unit as failed, and puts the reason before its other errors.
func (u *Unit) stateUnsaved(format string, args ...any) {
	u.Applied, u.Unsaved = Failed, true
	u.ErrorText = fmt.Sprintf(format, args...) + u.ErrorText
}

// blameUnits marks every unit that has unsaved state as failed, whatever Terragrunt said. It returns false if it doesn't
// know which unit a file belongs to.
func blameUnits(found []foundUnit, units []Unit, unsaved []string, dir, applies string) bool {
	all := true
	for _, file := range unsaved {
		owner, length := "", -1
		for _, unit := range found {
			dirs := []string{filepath.Join(dir, unit.path)}
			if text, err := readFile(filepath.Join(applies, unit.path, planFile) + dirSuffix); err == nil {
				dirs = append(dirs, string(text))
			}
			for _, parent := range dirs {
				if within(parent, file) && len(parent) > length {
					owner, length = unit.name, len(parent)
				}
			}
		}
		i := slices.IndexFunc(units, func(u Unit) bool { return u.Name == owner })
		// The files of a unit in the working directory itself can't be told from those that belong to nobody.
		if length < 0 || i < 0 {
			all = false
			continue
		}
		units[i].stateUnsaved("OpenTofu couldn't save the state of this unit. %s\n"+
			"Recover it before the next apply, which could create resources a second time otherwise.\n", whereStateIs(file))
	}
	return all
}

// within reports whether path is dir or in it. It follows links.
func within(dir, path string) bool {
	relative, err := filepath.Rel(realPath(dir), realPath(path))
	return err == nil && filepath.IsLocal(relative)
}

// realPath follows links in the part of an absolute path that exists.
func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(realPath(parent), filepath.Base(path))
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
		if f.report.Result == Failed && strings.Contains(f.report.Cause, lockError) {
			unit.Lock = findLock(f.report.Cause)
			reason := "The state couldn't be locked"
			if unit.Lock != nil {
				reason = "The state is locked by " + unit.Lock.Holder
			}
			unit.ErrorText = reason + ", so this unit wasn't applied.\n" + unit.ErrorText
		}
		switch {
		case f.problem != "":
			unit.ErrorText = f.problem + "\n" + unit.ErrorText
		case f.report.Name == "" && reported:
			unit.ErrorText = "Terragrunt didn't report what happened to this unit.\n"
		case f.report.Result == Succeeded:
			// It also says so if an error was ignored, or if a setting kept it from running OpenTofu.
			if err := readRecord(filepath.Join(applies, f.path, planFile)+recordSuffix,
				"the unit wasn't applied by OpenTofu, although Terragrunt reported a success"); err != nil {
				unit.ErrorText += err.Error() + "\n"
			} else {
				unit.Applied = Succeeded
			}
		default:
			unit.Applied = f.report.Result
		}
		if !strings.Contains(unit.ErrorText, planError) {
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

// Lock is a lock that someone else holds.
type Lock struct {
	// Holder is a user and host name, so it is private.
	Holder string
}

// lockError is in every error about locking, whether someone holds the lock or the storage can't be used.
const lockError = "Error acquiring the state lock"

// findLock returns the lock that an error of OpenTofu is about, or nil if the error doesn't say that someone holds one.
func findLock(text string) *Lock {
	_, info, found := strings.Cut(text, lockError)
	if !found {
		return nil
	}
	if match := lockOwner.FindStringSubmatch(info); match != nil {
		return &Lock{Holder: match[1]}
	}
	return nil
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
func runApplies(ctx context.Context, cmd *exec.Cmd, scratch string, log io.Writer) (started bool, err error) {
	running, err := os.Create(filepath.Join(scratch, runningFile))
	if err != nil {
		return false, err
	}
	defer func() { _ = running.Close() }()
	// Without locks nobody could tell when the applies have ended.
	if err := errors.Join(flock(int(running.Fd()), syscall.LOCK_EX), flock(int(running.Fd()), syscall.LOCK_UN)); err != nil {
		return false, err
	}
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
		// Something may have killed it while OpenTofu was still busy, or while a stand-in was about to start it.
		if errors.Is(flock(int(running.Fd()), syscall.LOCK_EX|syscall.LOCK_NB), syscall.EWOULDBLOCK) {
			fmt.Fprintln(log, "Terragrunt ended while something was still being applied, so gruntled interrupts that and waits for it.")
		}
		waitForApplies(running, scratch, log)
	case <-ctx.Done():
		waitForApplies(running, scratch, log)
		_ = syscall.Kill(-group, syscall.SIGINT)
		select {
		case err = <-exited:
		case <-time.After(cleanupGrace):
			_ = syscall.Kill(-group, syscall.SIGKILL)
			err = <-exited
		}
	}
	process.KillGroup(group)
	return true, err
}

// waitForApplies stops the applies and returns once there are none, and none can start any more. If it can't do that or can't
// tell, it keeps trying, because returning early could cost a state.
func waitForApplies(running *os.File, scratch string, log io.Writer) {
	stopping := false
	last := ""
	report := func(problem string, err error) {
		if text := fmt.Sprintf("gruntled keeps trying, because it can't %s: %v", problem, err); text != last {
			fmt.Fprintln(log, text)
			last = text
		}
	}
	for ; ; time.Sleep(pollInterval) {
		if !stopping {
			if err := os.Remove(filepath.Join(scratch, permitFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				report("stop the applies", err)
				continue
			}
			stopping = true
		}
		// A stand-in takes the lock before it looks for the permit, so it can't slip through.
		err := flock(int(running.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			// Closing the file unlocks it too.
			_ = flock(int(running.Fd()), syscall.LOCK_UN)
			return
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			report("tell whether the applies have ended", err)
		}
	}
}

// flock locks and unlocks files. Tests replace it.
var flock = syscall.Flock

const pollInterval = 100 * time.Millisecond

// saveLostOutput adds to the log what OpenTofu printed when something had killed Terragrunt or the stand-in. It deletes the
// files that no block needs.
func saveLostOutput(blocks Blocks, applies string, log io.Writer) {
	outputs, err := block.Leftovers(blocks.State, blocks.RunID)
	if err != nil {
		fmt.Fprintln(log, err)
		return
	}
	for _, output := range outputs {
		if _, err := os.Lstat(filepath.Join(applies, filepath.Base(output.Outputs()[0])+forwardedSuffix)); err == nil {
			continue
		}
		complete := true
		for _, file := range output.Outputs() {
			text, err := readFile(file)
			if err == nil && len(text) > 0 {
				_, err = fmt.Fprintf(log, "Terragrunt or gruntled's part of an apply ended before OpenTofu did. OpenTofu printed all of this:\n%s\n", text)
			}
			complete = complete && err == nil
		}
		if _, err := os.Lstat(output.File()); complete && errors.Is(err, fs.ErrNotExist) {
			_ = output.Remove()
		}
	}
}
