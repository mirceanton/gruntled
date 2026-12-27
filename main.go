// Command gruntled runs Terragrunt over every unit of a project and reports what happened to each one.
package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/server"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
	"github.com/mirceanton/gruntled/internal/ui"
)

func main() {
	if filepath.Base(os.Args[0]) == terragrunt.StandInName {
		err := terragrunt.StandIn(os.Args)
		fmt.Fprintln(os.Stderr, "gruntled:", err)
		os.Exit(1)
	}
	if slices.Equal(os.Args[1:], []string{"serve"}) {
		ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
		if err := server.Run(ctx, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "gruntled:", err)
			os.Exit(1)
		}
		return
	}
	if slices.Equal(os.Args[1:], []string{"ui"}) {
		ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
		if err := ui.Run(ctx, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "gruntled:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "health" {
		check, known := map[string]func(context.Context) error{"serve": server.CheckHealth, "ui": ui.CheckHealth}[os.Args[2]]
		if known {
			if err := check(context.Background()); err != nil {
				fmt.Fprintln(os.Stderr, "gruntled:", err)
				os.Exit(1)
			}
			return
		}
	}
	command, full, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "gruntled:", err)
		fmt.Fprintln(os.Stderr, "usage: gruntled plan|apply|drift|unblock [--output full] | gruntled serve | gruntled ui | gruntled health serve|ui | gruntled version")
		os.Exit(1)
	}
	if command == "version" {
		if err := printVersions(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "gruntled:", err)
			os.Exit(1)
		}
		return
	}
	if command == "unblock" {
		if err := unblock(os.Stdout, full || printsFullByDefault(os.Stdout)); err != nil {
			fmt.Fprintln(os.Stderr, "gruntled:", err)
			os.Exit(1)
		}
		return
	}
	// Never restore the default handling: a second signal must not stop the cleanup after the first.
	ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	var applying atomic.Bool
	if command == string(result.KindApply) {
		// Ctrl-C also ends whatever reads the output. Writing to it must not end gruntled before the apply has stopped.
		signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
		context.AfterFunc(ctx, func() {
			if !applying.Load() {
				return
			}
			fmt.Fprintln(os.Stderr, "gruntled: stopping. This can take a while, because state must be saved. Killing gruntled now could lose it")
		})
	}
	outcome, err := execute(ctx, os.Stdout, result.Kind(command), full || printsFullByDefault(os.Stdout), &applying)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gruntled:", err)
		os.Exit(1)
	}
	os.Exit(exitCode(outcome))
}

// exitCode returns the exit code for a run. Only a run that succeeded can exit with anything but 1.
func exitCode(outcome *run.Outcome) int {
	switch {
	case outcome.Status != store.Succeeded:
		return 1
	case outcome.Summary.Result == result.Drifted:
		return 2
	default:
		return 0
	}
}

