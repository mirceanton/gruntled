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

	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/process"
)

// This file holds the stand-in's part of an apply. apply.go has the other one.

// applyContext is what the stand-in needs to know to run Terragrunt itself.
type applyContext struct {
	// Dir is the project's working directory. All paths are absolute.
	Dir, Downloads, Terragrunt string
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

func saveApplyContext(scratch, dir, downloads string, cmd *exec.Cmd) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	terragrunt, err := filepath.Abs(cmd.Path)
	if err != nil {
		return err
	}
	data, err := json.Marshal(applyContext{Dir: dir, Downloads: downloads, Terragrunt: terragrunt})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(scratch, contextFile), data, 0o600)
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

	record := func(error) error { return nil }
	applies := filepath.Join(scratch, appliesDir)
	maybeUnsaved := ""
	// Without this argument it is a hook that applies something, which says nothing about the unit.
	if last := len(args) - 1; last >= 0 && strings.HasPrefix(args[last], applies+string(filepath.Separator)) && filepath.Base(args[last]) == planFile {
		file := args[last]
		args = args[:last]
		maybeUnsaved = file + maybeSuffix
		record = func(problem error) error { return saveRecord(file+recordSuffix, problem) }
		unit, err := filepath.Rel(applies, filepath.Dir(file))
		if err == nil {
			err = checkApply(scratch, unit, file, args, stopped)
		}
		if err == nil && stopped() {
			err = errStopped
		}
		if err != nil {
			return errors.Join(err, record(err))
		}
	}
	if err := record(errors.New("OpenTofu was started, but nobody knows how it ended")); err != nil {
		return err
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	// Terragrunt may be gone before OpenTofu has saved its state, so writing to it must not be deadly either. Ignoring the
	// signal would do the same here, but OpenTofu and everything it runs would inherit that.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	cmd := exec.Command(tofu, append([]string{"apply"}, args...)...)
	cmd.Env = standInEnvironment()
	cmd.Stdin = os.Stdin
	// With pipes, OpenTofu would be killed by its next output if something killed only this process.
	stdout, err := newOutput(applies, os.Stdout)
	if err != nil {
		return errors.Join(err, record(err))
	}
	stderr, err := newOutput(applies, os.Stderr)
	if err != nil {
		return errors.Join(err, record(err))
	}
	cmd.Stdout, cmd.Stderr = stdout.file, stderr.file
	// This shares the lock, so gruntled waits for OpenTofu even without this process.
	cmd.ExtraFiles = []*os.File{running}
	// Nothing but this process may interrupt it, because a second interrupt makes it stop without saving its state.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// This file stays unless OpenTofu ends normally and doesn't say that it couldn't save its state.
	if maybeUnsaved == "" {
		maybeUnsaved = filepath.Join(applies, fmt.Sprintf("hook-%d-%d", os.Getpid(), time.Now().UnixNano())+maybeSuffix)
	}
	marker, err := os.OpenFile(maybeUnsaved, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			// Terragrunt can retry an apply by itself.
			err = errors.New("gruntled refused to apply this unit: its state may not have been saved a moment ago")
		}
		return errors.Join(err, record(err))
	}
	_ = marker.Close()
	if err := cmd.Start(); err != nil {
		return errors.Join(err, record(err), os.Remove(maybeUnsaved))
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	interrupted := false
	for {
		select {
		case <-exited: //nolint:errcheck // ProcessState says more.
			process.KillGroup(cmd.Process.Pid)
			if savedState(cmd.ProcessState, applies, stdout.file.Name(), stderr.file.Name()) {
				_ = os.Remove(maybeUnsaved)
			}
			stdout.finish()
			stderr.finish()
			var problem error
			if !cmd.ProcessState.Success() {
				problem = fmt.Errorf("OpenTofu's apply failed: %s", cmd.ProcessState)
			}
			err := record(problem)
			// OpenTofu can leave a process behind that shares the lock too. This unlocks it for all of them.
			_ = flock(int(running.Fd()), syscall.LOCK_UN)
			if err != nil {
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
		}
	}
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
	for _, file := range output {
		text, err := os.ReadFile(file)
		if err != nil || slices.ContainsFunc(lostState, func(problem string) bool { return bytes.Contains(text, []byte(problem)) }) {
			return false
		}
	}
	return true
}

// printed is a file that OpenTofu prints to. What is in there is forwarded to Terragrunt.
type printed struct {
	file, reader *os.File
	to           io.Writer
	// lost is true if Terragrunt didn't take everything.
	lost bool
}

const outputPrefix = "output-"

func newOutput(applies string, to io.Writer) (*printed, error) {
	file, err := os.CreateTemp(applies, outputPrefix)
	if err != nil {
		return nil, err
	}
	reader, err := os.Open(file.Name())
	return &printed{file: file, reader: reader, to: to}, err
}

// forward copies what is new. Nobody has to read it.
func (o *printed) forward() {
	if _, err := io.Copy(o.to, o.reader); err != nil {
		o.lost = true
	}
}

// finish forwards the rest and deletes the file, unless Terragrunt is gone. saveLostOutput needs it then.
func (o *printed) finish() {
	o.forward()
	if !o.lost {
		_ = os.Remove(o.file.Name())
	}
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
