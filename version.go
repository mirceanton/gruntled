package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// version is set when a release is built.
var version = "dev"

// printVersions writes the versions of gruntled and of the tools it finds on PATH. If a tool doesn't give its version,
// it is shown as unknown and the error says why.
func printVersions(w io.Writer) error {
	tools, err := terragrunt.ToolVersions(context.Background(), ".", nil, io.Discard)
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(table, "gruntled\t%s\n", version)
	fmt.Fprintf(table, "Terragrunt\t%s\n", shown(tools.Terragrunt))
	fmt.Fprintf(table, "OpenTofu\t%s\n", shown(tools.OpenTofu))
	return errors.Join(err, table.Flush())
}

func shown(toolVersion string) string {
	if toolVersion == "" {
		return "unknown"
	}
	return "v" + toolVersion
}
