package terragrunt

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePlan(t *testing.T) {
	for _, test := range []struct {
		name  string
		data  string
		valid bool
	}{
		{"complete", `{"format_version": "1.2", "errored": false}`, true},
		{"errored", `{"format_version": "1.2", "errored": true}`, false},
		{"not a plan", `{}`, false},
		{"cut short", `{"format_version": "1.2"`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, err := ParsePlan([]byte(test.data))
			if valid := err == nil && plan != nil; valid != test.valid {
				t.Errorf("got plan %v and error %v, want valid: %t", plan, err, test.valid)
			}
		})
	}
}

func TestToolVersions(t *testing.T) {
	const terragrunt, tofu = "echo terragrunt version v1.2.0", "echo OpenTofu v1.13.2; echo on linux_arm64"
	for _, test := range []struct {
		name, terragrunt, tofu string
		want                   Versions
		// failed holds the tools that the error must name.
		failed []string
	}{
		{"both", terragrunt, tofu, Versions{"1.2.0", "1.13.2"}, nil},
		{"pre-release", "echo terragrunt version 1.3.0-rc1", tofu, Versions{"1.3.0-rc1", "1.13.2"}, nil},
		{"terragrunt fails", terragrunt + "; exit 1", tofu, Versions{"", "1.13.2"}, []string{"terragrunt"}},
		{"tofu has no version", terragrunt, "echo OpenTofu latest", Versions{"1.2.0", ""}, []string{"tofu"}},
		{"both fail", "exit 1", "exit 1", Versions{}, []string{"terragrunt", "tofu"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			bin := t.TempDir()
			for tool, commands := range map[string]string{"terragrunt": test.terragrunt, "tofu": test.tofu} {
				if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"+commands+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			got, err := ToolVersions(t.Context(), ".", nil, io.Discard)
			if got != test.want {
				t.Errorf("got %+v, want %+v", got, test.want)
			}
			if (err != nil) != (len(test.failed) > 0) {
				t.Fatalf("got error %v, want one for %v", err, test.failed)
			}
			for _, tool := range test.failed {
				if !strings.Contains(err.Error(), tool+" --version: ") {
					t.Errorf("%s is missing from the error: %v", tool, err)
				}
			}
		})
	}
}