// parseArgs returns the command, and reports whether private output was requested.
func parseArgs(args []string) (command string, full bool, err error) {
	if len(args) == 0 || args[0] != "plan" && args[0] != "apply" && args[0] != "drift" && args[0] != "unblock" && args[0] != "version" {
		return "", false, errors.New("the command must be plan, apply, drift, unblock, serve, ui, health or version")
	}
	command = args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var output string
	if command != "version" {
		flags.StringVar(&output, "output", "", "")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return "", false, err
	}
	if flags.NArg() > 0 {
		return "", false, fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if output != "" && output != "full" {
		return "", false, fmt.Errorf("--output must be full, not %q", output)
	}
	return command, output == "full", nil
}

// printsFullByDefault reports whether private output is safe to print without being requested: only on a terminal,
// where it isn't stored, and never in CI, because some CI systems provide a terminal.
func printsFullByDefault(stdout *os.File) bool {
	ci := os.Getenv("CI")
	return term.IsTerminal(int(stdout.Fd())) && (ci == "" || ci == "false")
}

// execute carries out a run, prints the results and returns them. An apply can take several runs. Only the public summary is
// printed unless full is set. applying is true while something may be applied.
func execute(ctx context.Context, w io.Writer, kind result.Kind, full bool, applying *atomic.Bool) (*run.Outcome, error) {
	config, err := run.ConfigFromEnv(".")
	if err != nil {
		return nil, err
	}
	if kind != result.KindApply {
		outcome, err := run.Execute(ctx, config, kind)
		return outcome, errors.Join(err, printOutcome(w, outcome, full))
	}
	retry, err := run.RetryFromEnv()
	if err != nil {
		return nil, err
	}
	config.Applying = func() error {
		applying.Store(true)
		return nil
	}
	var printErr error
	outcome, err := run.Apply(ctx, config, retry, func(attempt run.Attempt) {
		applying.Store(false)
		// The exit code is only about the last attempt, and so is a problem with the output.
		printErr = printOutcome(w, attempt.Outcome, full)
		if attempt.Wait == 0 {
			return
		}
		if err := errors.Join(attempt.Err, printErr); err != nil {
			fmt.Fprintln(os.Stderr, "gruntled:", err)
		}
		fmt.Fprintf(os.Stderr, "gruntled: attempt %d of %d failed, the next one starts in %s\n", attempt.Number, retry.Attempts, attempt.Wait)
	})
	return outcome, errors.Join(err, printErr)
}

// printOutcome prints the results of a run, if there are any.
func printOutcome(w io.Writer, outcome *run.Outcome, full bool) error {
	if outcome == nil {
		return nil
	}
	if outcome.Unsaved.Possible {
		// Whatever happens to the rest of the output, nobody may miss this.
		problem := "a state may not have been saved, the private errors and the log of run %s say more"
		if len(outcome.Unsaved.Files) > 0 {
			problem = "a state couldn't be saved, the private log of run %s says where it is"
		}
		what := "Nothing can be applied until you recover it and run gruntled unblock"
		if !outcome.Unsaved.Recorded {
			what = "gruntled couldn't record this, so it may not stop the next apply: apply nothing until you have recovered it"
		}
		defer fmt.Fprintf(os.Stderr, "gruntled: "+problem+". "+what+"\n", outcome.Summary.RunID)
	}
	if full {
		printPrivate(w, outcome.Units)
	}
	if err := printSummary(w, outcome.Summary); err != nil {
		return err
	}
	if full {
		if outcome.Unexplained() {
			if err := printLogEnd(w, outcome.LogFile); err != nil {
				return err
			}
		}
		fmt.Fprintf(w, "\nSaved in %s\n", outcome.Dir)
		return nil
	}
	if outcome.Unexplained() {
		fmt.Fprintf(os.Stderr, "gruntled: some units are unknown, details are in the private log of run %s\n", outcome.Summary.RunID)
	}
	if outcome.Locked() {
		// Who holds it is a user and host name, so that is private.
		fmt.Fprintf(os.Stderr, "gruntled: the state of some units is locked, the private errors of run %s say by whom\n", outcome.Summary.RunID)
	}
	return nil
}

// unblock lets applies start again once every state is recovered. Paths are only printed if full is set.
func unblock(w io.Writer, full bool) error {
	config, err := run.ConfigFromEnv(".")
	if err != nil {
		return err
	}
	looked, err := run.Unblock(config)
	if len(looked) > 0 {
		where := "the default state directory, because GRUNTLED_STATE_DIR isn't set"
		if os.Getenv("GRUNTLED_STATE_DIR") != "" {
			where = "the directory in GRUNTLED_STATE_DIR"
		}
		if full {
			where += ": " + strings.Join(looked, " and ")
		}
		fmt.Fprintf(w, "Looked for blocks in %s\n", where)
	}
	var left *run.StillUnsavedError
	var unresolvable *run.UnresolvableError
	switch {
	case errors.Is(err, run.ErrNotBlocked):
		fmt.Fprintln(w, "Applies aren't blocked.")
		return nil
	case errors.As(err, &left):
		if full {
			fmt.Fprintf(w, "States that nobody has recovered yet:\n%s\n", strings.Join(left.Files, "\n"))
		}
		return fmt.Errorf("%w. Recover the state, delete the file and try again", err)
	case errors.As(err, &unresolvable):
		if full {
			fmt.Fprintf(w, "The record of the block is %s\n", unresolvable.File)
		}
		return fmt.Errorf("%w. If that can't be fixed, make sure that every state is saved, then delete the record by hand", err)
	case err != nil:
		return err
	}
	fmt.Fprintln(w, "Applies can start again.")
	for _, state := range looked {
		if _, err := os.Stat(filepath.Join(state, run.AppliedFile)); err == nil {
			fmt.Fprintln(w, "If an apply of the server caused the block, the server doesn't apply that commit again. Push a new one, which can be empty.")
			break
		}
	}
	return nil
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

// printLogEnd prints the last lines of a private log, where Terragrunt repeats the errors that stopped it.
func printLogEnd(w io.Writer, file string) error {
	const most = 100
	log, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	lines = lines[max(0, len(lines)-most):]
	fmt.Fprintf(w, "\n=== end of the log ===\n\n%s\n\nThe saved log is in %s\n", strings.Join(lines, "\n"), file)
	return nil
}

// printSummary writes a table of the results, what a drift check found and the risk level. It takes only the public
// summary, because it also runs in public CI.
func printSummary(w io.Writer, summary result.PublicSummary) error {
	// A tabwriter can panic if its output fails only for a while.
	var text bytes.Buffer
	table := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)
	if summary.Kind == result.KindApply {
		fmt.Fprintln(table, "\t\tPLANNED")
	}
	fmt.Fprintln(table, "UNIT\tSTATUS\tCREATE\tUPDATE\tREPLACE\tDESTROY\tIMPORT\tFORGET\tMOVE\tOUTPUT\tPROVISIONAL")
	for _, unit := range summary.Units {
		counts := "-\t-\t-\t-\t-\t-\t-\t-"
		if c := cmp.Or(unit.Counts, unit.PlannedCounts); c != nil {
			counts = fmt.Sprintf("%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d",
				c.Create, c.Update, c.Replace, c.Destroy, c.Import, c.Forget, c.Move, c.Output)
		}
		provisional := "no"
		if unit.Provisional {
			provisional = "yes"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", unit.Name, unit.Status, counts, provisional)
	}
	fmt.Fprintln(table)
	if summary.Kind == result.KindDrift {
		fmt.Fprintf(table, "Result: %s\n", summary.Result)
	}
	fmt.Fprintf(table, "Risk: %s\n", summary.Risk)
	if err := table.Flush(); err != nil {
		return err
	}
	_, err := w.Write(text.Bytes())
	return err
}
