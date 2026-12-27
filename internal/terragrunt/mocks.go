package terragrunt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/mirceanton/gruntled/internal/process"
)

// Terragrunt fills in a dependency's mock_outputs wherever real outputs are missing, and often without a word: if the
// dependency has none, if skip_outputs is set, if the block is disabled, or with a merge strategy if a single one is
// missing. Unless mock_outputs_allowed_terraform_commands says otherwise, it does so for an apply too.
//
// So right before each apply, when its dependencies are done, Terragrunt evaluates the unit's dependency blocks twice:
// with their mocks and without. If the outputs differ, the unit would get a mock value.

// dependencyBlock is a dependency block as terragrunt render prints it.
type dependencyBlock struct {
	Name          string
	ConfigPath    string `json:"config_path"`
	Enabled       *bool
	Skip          *bool
	Mocks         any `json:"mock_outputs"`
	Outputs       any
	Allowed       any             `json:"mock_outputs_allowed_terraform_commands"`
	MergeStrategy *string         `json:"mock_outputs_merge_strategy_with_state"`
	Merge         *bool           `json:"mock_outputs_merge_with_state"`
	Expansion     json.RawMessage `json:"expansion"`
}

// mayUseMocks reports whether Terragrunt would fill in mocks during an apply.
func (d *dependencyBlock) mayUseMocks() bool {
	if isEmpty(d.Mocks) {
		return false
	}
	if d.Enabled != nil && !*d.Enabled {
		return true
	}
	// Anything but a list is an expression that Terragrunt didn't evaluate.
	allowed, isList := d.Allowed.([]any)
	return !isList || len(allowed) == 0 || slices.ContainsFunc(allowed, func(command any) bool {
		text, isText := command.(string)
		return !isText || text == "apply" || strings.Contains(text, "${")
	})
}

func isEmpty(outputs any) bool {
	object, isObject := outputs.(map[string]any)
	return outputs == nil || isObject && len(object) == 0
}

// checkMocks returns an error if a unit would be applied with a mock value, or if that can't be ruled out. scratch is that
// of the apply.
func checkMocks(ctx context.Context, scratch, unit string) error {
	var project applyContext
	data, err := os.ReadFile(filepath.Join(scratch, contextFile))
	if err == nil {
		err = json.Unmarshal(data, &project)
	}
	if err != nil {
		return err
	}
	dir := filepath.Join(project.Dir, unit)
	var config struct {
		Dependency map[string]dependencyBlock
		Locals     any
	}
	if err := project.render(ctx, scratch, dir, &config); err != nil {
		return err
	}
	var checks []mockCheck
	for _, name := range slices.Sorted(maps.Keys(config.Dependency)) {
		checks = append(checks, mockCheck{name: name, block: config.Dependency[name], paths: []string{dir}})
	}
	var readFrom []string
	read, err := findBlocks(config.Locals)
	if err != nil {
		return fmt.Errorf("gruntled refused to apply this unit, because it can't tell whether a configuration that it reads uses mock_outputs: %w", err)
	}
	for _, block := range read {
		check := mockCheck{name: block.Name, block: block, read: true}
		if block.mayUseMocks() && !filepath.IsAbs(block.ConfigPath) && readFrom == nil {
			if readFrom, err = project.readFrom(ctx, dir); err != nil {
				return err
			}
		}
		check.paths = readFrom
		checks = append(checks, check)
	}

	checks = slices.DeleteFunc(checks, func(check mockCheck) bool { return !check.block.mayUseMocks() })
	var blocks []dependencyBlock
	for i := range checks {
		check := &checks[i]
		if expansion := check.block.Expansion; len(expansion) > 0 && string(expansion) != "null" {
			return check.refused("has an expansion block, so gruntled can't tell whether its mock_outputs are used")
		}
		check.first = len(blocks)
		blocks = append(blocks, check.candidates()...)
		check.end = len(blocks)
	}
	if len(checks) == 0 {
		return nil
	}
	mocked, err := project.outputs(ctx, scratch, blocks)
	if err != nil {
		return err
	}
	for i := range blocks {
		blocks[i].Mocks = nil
	}
	real, err := project.outputs(ctx, scratch, blocks)
	if err != nil {
		return err
	}
	for _, check := range checks {
		if err := check.result(mocked[check.first:check.end], real[check.first:check.end]); err != nil {
			return err
		}
	}
	return nil
}

