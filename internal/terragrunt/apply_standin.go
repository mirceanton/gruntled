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

// runApply refuses an apply that isn't safe or can't be complete, runs OpenTofu and saves how that ended. It then exits like
// OpenTofu. It returns only if OpenTofu didn't run, if it ran but wasn't allowed to change anything, or if it can't be saved how
// it ended.
//
// It does the same for any other command that may change a state. Those come from hooks, and can run during a plan too.
func runApply(scratch, tofu string, command []string) error {
	running, err := os.Open(filepath.Join(scratch, runningFile))
	planning := errors.Is(err, fs.ErrNotExist)
	if planning {
		err = nil
	}
	if err != nil {
		return err
	}
	// OpenTofu shares these locks. So gruntled waits for it even without this process, and so do other applies of the unit.
	var shared []*os.File
	if !planning {
		if err := flock(int(running.Fd()), syscall.LOCK_SH); err != nil {
			return err
		}
		shared = append(shared, running)
	}
	stopped := func() bool {
		if planning {
			// Nobody waits for the end of a plan.
			return false
		}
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
	saveResult := func(error) error { return nil }
	applies := filepath.Join(scratch, appliesDir)
	about := block.Block{RunID: project.Blocks.RunID, Dir: project.Dir}
	args := command[1:]
	// Without this argument it is a hook that applies something, which says nothing about the unit.
	last := len(args) - 1
	isUnit := command[0] == "apply" && last >= 0 && strings.HasPrefix(args[last], applies+string(filepath.Separator)) && filepath.Base(args[last]) == planFile
	if isUnit {
		file := args[last]
		args = args[:last]
		saveResult = func(problem error) error { return saveRecord(file+recordSuffix, problem) }
		about.Unit, err = filepath.Rel(applies, filepath.Dir(file))
		if err == nil {
			err = checkApply(scratch, about.Unit, file, args, stopped)
		}
		if err == nil && stopped() {
			err = errStopped
		}
		if err != nil {
			return errors.Join(err, saveResult(err))
		}
		// The last value of an argument counts, also if TF_CLI_ARGS has it too. See approve.
		args = append(args, "-auto-approve=false", "-input=true", "-json=false")
		command = append([]string{"apply"}, args...)
	}
	if err := saveResult(errors.New("OpenTofu was started, but nobody knows how it ended")); err != nil {
		return err
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	// Terragrunt may be gone before OpenTofu has saved its state, so writing to it must not be deadly either. Ignoring the
	// signal would do the same here, but OpenTofu and everything it runs would inherit that.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	journal := project.Blocks.journal()
	// begin records that OpenTofu may change something from now on, whatever happens to this process.
	begin := func(pending *block.Pending) error {
		if err := journal.Applies(); err != nil {
			return fmt.Errorf("gruntled refused to apply this, because it couldn't record that it starts: %w", err)
		}
		return pending.Start()
	}
	pending, err := block.Prepare(project.Blocks.State, about)
	if errors.Is(err, syscall.ENOSPC) {
		err = errNoSpace
	} else if err != nil {
		err = fmt.Errorf("gruntled refused to apply this, because it couldn't record that a state may not be saved: %w", err)
	}
	if err != nil {
		return errors.Join(err, saveResult(err))
	}
	finish := func(saved, keepOutput bool) error {
		if err := pending.Finish(saved, keepOutput); err != nil || !saved {
			return err
		}
		// The state is saved, so the unit hasn't failed. But the journal can't prove it now, so the end of the run blocks applies. Only the
		// log can say why.
		if err := journal.Saved(); err != nil {
			fmt.Fprintf(os.Stderr, "gruntled couldn't record that this state is saved, so applies are blocked although it is: %v\n", err)
		}
		return nil
	}
	if isUnit {
		unit, err := lockUnit(project.Blocks.State, about.Unit)
		if err != nil {
			return errors.Join(err, saveResult(err), pending.Finish(true, false))
		}
		shared = append(shared, unit)
		withPermit(stopped, func(ctx context.Context) { clearLeftLocks(ctx, tofu, about.Unit, project.Blocks.Left, os.Stderr) })
	}
	cmd := exec.Command(tofu, command...)
	cmd.Env = standInEnvironment()
	// With pipes, OpenTofu would be killed by its next output if something killed only this process.
	stdout, err := follow(pending.Stdout, os.Stdout)
	if err != nil {
		return errors.Join(err, saveResult(err))
	}
	stderr, err := follow(pending.Stderr, os.Stderr)
	if err != nil {
		return errors.Join(err, saveResult(err))
	}
	cmd.Stdout, cmd.Stderr = stdout.file, stderr.file
	cmd.ExtraFiles = shared
	// Nothing but this process may interrupt it, because a second interrupt makes it stop without saving its state. During a plan, it has
	// to end with everything else of that, so the interrupt comes from gruntled itself.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: !planning}
	interrupt := func() {
		if !planning {
			_ = cmd.Process.Signal(syscall.SIGINT)
		}
	}
	var answer io.WriteCloser
	if isUnit {
		// OpenTofu's inputs come from Terragrunt. With input enabled, it would ask for those that are missing.
		cmd.Env = append(cmd.Env, "TF_INPUT=0")
		if answer, err = cmd.StdinPipe(); err != nil {
			return errors.Join(err, saveResult(err))
		}
	} else {
		// A hook may not ask, so there is no later point for this.
		cmd.Stdin = os.Stdin
		if err := mayStart(project, about, scratch, stopped); err != nil {
			return errors.Join(err, pending.Finish(true, false))
		}
		if err := begin(pending); err != nil {
			return errors.Join(err, finish(true, false))
		}
		// This has to be the last thing before the start.
		if stopped() {
			return errors.Join(errStopped, finish(true, false))
		}
	}
	started := time.Now()
	if err := cmd.Start(); err != nil {
		return errors.Join(err, saveResult(err), finish(true, false))
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	interrupted := false
	var refused error
	// printing is when OpenTofu had printed something for the first time. It plans only once it has the lock.
	var printing time.Time
	// approve answers OpenTofu's question whether to apply its plan. That is the only point after it has locked the state, and
	// before it changes anything. An earlier apply that held the lock may have failed to save its state in the meantime.
	approve := func(answer io.WriteCloser) {
		if project.Blocks.Journal {
			withPermit(stopped, func(ctx context.Context) {
				if id := ownLock(ctx, tofu, project.Blocks.Identity, started, printing); id != "" {
					// Without this, the lock only stays if gruntled is killed before the answer.
					_ = journal.Locked(block.Lock{Unit: about.Unit, ID: id})
				}
			})
		}
		stopping := func() bool {
			select {
			case <-signals:
				interrupted = true
				interrupt()
			default:
			}
			return interrupted || stopped()
		}
		refused = mayStart(project, about, scratch, stopping)
		if refused == nil {
			refused = begin(pending)
		}
		// This has to be the last thing before the answer, because everything before it takes time. OpenTofu then ends without a change.
		if refused == nil && stopping() {
			refused = errStopped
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
			if !planning {
				process.KillGroup(cmd.Process.Pid)
			}
			saved := savedState(cmd.ProcessState, filepath.Dir(stdout.file.Name()), stdout.file.Name(), stderr.file.Name())
			// An error can also mean something else for commands that gruntled doesn't know.
			saved = saved && (cmd.ProcessState.Success() || saysIfStateIsLost(command))
			if !pending.Started() {
				// It can't have changed anything yet, so output that can't be read is no reason to think so.
				lost, _ := saysStateIsLost(stdout.file.Name(), stderr.file.Name())
				saved = !lost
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
			err := errors.Join(saveResult(problem), finish(saved, !forwarded))
			// OpenTofu can leave a process behind that shares the locks too. This unlocks them for all of them. The one that gruntled
			// waits for comes last.
			for _, file := range slices.Backward(shared) {
				_ = flock(int(file.Fd()), syscall.LOCK_UN)
			}
			if err := errors.Join(refused, err); err != nil {
				return err
			}
			if !cmd.ProcessState.Exited() {
				os.Exit(1)
			}
			os.Exit(cmd.ProcessState.ExitCode())
		case <-signals:
			if !interrupted {
				interrupt()
			}
			interrupted = true
		case <-time.After(pollInterval):
			stdout.forward()
			stderr.forward()
			if info, err := stdout.file.Stat(); printing.IsZero() && err == nil && info.Size() > 0 {
				printing = time.Now()
			}
			if !interrupted && stopped() {
				interrupt()
				interrupted = true
			}
			if answer == nil {
				continue
			}
			free, err := disk.Free(filepath.Dir(stdout.file.Name()))
			asks, askErr := asksForApproval(stdout.file.Name())
			switch {
			case interrupted:
				_ = answer.Close()
				answer = nil
			case askErr != nil:
				// Nobody would ever answer, and OpenTofu would hold the lock of the state for as long.
				refused = fmt.Errorf("gruntled refused to apply this, because it can't read what OpenTofu prints: %w", askErr)
				_ = answer.Close()
				answer = nil
			case asks:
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
func asksForApproval(output string) (bool, error) {
	text, err := os.ReadFile(output)
	_, rest, found := bytes.Cut(text, []byte(question))
	return found && bytes.Contains(rest, []byte("Enter a value:")), err
}

// lockUnit returns an error if another run is applying the unit and the state's own lock doesn't keep the two apart. The plan
// would be made while the other one changes things, and applying it could create resources twice. Otherwise it returns a file
// that keeps others away. It runs in the directory that OpenTofu runs in.
func lockUnit(state, unit string) (*os.File, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	file, err := block.LockUnit(state, unit, locksState(dir))
	if errors.Is(err, block.ErrInUse) {
		return nil, errors.New("gruntled refused to apply this, because another run is applying the same unit and the backend of one of them " +
			"isn't known to lock the state. So the plan could be outdated before it is applied. The next attempt makes a new one. If this " +
			"goes on although nothing else is being applied, a process that a killed apply left behind is still running. Stop that first")
	}
	if err != nil {
		return nil, fmt.Errorf("gruntled refused to apply this, because it can't tell whether another run is applying the same unit: %w", err)
	}
	return file, nil
}

// locksState reports whether a unit's backend is known to lock the state. dir is where OpenTofu runs.
func locksState(dir string) bool {
	backend, err := readBackend(dir)
	if err != nil {
		return false
	}
	switch backend.Type {
	case "local", "azurerm", "gcs", "kubernetes", "pg":
		return true
	case "s3":
		var config struct {
			Lockfile bool   `json:"use_lockfile"`
			Table    string `json:"dynamodb_table"`
		}
		return json.Unmarshal(backend.Config, &config) == nil && (config.Lockfile || config.Table != "")
	default:
		return false
	}
}

var errNoSpace = errors.New("gruntled refused to apply this, because there is too little space to keep a state that can't be saved")

// mayStart returns an error if nothing must be applied now, because an earlier apply may not have saved its state or because
// this one's could be lost. If the same unit is still being applied by another run, it waits for the end of that.
func mayStart(project applyContext, about block.Block, scratch string, stopped func() bool) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	for _, dir := range []string{dir, scratch, project.Blocks.State} {
		if free, err := disk.Free(dir); err != nil || free < disk.ForApply {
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

// savedState reports whether an apply is known to have saved its state. An apply that failed usually has, and then it exits
// with 1 and says nothing about its state. On a full disk, what it said may be missing. output is what it printed, in dir.
func savedState(process *os.ProcessState, dir string, output ...string) bool {
	if process.Success() {
		return true
	}
	if free, err := disk.Free(dir); process.ExitCode() != 1 || err != nil || free < disk.Low {
		return false
	}
	lost, err := saysStateIsLost(output...)
	return !lost && err == nil
}

// saysStateIsLost returns an error if there can be more output than it could read.
func saysStateIsLost(output ...string) (lost bool, problems error) {
	for _, file := range output {
		text, err := os.ReadFile(file)
		problems = errors.Join(problems, err)
		lost = lost || block.SaysLost(text)
	}
	return lost, problems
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
	if err := checkUnitFile(scratch, unit); err != nil {
		return err
	}
	if err := checkStateLocation(dir); err != nil {
		return err
	}
	withPermit(stopped, func(ctx context.Context) { err = checkMocks(ctx, scratch, unit) })
	return err
}

// checkUnitFile returns an error if a unit has no unit file that gruntled looks for. Since version 1.2.3, Terragrunt also runs those with a
// terragrunt.hcl.json. gruntled doesn't show their plans, so it must not apply them either.
func checkUnitFile(scratch, unit string) error {
	project, err := readApplyContext(scratch)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(project.Dir, unit, unitFile)); err != nil {
		return fmt.Errorf("gruntled refused to apply this unit: it has no %s, and gruntled doesn't support other unit files", unitFile)
	}
	return nil
}

// withPermit calls do with a context that is cancelled once stopped returns true.
func withPermit(stopped func() bool, do func(context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil && !stopped() {
			time.Sleep(pollInterval)
		}
		cancel()
	}()
	do(ctx)
}

// saysIfStateIsLost reports whether an ordinary error of a command is known to leave no unsaved state behind, unless OpenTofu says so in a
// way that gruntled knows. The ones that only edit a state have created nothing that could be missing in it.
func saysIfStateIsLost(command []string) bool {
	command = withoutFlags(command)
	return len(command) > 0 && slices.Contains([]string{"apply", "destroy", "import", "init", "refresh", "state", "taint", "untaint", "workspace"}, command[0])
}

func withoutFlags(args []string) []string {
	return slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return strings.HasPrefix(arg, "-") })
}

// mayChangeState reports whether a command of OpenTofu can create or change something, or move a state. One that isn't known can.
func mayChangeState(args []string) bool {
	command := withoutFlags(args)
	if len(command) == 0 {
		return false
	}
	reads := func(commands ...string) bool { return len(command) > 1 && slices.Contains(commands, command[1]) }
	switch command[0] {
	case "console", "fmt", "force-unlock", "get", "graph", "login", "logout", "metadata", "modules", "output", "plan", "providers",
		"show", "validate", "version":
		return false
	case "state":
		return !reads("list", "pull", "show")
	case "workspace":
		return !reads("list", "select", "show")
	case "init":
		// These move a state to another backend. Without them, OpenTofu refuses to, because nobody can answer its question.
		all := strings.Join(append(slices.Clone(args), os.Getenv("TF_CLI_ARGS"), os.Getenv("TF_CLI_ARGS_init")), " ")
		return strings.Contains(all, "migrate-state") || strings.Contains(all, "force-copy")
	}
	return true
}

// unsavedState is the file in which OpenTofu keeps state that it couldn't save.
const unsavedState = block.StateFile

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
	backend, err := readBackend(dir)
	if err != nil || backend.Type == "" {
		return inCache
	}
	switch backend.Type {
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
	if err := json.Unmarshal(backend.Config, &config); err != nil {
		return inCache
	}
	// A hook can select a workspace too, and then OpenTofu keeps its name in this file.
	workspace := os.Getenv("TF_WORKSPACE")
	if workspace == "" {
		text, err := os.ReadFile(filepath.Join(dataDir(dir), "environment"))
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

// backend is what OpenTofu saved about the place where a unit's state is stored.
type backend struct {
	Type   string
	Config json.RawMessage
}

func readBackend(dir string) (backend, error) {
	var saved struct{ Backend backend }
	text, err := os.ReadFile(filepath.Join(dataDir(dir), "terraform.tfstate"))
	if err == nil {
		err = json.Unmarshal(text, &saved)
	}
	return saved.Backend, err
}

// dataDir returns the directory in which OpenTofu keeps what it needs to run in dir.
func dataDir(dir string) string {
	data := os.Getenv("TF_DATA_DIR")
	if data == "" {
		data = ".terraform"
	}
	if filepath.IsAbs(data) {
		return data
	}
	return filepath.Join(dir, data)
}

func inCacheDir(path string) bool {
	return slices.Contains(strings.Split(path, string(filepath.Separator)), cacheDir)
}
