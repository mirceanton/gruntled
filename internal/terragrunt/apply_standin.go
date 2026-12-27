package terragrunt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/process"
)

// This file holds the stand-in's part of an apply. apply.go has the other one.

// applyContext is what the stand-in needs to know to run Terragrunt itself, and to block other applies.
type applyContext struct {
	// Dir is the project's working directory. All paths are absolute.
	Dir, Downloads, Terragrunt string
	Blocks                     Blocks
}

const contextFile = "context.json"

// handedOver starts the names of variables that hold a copy of Terragrunt's own environment. The stand-in's environment has
// the inputs and credentials of a unit instead. The copy isn't in a file, because it has credentials and a file could stay
// after gruntled was killed. Each variable has its own copy, because Linux limits the size of a single one.
const handedOver = "GRUNTLED_APPLY_ENV_"

// handOver returns env with a copy of itself.
func handOver(env []string) []string {
	env = slices.Clone(env)
	for i, variable := range env {
		env = append(env, handedOver+strconv.Itoa(i)+"="+variable)
	}
	return env
}

// takeOver returns the environment that was copied, in the same order.
func takeOver(env []string) []string {
	copies := make(map[int]string)
	for _, variable := range env {
		if rest, found := strings.CutPrefix(variable, handedOver); found {
			number, original, _ := strings.Cut(rest, "=")
			if i, err := strconv.Atoi(number); err == nil {
				copies[i] = original
			}
		}
	}
	original := []string{}
	for _, i := range slices.Sorted(maps.Keys(copies)) {
		original = append(original, copies[i])
	}
	return original
}

func withoutHandedOver(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(variable string) bool { return strings.HasPrefix(variable, handedOver) })
}

func saveApplyContext(scratch, dir, downloads string, blocks Blocks, cmd *exec.Cmd) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	terragrunt, err := filepath.Abs(cmd.Path)
	if err != nil {
		return err
	}
	data, err := json.Marshal(applyContext{Dir: dir, Downloads: downloads, Terragrunt: terragrunt, Blocks: blocks})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(scratch, contextFile), data, 0o600)
}

func readApplyContext(scratch string) (applyContext, error) {
	var project applyContext
	data, err := os.ReadFile(filepath.Join(scratch, contextFile))
	if err == nil {
		err = json.Unmarshal(data, &project)
	}
	return project, err
}

