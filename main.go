// Command gruntled runs Terragrunt over every unit of a project and reports what happened to each one.
package main

import (
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// workingDir is where Terragrunt runs, relative to the root of the repo.
const workingDir = "infrastructure"

func main() {
	if len(os.Args) != 2 || os.Args[1] != "plan" {
		fmt.Fprintln(os.Stderr, "usage: gruntled plan")
		os.Exit(1)
	}
	ok, err := plan(os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "gruntled:", err)
	}
	if err != nil || !ok {
		os.Exit(1)
	}
}

// plan plans every unit and writes a table of the results. It reports whether every unit was planned.
func plan(w io.Writer) (bool, error) {
	units, err := terragrunt.PlanAll(workingDir)
	if err != nil {
		return false, err
	}

	ok := true
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "UNIT\tSTATUS\tCREATE\tUPDATE\tDESTROY")
	for _, unit := range result.Classify(units) {
		if !unit.Status.Planned() {
			ok = false
			fmt.Fprintf(table, "%s\t%s\t-\t-\t-\n", unit.Name, unit.Status)
			continue
		}
		counts := unit.Counts
		fmt.Fprintf(table, "%s\t%s\t%d\t%d\t%d\n", unit.Name, unit.Status, counts.Create, counts.Update, counts.Destroy)
	}
	return ok, table.Flush()
}
