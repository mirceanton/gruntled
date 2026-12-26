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
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"

	"golang.org/x/term"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/server"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

func main() {
	if slices.Equal(os.Args[1:], []string{"serve"}) {
		ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		if err := server.Run(ctx, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "gruntled:", err)
			os.Exit(1)
		}
		return
	}
	command, full, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "gruntled:", err)
		fmt.Fprintln(os.Stderr, "usage: gruntled plan [--output full] | gruntled serve | gruntled version")
		os.Exit(1)
	}
	if command == "version" {
		if err := printVersions(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "gruntled:", err)
			os.Exit(1)
		}
		return
	}
	// Never restore the default handling: a second signal must not stop the cleanup after the first.
	ctx, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	ok, err := plan(ctx, os.Stdout, full || printsFullByDefault(os.Stdout))
	if err != nil {
		fmt.Fprintln(os.Stderr, "gruntled:", err)
	}
	if err != nil || !ok {
		os.Exit(1)
	}
}

// parseArgs returns the command, and reports whether private output was requested.
func parseArgs(args []string) (command string, full bool, err error) {
	if len(args) == 0 || args[0] != "plan" && args[0] != "version" {
		return "", false, errors.New("the command must be plan, serve or version")
	}
	command = args[0]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var output string
	if command == "plan" {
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

// plan plans every unit and prints the results. It reports whether every unit was planned. Only the public summary is
// printed unless full is set.
func plan(ctx context.Context, w io.Writer, full bool) (bool, error) {
	config, err := run.ConfigFromEnv(".")
	if err != nil {
		return false, err
	}
	outcome, err := run.Plan(ctx, config)
	if err != nil {
		return false, err
	}
	if full {
		printPrivate(w, outcome.Units)
	}
	if err := printSummary(w, outcome.Summary); err != nil {
		return false, err
	}
	if full {
		if outcome.Unexplained() {
			if err := printLogEnd(w, outcome.LogFile); err != nil {
				return false, err
			}
		}
		fmt.Fprintf(w, "\nSaved in %s\n", outcome.Dir)
	} else if outcome.Unexplained() {
		fmt.Fprintf(os.Stderr, "gruntled: some units are unknown, details are in the private log of run %s\n", outcome.Summary.RunID)
	}
	return outcome.Status == store.Succeeded, nil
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
	fmt.Fprintf(w, "\n=== end of the log ===\n\n%s\n\nThe whole log is in %s\n", strings.Join(lines, "\n"), file)
	return nil
}

// printSummary writes a table of the results and the risk level. It takes only the public summary, because it also runs
// in public CI.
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
