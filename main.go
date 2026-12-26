// Command gruntled runs Terragrunt over every unit of a project and reports what happened to each one.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// workingDir is where Terragrunt runs, relative to the root of the repo.
const workingDir = "infrastructure"

func main() {
	full, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "gruntled:", err)
		fmt.Fprintln(os.Stderr, "usage: gruntled plan [--output full]")
		os.Exit(1)
	}
	// Never restore the default handling: a second signal must not stop the cleanup after the first.
	ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	ok, err := plan(ctx, os.Stdout, full)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gruntled:", err)
	}
	if err != nil || !ok {
		os.Exit(1)
	}
}

// parseArgs reports whether to print private output. In CI that has to be requested.
func parseArgs(args []string) (full bool, err error) {
	if len(args) == 0 || args[0] != "plan" {
		return false, errors.New("the command must be plan")
	}
	flags := flag.NewFlagSet("plan", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	output := flags.String("output", "", "")
	if err := flags.Parse(args[1:]); err != nil {
		return false, err
	}
	if flags.NArg() > 0 {
		return false, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	switch *output {
	case "full":
		return true, nil
	case "":
		ci := os.Getenv("CI")
		return ci == "" || ci == "false", nil
	default:
		return false, fmt.Errorf("--output must be full, not %q", *output)
	}
}

// plan plans every unit, saves the results in a new run directory and prints them. It reports whether every unit was
// planned. Only the public summary is printed unless full is set.
func plan(ctx context.Context, w io.Writer, full bool) (bool, error) {
	results, err := resultsDir()
	if err != nil {
		return false, err
	}
	// Terragrunt creates files in the repo, so this must come first.
	commit := git.Commit(ctx, ".")
	run, err := store.Start(results, "plan", commit, time.Now())
	if err != nil {
		return false, err
	}

	units, tools, err := planAll(ctx, run)
	summary := result.Summarise(run.ID, "plan", commit, tools, result.Classify(units))
	complete := summary.Result == result.Complete
	status := store.Failed
	switch {
	case ctx.Err() != nil:
		status, err = store.Interrupted, errors.New("interrupted")
	case err != nil:
		err = fmt.Errorf("%w (details are in private/log.txt of run %s)", err, run.ID)
	default:
		err = save(run, units, summary)
		if err == nil && complete {
			status = store.Succeeded
		}
	}
	if err := errors.Join(err, run.Finish(status, time.Now())); err != nil {
		return false, err
	}

	if full {
		printPrivate(w, units)
	}
	if err := printSummary(w, summary); err != nil {
		return false, err
	}
	if full {
		fmt.Fprintf(w, "\nSaved in %s\n", run.Dir)
	}
	return complete, nil
}

// planAll plans every unit and saves the log. It deletes everything else Terragrunt wrote for the run.
func planAll(ctx context.Context, run *store.Run) (units []terragrunt.Unit, tools terragrunt.Versions, err error) {
	base, err := filepath.Abs(envOr("GRUNTLED_SCRATCH_DIR", os.TempDir()))
	if err != nil {
		return nil, tools, err
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, tools, err
	}
	// Plan JSON holds sensitive values in plain text, so it must not outlive this function.
	scratch := filepath.Join(base, run.ID)
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return nil, tools, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratch)) }()

	log, err := os.Create(filepath.Join(scratch, "log.txt"))
	if err != nil {
		return nil, tools, err
	}
	defer func() {
		text, readErr := os.ReadFile(log.Name())
		if readErr == nil {
			readErr = run.Save("private/log.txt", text)
		}
		err = errors.Join(err, readErr, log.Close())
	}()
	if tools, err = terragrunt.ToolVersions(ctx, workingDir, log); err != nil {
		return nil, tools, err
	}
	units, err = terragrunt.PlanAll(ctx, workingDir, scratch, log)
	return units, tools, err
}

// save writes the private bundle, then the public summary.
func save(run *store.Run, units []terragrunt.Unit, summary result.PublicSummary) error {
	for _, unit := range units {
		if unit.PlanText != "" {
			if err := run.Save("private/plans/"+unit.Name+".txt", []byte(unit.PlanText)); err != nil {
				return err
			}
		}
		if unit.ErrorText != "" {
			if err := run.Save("private/errors/"+unit.Name+".txt", []byte(unit.ErrorText)); err != nil {
				return err
			}
		}
	}
	return run.SaveJSON("summary.json", summary)
}

func printPrivate(w io.Writer, units []terragrunt.Unit) {
	for _, unit := range units {
		if unit.PlanText != "" {
			fmt.Fprintf(w, "=== %s: plan ===\n\n%s\n", unit.Name, unit.PlanText)
		}
		if unit.ErrorText != "" {
			fmt.Fprintf(w, "=== %s: error ===\n\n%s\n", unit.Name, unit.ErrorText)
		}
	}
}

// printSummary writes a table of the results and the risk level. It takes only the public summary, because it also runs in public CI.
func printSummary(w io.Writer, summary result.PublicSummary) error {
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "UNIT\tSTATUS\tCREATE\tUPDATE\tREPLACE\tDESTROY\tIMPORT\tFORGET\tMOVE\tOUTPUT\tPROVISIONAL")
	for _, unit := range summary.Units {
		counts := "-\t-\t-\t-\t-\t-\t-\t-"
		if c := unit.Counts; c != nil {
			counts = fmt.Sprintf("%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d",
				c.Create, c.Update, c.Replace, c.Destroy, c.Import, c.Forget, c.Move, c.Output)
		}
		provisional := "no"
		if unit.Provisional {
			provisional = "yes"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", unit.Name, unit.Status, counts, provisional)
	}
	fmt.Fprintf(table, "\nRisk: %s\n", summary.Risk)
	return table.Flush()
}

// resultsDir returns the directory that holds every run.
func resultsDir() (string, error) {
	if dir := os.Getenv("GRUNTLED_RESULTS_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	// The XDG specification says to ignore a relative path.
	if state := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(state) {
		return filepath.Join(state, "gruntled"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "gruntled"), nil
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