// mockCheck is a dependency block that has to be checked for mocks.
type mockCheck struct {
	name  string
	block dependencyBlock
	// read is true for a block of a configuration that the unit reads. Terragrunt has evaluated it for terragrunt render.
	read bool
	// paths holds the directories that the block's config_path can be relative to. For a block that was read, nothing says
	// which file it is from.
	paths []string
	// first and end say which of the evaluated blocks belong to this one.
	first, end int
}

func (c *mockCheck) refused(why string) error {
	advice := "Apply the dependency first, or change the block %q so that it doesn't allow mock_outputs for an apply"
	if c.block.Enabled != nil && !*c.block.Enabled {
		// Terragrunt then ignores mock_outputs_allowed_terraform_commands.
		advice = "Enable the block %q, or remove its mock_outputs"
	}
	subject := "the dependency %q "
	if c.read {
		subject = "the dependency %q of a configuration that it reads "
	}
	return fmt.Errorf("gruntled refused to apply this unit: "+subject+"%s. "+advice, c.name, why, c.name)
}

// candidates returns the block with each absolute config_path that it can have.
func (c *mockCheck) candidates() []dependencyBlock {
	block := c.block
	// They can be sensitive, and nothing needs them to evaluate the block again.
	block.Outputs = nil
	if filepath.IsAbs(block.ConfigPath) {
		return []dependencyBlock{block}
	}
	var blocks []dependencyBlock
	for _, dir := range c.paths {
		candidate := block
		candidate.ConfigPath = filepath.Join(dir, block.ConfigPath)
		known := slices.ContainsFunc(blocks, func(b dependencyBlock) bool { return b.ConfigPath == candidate.ConfigPath })
		if !known && (!c.read || hasConfig(candidate.ConfigPath)) {
			blocks = append(blocks, candidate)
		}
	}
	return blocks
}

// hasConfig reports whether a config_path leads to a unit or a stack.
func hasConfig(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return err == nil
	}
	return slices.ContainsFunc([]string{unitFile, unitFile + ".json", stackFile}, func(name string) bool {
		_, err := os.Stat(filepath.Join(path, name))
		return err == nil
	})
}

// result returns an error if the outputs of the candidates differ with and without mocks.
func (c *mockCheck) result(mocked, real []any) error {
	same := func(a, b any) bool { return isEmpty(a) && isEmpty(b) || reflect.DeepEqual(a, b) }
	possible := false
	for i := range mocked {
		// Terragrunt found the outputs of the right candidate too, with mocks or without.
		if c.read && !same(c.block.Outputs, mocked[i]) && !same(c.block.Outputs, real[i]) {
			continue
		}
		possible = true
		if !same(mocked[i], real[i]) {
			return c.refused("would give it mock_outputs, because these outputs are missing: " +
				strings.Join(missingOutputs("", real[i], mocked[i]), ", "))
		}
	}
	if !possible {
		return c.refused("can't be evaluated again, so gruntled can't tell whether its mock_outputs are used")
	}
	return nil
}

// readFrom returns the directories of the files that the unit in dir reads.
func (c *applyContext) readFrom(ctx context.Context, dir string) ([]string, error) {
	var stderr bytes.Buffer
	text, err := output(ctx, dir, withoutRenderSettings(takeOver(os.Environ())), &stderr, c.Terragrunt, "find", "--json", "--reading",
		"--no-filters-file")
	var found []struct {
		Path    string
		Reading []string
	}
	if err == nil {
		err = json.Unmarshal(text, &found)
	}
	if err != nil {
		return nil, fmt.Errorf("gruntled refused to apply this unit, because it can't tell whether it would use mock_outputs: "+
			"terragrunt find: %w\n%s", err, &stderr)
	}
	dirs := []string{dir}
	for _, unit := range found {
		if unit.Path != "." {
			continue
		}
		for _, file := range unit.Reading {
			if !filepath.IsAbs(file) {
				file = filepath.Join(dir, file)
			}
			dirs = append(dirs, filepath.Dir(file))
		}
	}
	return dirs, nil
}

