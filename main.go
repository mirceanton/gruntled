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

// plan plans every unit and writes a table of the results and the risk level. It reports whether every unit was planned.
func plan(w io.Writer) (bool, error) {
	planned, err := terragrunt.PlanAll(workingDir)
	if err != nil {
		return false, err
	}

	ok := true
	units := result.Classify(planned)
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "UNIT\tSTATUS\tCREATE\tUPDATE\tREPLACE\tDESTROY\tIMPORT\tFORGET\tMOVE\tOUTPUT\tPROVISIONAL")
	for _, unit := range units {
		counts := "-\t-\t-\t-\t-\t-\t-\t-"
		if unit.Status.Planned() {
			c := unit.Counts
			counts = fmt.Sprintf("%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d",
				c.Create, c.Update, c.Replace, c.Destroy, c.Import, c.Forget, c.Move, c.Output)
		} else {
			ok = false
		}
		provisional := "no"
		if unit.Provisional {
			provisional = "yes"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", unit.Name, unit.Status, counts, provisional)
	}
	fmt.Fprintf(table, "\nRisk: %s\n", result.RunRisk(units))
	return ok, table.Flush()
}
