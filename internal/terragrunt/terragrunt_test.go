package terragrunt

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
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

func TestReadReport(t *testing.T) {
	file := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(file, []byte(`[
		{"Name": "once", "Result": "succeeded"},
		{"Name": "conflict", "Result": "failed", "Reason": "run error"},
		{"Name": "conflict", "Result": "succeeded"},
		{"Name": "twice", "Result": "succeeded"},
		{"Name": "twice", "Result": "succeeded"},
		{"Name": "three times", "Result": "succeeded"},
		{"Name": "three times", "Result": "succeeded"},
		{"Name": "three times", "Result": "succeeded"}
	]`), 0o600); err != nil {
		t.Fatal(err)
	}
	report := readReport(file)
	for name, want := range map[string]Result{"once": Succeeded, "conflict": "", "twice": "", "three times": ""} {
		entry, ok := report[name]
		if !ok || entry.Result != want {
			t.Errorf("%s: got %q (listed: %t), want %q", name, entry.Result, ok, want)
		}
		if explained := entry.errorText() != ""; explained != (want == "") {
			t.Errorf("%s: got error text %q", name, entry.errorText())
		}
	}
}

// All of these were seen to leave units out with Terragrunt 1.2.0, or belong to a setting that does.
func TestWithoutCoverageSettings(t *testing.T) {
	kept := []string{"PATH=/bin", "TF_CLI_ARGS_plan=-parallelism=3", "TG_PARALLELISM=2", "TG_PROVIDER_CACHE=true", "TG_FILTERED=1", "FILTER=1"}
	dropped := []string{
		"TG_FILTER=!./dns", "TG_FILTER_AFFECTED=true", "TG_FILTERS_FILE=filters", "TG_NO_FILTERS_FILE=false",
		"TG_QUEUE_EXCLUDE_DIR=dns", "TG_QUEUE_INCLUDE_DIR=network", "TG_QUEUE_EXCLUDES_FILE=excludes",
		"TG_QUEUE_INCLUDE_UNITS_READING=a.tf", "TG_UNITS_THAT_INCLUDE=root.hcl", "TG_QUEUE_STRICT_INCLUDE=true",
		"TG_DISCOVERY_BOUNDARY=network", "TG_WORKING_DIR=network", "TG_CONFIG=other.hcl", "TG_GRAPH=true",
		"TG_NO_STACK_GENERATE=true", "TG_NO_HIDDEN=true", "TG_QUEUE_CONSTRUCT_AS=plan",
		"TERRAGRUNT_EXCLUDE_DIR=dns", "TERRAGRUNT_INCLUDE_DIR=network", "TERRAGRUNT_EXCLUDES_FILE=excludes",
		"TERRAGRUNT_QUEUE_INCLUDE_UNITS_READING=a.tf", "TERRAGRUNT_MODULES_THAT_INCLUDE=root.hcl",
		"TERRAGRUNT_WORKING_DIR=network", "TERRAGRUNT_CONFIG=other.hcl",
		"TG_SOURCE=/old", "TG_SOURCE_MAP=git::x=/old", "TERRAGRUNT_SOURCE=/old", "TERRAGRUNT_SOURCE_MAP=git::x=/old",
		"TG_CAS_OFFLINE=true", "TG_CAS_PROBE_TTL=24h", "TF_DATA_DIR=/old",
	}
	if got := withoutCoverageSettings(append(slices.Clone(dropped), kept...)); !slices.Equal(got, kept) {
		t.Errorf("got %q, want %q", got, kept)
	}
}

func TestWithoutApplySettings(t *testing.T) {
	dropped := []string{
		"TG_OUT_DIR=/plans", "TERRAGRUNT_OUT_DIR=/plans", "TG_JSON_OUT_DIR=/plans", "TG_NO_DEPENDENCY_OUTPUTS=true",
		"TG_QUEUE_IGNORE_ERRORS=true", "TERRAGRUNT_IGNORE_DEPENDENCY_ERRORS=true", "TG_QUEUE_IGNORE_DAG_ORDER=true",
		"TERRAGRUNT_IGNORE_DEPENDENCY_ORDER=true", "TG_SOURCE_UPDATE=true", "TERRAGRUNT_SOURCE_UPDATE=true",
	}
	// A plan keeps them.
	if got := withoutCoverageSettings(dropped); !slices.Equal(got, dropped) {
		t.Errorf("for a plan: got %q, want %q", got, dropped)
	}
	if got := withoutSettings(append(slices.Clone(dropped), "TG_PARALLELISM=2"), applySettings); !slices.Equal(got, []string{"TG_PARALLELISM=2"}) {
		t.Errorf("for an apply: got %q", got)
	}
}

// The settings are removed wherever the environment comes from, and only a given one is used if there is one.
func TestCommandEnvironment(t *testing.T) {
	t.Setenv("TG_FILTER", "process")
	t.Setenv("OF_PROCESS", "yes")
	given := []string{"TG_FILTER=given", "TF_DATA_DIR=/old", "KEPT=1"}
	if got := command(t.Context(), ".", given, "tofu").Env; !slices.Equal(got, []string{"KEPT=1", "TG_NO_COLOR=true"}) {
		t.Errorf("with an environment: got %q", got)
	}
	got := command(t.Context(), ".", nil, "tofu").Env
	if !slices.Contains(got, "OF_PROCESS=yes") || slices.Contains(got, "TG_FILTER=process") {
		t.Errorf("without one: got %q", got)
	}
}

func TestCheckSettings(t *testing.T) {
	// Settings of this process don't matter if an environment is given.
	t.Setenv("TF_CLI_ARGS_plan", "-target=a.b")
	for _, test := range []struct {
		env []string
		ok  bool
	}{
		{nil, false},
		{[]string{}, true},
		{[]string{"TF_CLI_ARGS_plan=-parallelism=3", "TG_CONFIG=terragrunt.hcl"}, true},
		{[]string{"TG_CONFIG=other.hcl"}, false},
		{[]string{"TF_CLI_ARGS=-refresh=false"}, false},
		{[]string{"TF_CLI_ARGS_plan=-target=a.b", "TF_CLI_ARGS_plan="}, true},
	} {
		if err := CheckSettings(test.env); (err == nil) != test.ok {
			t.Errorf("%q: got error %v", test.env, err)
		}
	}
}

// OpenTofu adds TF_CLI_ARGS to every command, so an argument for plans breaks this one.
func TestToolVersionsExplainsArguments(t *testing.T) {
	bin := t.TempDir()
	for tool, commands := range map[string]string{"terragrunt": "echo terragrunt version v1.2.0", "tofu": "exit 1"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"+commands+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	t.Setenv("TF_CLI_ARGS", "-var=password=hunter2")
	_, err := ToolVersions(t.Context(), ".", nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "TF_CLI_ARGS_plan") || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("got error %v", err)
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

// A project's code can put anything in scratch, and reading a pipe would never end.
func TestReadPipe(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if report, plan := readReport(pipe), readPlan(pipe); len(report) > 0 || plan != nil {
			t.Errorf("got %v and %v", report, plan)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reading a pipe doesn't end")
	}
}