// outputs returns the outputs that Terragrunt gives a unit with these dependency blocks.
func (c *applyContext) outputs(ctx context.Context, scratch string, blocks []dependencyBlock) ([]any, error) {
	dir, err := os.MkdirTemp(scratch, "mocks-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// The values are in a file of their own, so that none of them is taken for an expression.
	data, err := json.Marshal(blocks)
	if err != nil {
		return nil, err
	}
	var text, inputs strings.Builder
	text.WriteString("locals {\n  blocks = jsondecode(file(\"${get_terragrunt_dir()}/blocks.json\"))\n}\n")
	for i, block := range blocks {
		fmt.Fprintf(&text, "dependency \"d%d\" {\n  config_path = local.blocks[%[1]d].config_path\n", i)
		for _, attribute := range []struct {
			name, key string
			set       bool
		}{
			{"enabled", "Enabled", block.Enabled != nil},
			{"skip_outputs", "Skip", block.Skip != nil},
			{"mock_outputs", "mock_outputs", block.Mocks != nil},
			{"mock_outputs_merge_strategy_with_state", "mock_outputs_merge_strategy_with_state", block.MergeStrategy != nil},
			{"mock_outputs_merge_with_state", "mock_outputs_merge_with_state", block.Merge != nil},
		} {
			if attribute.set {
				fmt.Fprintf(&text, "  %s = local.blocks[%d].%s\n", attribute.name, i, attribute.key)
			}
		}
		text.WriteString("}\n")
		fmt.Fprintf(&inputs, "  d%d = try(dependency.d%[1]d.outputs, null)\n", i)
	}
	fmt.Fprintf(&text, "inputs = {\n%s}\n", &inputs)
	if err := errors.Join(
		os.WriteFile(filepath.Join(dir, "blocks.json"), data, 0o600),
		os.WriteFile(filepath.Join(dir, unitFile), []byte(text.String()), 0o600),
	); err != nil {
		return nil, err
	}
	var config struct{ Inputs map[string]any }
	if err := c.render(ctx, scratch, dir, &config); err != nil {
		return nil, err
	}
	outputs := make([]any, len(blocks))
	for i := range blocks {
		value, found := config.Inputs["d"+strconv.Itoa(i)]
		if !found {
			return nil, errors.New("gruntled refused to apply this unit: Terragrunt didn't say which outputs its dependencies have")
		}
		outputs[i] = value
	}
	return outputs, nil
}

// render makes Terragrunt evaluate the configuration in dir, and decodes the result into config.
func (c *applyContext) render(ctx context.Context, scratch, dir string, config any) error {
	// The result has outputs, which can be sensitive.
	rendered, err := os.MkdirTemp(scratch, "render-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(rendered) }()
	// It must not be printed, because run_cmd in a configuration prints to the same place.
	file := filepath.Join(rendered, "config.json")
	cmd := command(ctx, dir, withoutRenderSettings(takeOver(os.Environ())), c.Terragrunt, "render", "--json", "--write", "--out", file,
		"--non-interactive", "--no-color", "--no-filters-file", "--tf-path", filepath.Join(scratch, standInDir, StandInName),
		"--download-dir", c.Downloads)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = process.Run(cmd)
	var data []byte
	if err == nil {
		data, err = os.ReadFile(file)
	}
	if err == nil {
		err = json.Unmarshal(data, config)
	}
	if err != nil {
		return fmt.Errorf("gruntled refused to apply this unit, because it can't tell whether it would use mock_outputs: "+
			"terragrunt render: %w\n%s", err, &stderr)
	}
	return nil
}

// withoutRenderSettings removes the settings that change what terragrunt render writes. It also removes those of the provider
// cache server, because the port can be fixed and the server of the apply is already using it.
func withoutRenderSettings(environment []string) []string {
	return slices.DeleteFunc(slices.Clone(environment), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return strings.HasPrefix(name, "TG_RENDER_") || strings.HasPrefix(name, "TERRAGRUNT_RENDER_") ||
			strings.HasPrefix(name, "TG_PROVIDER_CACHE") || strings.HasPrefix(name, "TERRAGRUNT_PROVIDER_CACHE") ||
			name == "TERRAGRUNT_JSON_OUT" || name == "TERRAGRUNT_WITH_METADATA"
	})
}

// Terragrunt always renders a block that it has evaluated with every one of these keys, and a configuration that was read with
// at least these. Settings that only look like a block, for example because blocks are made from them, lack some.
var (
	blockKeys = []string{"config_path", "enabled", "inputs", "mock_outputs", "mock_outputs_allowed_terraform_commands",
		"mock_outputs_merge_strategy_with_state", "mock_outputs_merge_with_state", "name", "outputs", "skip"}
	configKeys = []string{"dependencies", "dependency", "download_dir", "iam_role", "inputs", "locals", "terraform_binary",
		"terragrunt_version_constraint"}
)

// findBlocks returns the dependency blocks in configurations that are part of a value, or that such a part was taken from.
func findBlocks(value any) (blocks []dependencyBlock, err error) {
	add := func(value any) {
		found, foundErr := findBlocks(value)
		blocks, err = append(blocks, found...), errors.Join(err, foundErr)
	}
	switch value := value.(type) {
	case []any:
		for _, element := range value {
			add(element)
		}
	case map[string]any:
		if hasKeys(value, blockKeys) {
			// Terragrunt never renders a block with a wrong type or without a name.
			if block, err := decodeBlock(value); err == nil && block.Name != "" {
				return []dependencyBlock{block}, nil
			}
		}
		if hasKeys(value, configKeys) {
			// A block with an expansion isn't evaluated, so it looks different. It has no outputs, but the rest of its
			// configuration can use them. Without that, it can't do any harm.
			dependencies, _ := value["dependency"].(map[string]any)
			for _, name := range slices.Sorted(maps.Keys(dependencies)) {
				if block, isObject := dependencies[name].(map[string]any); isObject && hasKeys(block, []string{"expansion"}) {
					decoded, decodeErr := decodeBlock(block)
					decoded.Name = name
					blocks, err = append(blocks, decoded), errors.Join(err, decodeErr)
				}
			}
		}
		for _, key := range slices.Sorted(maps.Keys(value)) {
			add(value[key])
		}
	}
	return blocks, err
}

func hasKeys(object map[string]any, keys []string) bool {
	return !slices.ContainsFunc(keys, func(key string) bool {
		_, found := object[key]
		return !found
	})
}

func decodeBlock(object map[string]any) (block dependencyBlock, err error) {
	data, err := json.Marshal(object)
	if err == nil {
		err = json.Unmarshal(data, &block)
	}
	return block, err
}

// missingOutputs returns the names of the outputs that differ. A value may be sensitive, but a name isn't.
func missingOutputs(prefix string, real, mocked any) []string {
	objectMocked, isObject := mocked.(map[string]any)
	if !isObject {
		return []string{strings.TrimSuffix(prefix, ".")}
	}
	objectReal, _ := real.(map[string]any)
	var names []string
	for _, name := range slices.Sorted(maps.Keys(objectMocked)) {
		if value, found := objectReal[name]; !found {
			names = append(names, prefix+name)
		} else if !reflect.DeepEqual(value, objectMocked[name]) {
			names = append(names, missingOutputs(prefix+name+".", value, objectMocked[name])...)
		}
	}
	return names
}