// runApply refuses an apply that isn't safe or can't be complete, runs OpenTofu and records how that ended. It then exits
// like OpenTofu. It returns only if OpenTofu didn't run, or if its result couldn't be recorded.
func runApply(scratch, tofu string, args []string) error {
	running, err := os.Open(filepath.Join(scratch, runningFile))
	if errors.Is(err, fs.ErrNotExist) {
		// A hook does this during a plan.
		return syscall.Exec(tofu, append([]string{tofu, "apply"}, args...), standInEnvironment())
	}
	if err != nil {
		return err
	}
	if err := flock(int(running.Fd()), syscall.LOCK_SH); err != nil {
		return err
	}
	stopped := func() bool {
		_, err := os.Stat(filepath.Join(scratch, permitFile))
		return errors.Is(err, fs.ErrNotExist)
	}
	errStopped := errors.New("gruntled is stopping, so it starts no more applies")
	if stopped() {
		return errStopped
	}
	project, err := readApplyContext(scratch)
	if err != nil {
		return err
	}
	record := func(error) error { return nil }
	applies := filepath.Join(scratch, appliesDir)
	about := block.Block{RunID: project.Blocks.RunID, Dir: project.Dir}
	// Without this argument it is a hook that applies something, which says nothing about the unit.
	last := len(args) - 1
	isUnit := last >= 0 && strings.HasPrefix(args[last], applies+string(filepath.Separator)) && filepath.Base(args[last]) == planFile
	if isUnit {
		file := args[last]
		args = args[:last]
		record = func(problem error) error { return saveRecord(file+recordSuffix, problem) }
		about.Unit, err = filepath.Rel(applies, filepath.Dir(file))
		if err == nil {
			err = checkApply(scratch, about.Unit, file, args, stopped)
		}
		if err == nil && stopped() {
			err = errStopped
		}
		if err != nil {
			return errors.Join(err, record(err))
		}
		// The last value of an argument counts, also if TF_CLI_ARGS has it too. See approve.
		args = append(args, "-auto-approve=false", "-input=true", "-json=false")
	}
	if err := record(errors.New("OpenTofu was started, but nobody knows how it ended")); err != nil {
		return err
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	// Terragrunt may be gone before OpenTofu has saved its state, so writing to it must not be deadly either. Ignoring the
	// signal would do the same here, but OpenTofu and everything it runs would inherit that.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	pending, err := block.Prepare(project.Blocks.State, about)
	if err != nil {
		err = fmt.Errorf("gruntled refused to apply this, because it couldn't record that a state may not be saved: %w", err)
		return errors.Join(err, record(err))
	}
	cmd := exec.Command(tofu, append([]string{"apply"}, args...)...)
	cmd.Env = standInEnvironment()
	// With pipes, OpenTofu would be killed by its next output if something killed only this process.
	stdout, err := follow(pending.Stdout, os.Stdout)
	if err != nil {
		return errors.Join(err, record(err))
	}
	stderr, err := follow(pending.Stderr, os.Stderr)
	if err != nil {
		return errors.Join(err, record(err))
	}
	cmd.Stdout, cmd.Stderr = stdout.file, stderr.file
	// This shares the lock, so gruntled waits for OpenTofu even without this process.
	cmd.ExtraFiles = []*os.File{running}
	// Nothing but this process may interrupt it, because a second interrupt makes it stop without saving its state.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var answer io.WriteCloser
	if isUnit {
		// OpenTofu's inputs come from Terragrunt. With input enabled, it would ask for those that are missing.
		cmd.Env = append(cmd.Env, "TF_INPUT=0")
		if answer, err = cmd.StdinPipe(); err != nil {
			return errors.Join(err, record(err))
		}
	} else {
		// A hook may not ask, so there is no later point for this.
		cmd.Stdin = os.Stdin
		if err := errors.Join(mayStart(project, about, scratch, stopped), pending.Start()); err != nil {
			return errors.Join(err, pending.Finish(true, false))
		}
	}
	if err := cmd.Start(); err != nil {
		return errors.Join(err, record(err), pending.Finish(true, false))
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	interrupted := false
	var refused error
	// approve answers OpenTofu's question whether to apply its plan. That is the only point after it has locked the state, and
	// before it changes anything. An earlier apply that held the lock may have failed to save its state in the meantime.
	approve := func(answer io.WriteCloser) {
		refused = mayStart(project, about, scratch, func() bool {
			select {
			case <-signals:
				interrupted = true
				_ = cmd.Process.Signal(syscall.SIGINT)
			default:
			}
			return interrupted || stopped()
		})
		if refused == nil {
			refused = pending.Start()
		}
		if refused == nil {
			_, _ = io.WriteString(answer, "yes\n")
		}
		// OpenTofu gives up without an answer.
		_ = answer.Close()
	}
	for {
		select {
		case <-exited: //nolint:errcheck // ProcessState says more.
			process.KillGroup(cmd.Process.Pid)
			saved := savedState(cmd.ProcessState, filepath.Dir(stdout.file.Name()), stdout.file.Name(), stderr.file.Name())
			if !pending.Started() && !saysStateIsLost(stdout.file.Name(), stderr.file.Name()) {
				// It can't have changed anything yet.
				saved = true
			}
			forwarded := stdout.finish() && stderr.finish()
			if forwarded && !saved {
				// Otherwise gruntled adds the output to its log, see saveLostOutput.
				_ = os.WriteFile(filepath.Join(applies, filepath.Base(stdout.file.Name())+forwardedSuffix), nil, 0o600)
			}
			problem := refused
			if problem == nil && !cmd.ProcessState.Success() {
				problem = fmt.Errorf("OpenTofu's apply failed: %s", cmd.ProcessState)
			}
			err := errors.Join(record(problem), pending.Finish(saved, !forwarded))
			// OpenTofu can leave a process behind that shares the lock too. This unlocks it for all of them.
			_ = flock(int(running.Fd()), syscall.LOCK_UN)
			if err := errors.Join(refused, err); err != nil {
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
			stdout.forward()
			stderr.forward()
			if !interrupted && stopped() {
				_ = cmd.Process.Signal(syscall.SIGINT)
				interrupted = true
			}
			if answer == nil {
				continue
			}
			switch free, err := disk.Free(filepath.Dir(stdout.file.Name())); {
			case interrupted:
				_ = answer.Close()
				answer = nil
			case asksForApproval(stdout.file.Name()):
				approve(answer)
				answer = nil
			case err == nil && free < disk.Low:
				// The question may be missing from the output, and then nobody would ever answer it.
				refused = errNoSpace
				_ = answer.Close()
				answer = nil
			}
		}
	}
}

// question is what OpenTofu prints before it waits for an answer.
const question = "Only 'yes' will be accepted to approve."

// asksForApproval reports whether OpenTofu waits for an answer. A plan can contain the same text. Then the answer comes a
// moment too early, but the state is already locked by then.
func asksForApproval(output string) bool {
	text, err := os.ReadFile(output)
	if err != nil {
		return false
	}
	_, rest, found := bytes.Cut(text, []byte(question))
	return found && bytes.Contains(rest, []byte("Enter a value:"))
}

// reserve is how much space must be left to start an apply. An unsaved state and what OpenTofu prints must fit in it.
const reserve = 16 << 20

var errNoSpace = errors.New("gruntled refused to apply this, because there is too little space to keep a state that can't be saved")

// mayStart returns an error if nothing must be applied now, because an earlier apply may not have saved its state or because
// this one's could be lost. If the same unit is still being applied by another run, it waits for the end of that.
func mayStart(project applyContext, about block.Block, scratch string, stopped func() bool) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	for _, dir := range []string{dir, scratch, project.Blocks.State} {
		if free, err := disk.Free(dir); err != nil || free < reserve {
			return errNoSpace
		}
	}
	for ; ; time.Sleep(pollInterval) {
		blocks, err := block.List(project.Blocks.State)
		if err != nil {
			return fmt.Errorf("gruntled refused to apply this, because it can't tell whether applies are blocked: %w", err)
		}
		wait := false
		for _, other := range blocks {
			if !other.Running {
				return errors.New("gruntled refused to apply this, because another apply may not have saved its state a moment ago")
			}
			// OpenTofu releases the lock before gruntled knows whether it could save the state.
			wait = wait || about.Unit != "" && other.Unit == about.Unit
		}
		if !wait {
			break
		}
		if stopped() {
			return errors.New("gruntled is stopping, so it starts no more applies")
		}
	}
	files, err := UnsavedState(project.Dir)
	if len(files) > 0 {
		return fmt.Errorf("gruntled refused to apply this: an earlier apply couldn't save its state, which is in %s", strings.Join(files, ", "))
	}
	if err != nil {
		return fmt.Errorf("gruntled refused to apply this, because it can't tell whether an earlier apply saved its state: %w", err)
	}
	return nil
}

// lostState is what OpenTofu prints if it couldn't save its state, or was interrupted twice and didn't try.
var lostState = []string{"Failed to save state", "Failed to persist state", "Two interrupts received"}

// savedState reports whether an apply is known to have saved its state. An apply that failed usually has, and then it exits
// with 1 and says nothing about its state. On a full disk, what it said may be missing. output is what it printed, in dir.
func savedState(process *os.ProcessState, dir string, output ...string) bool {
	if process.Success() {
		return true
	}
	if free, err := disk.Free(dir); process.ExitCode() != 1 || err != nil || free < disk.Low {
		return false
	}
	return !saysStateIsLost(output...)
}

// saysStateIsLost also returns true if it can't tell.
func saysStateIsLost(output ...string) bool {
	return slices.ContainsFunc(output, func(file string) bool {
		text, err := os.ReadFile(file)
		return err != nil || slices.ContainsFunc(lostState, func(problem string) bool { return bytes.Contains(text, []byte(problem)) })
	})
}

// printed is a file that OpenTofu prints to. What is in there is forwarded to Terragrunt.
type printed struct {
	file, reader *os.File
	to           io.Writer
	// lost is true if Terragrunt didn't take everything.
	lost bool
}

// forwardedSuffix makes the name of a file in scratch that says that an output was forwarded.
const forwardedSuffix = ".forwarded"

func follow(file *os.File, to io.Writer) (*printed, error) {
	reader, err := os.Open(file.Name())
	return &printed{file: file, reader: reader, to: to}, err
}

// forward copies what is new. Nobody has to read it.
func (o *printed) forward() {
	if _, err := io.Copy(o.to, o.reader); err != nil {
		o.lost = true
	}
}

// finish forwards the rest and reports whether Terragrunt took everything.
func (o *printed) finish() bool {
	o.forward()
	return !o.lost
}

// checkApply returns an error if a unit must not be applied. It runs in the directory that OpenTofu runs in, and saves that
// next to file. It gives up when stopped returns true.
func checkApply(scratch, unit, file string, args []string, stopped func() bool) error {
	if err := checkApplyArguments(nil, args); err != nil {
		return fmt.Errorf("gruntled refused to apply this unit: %w", err)
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := replaceFile(file+dirSuffix, dir); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, unsavedState)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("gruntled refused to apply this unit: an earlier apply couldn't save its state, which is in %s",
			filepath.Join(dir, unsavedState))
	}
	if err := checkStateLocation(dir); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil && !stopped() {
			time.Sleep(pollInterval)
		}
		cancel()
	}()
	return checkMocks(ctx, scratch, unit)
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
		"so configure a backend for it, and for every workspace")
	absolute := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(dir, path)
	}
	data := os.Getenv("TF_DATA_DIR")
	if data == "" {
		data = ".terraform"
	}
	text, err := os.ReadFile(filepath.Join(absolute(data), "terraform.tfstate"))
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
	switch saved.Backend.Type {
	case "inmem":
		return inCache
	case "local":
	default:
		return nil
	}
	var config struct {
		Path      string
		Workspace string `json:"workspace_dir"`
	}
	if err := json.Unmarshal(saved.Backend.Config, &config); err != nil {
		return inCache
	}
	// A hook can select a workspace too, and then OpenTofu keeps its name in this file.
	workspace := os.Getenv("TF_WORKSPACE")
	if workspace == "" {
		text, err := os.ReadFile(filepath.Join(absolute(data), "environment"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return inCache
		}
		workspace = strings.TrimSpace(string(text))
	}
	// Without a setting, both are relative and so in the cache.
	path := config.Path
	if workspace != "" && workspace != "default" {
		path = config.Workspace
	}
	if path == "" || inCacheDir(absolute(path)) || inCacheDir(realPath(absolute(path))) {
		return inCache
	}
	return nil
}

func inCacheDir(path string) bool {
	return slices.Contains(strings.Split(path, string(filepath.Separator)), cacheDir)
}
