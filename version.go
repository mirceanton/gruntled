package main

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"text/tabwriter"
)

// version is set when a release is built.
var version = "dev"

// printVersions writes the versions of gruntled and of the tools it finds on PATH. If a tool doesn't give its version,
// it is shown as unknown and the error says why.
func printVersions(w io.Writer) error {
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(table, "gruntled\t%s\n", version)
	var errs []error
	for _, tool := range []struct{ name, command string }{
		{"Terragrunt", "terragrunt"},
		{"OpenTofu", "tofu"},
	} {
		found, err := toolVersion(tool.command)
		if err != nil {
			found = "unknown"
			errs = append(errs, fmt.Errorf("%s: %w", tool.command, err))
		}
		fmt.Fprintf(table, "%s\t%s\n", tool.name, found)
	}
	return errors.Join(append(errs, table.Flush())...)
}

var versionNumber = regexp.MustCompile(`\bv?(\d+\.\d+\.\d+\S*)`)

func toolVersion(command string) (string, error) {
	output, err := exec.Command(command, "--version").Output()
	if err != nil {
		return "", err
	}
	match := versionNumber.FindSubmatch(output)
	if match == nil {
		return "", errors.New("no version in the output of --version")
	}
	return "v" + string(match[1]), nil
}
