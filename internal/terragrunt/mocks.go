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

func (d *dependencyBlock) merges() bool {
	return d.Merge != nil && *d.Merge || d.MergeStrategy != nil && *d.MergeStrategy != "no_merge"
}

// evaluatedWithMocks reports whether Terragrunt would fill in mocks during an apply. The block's outputs are those that
// Terragrunt found for terragrunt render. If there were none, they are the mocks, whichever commands allow them.
func (d *dependencyBlock) evaluatedWithMocks() bool {
	if reflect.DeepEqual(d.Outputs, d.Mocks) {
		return true
	}
	if !d.merges() {
		return false
	}
	if allowed, _ := d.Allowed.([]any); len(allowed) > 0 && !slices.Contains(allowed, any("render")) {
		// It hasn't merged anything yet, so the outputs are real.
		return fillsIn(d.Outputs, d.Mocks, d.MergeStrategy != nil && *d.MergeStrategy != "shallow")
	}
	return sharesValue(d.Outputs, d.Mocks)
}

// fillsIn reports whether merging mocks into real outputs adds any. Only a deep merge looks into objects.
func fillsIn(outputs, mocks any, deep bool) bool {
	objectOutputs, isObject := outputs.(map[string]any)
	if !isObject && outputs != nil {
		return false
	}
	objectMocks, isObject := mocks.(map[string]any)
	if !isObject {
		return false
	}
	for name, mock := range objectMocks {
		if output, found := objectOutputs[name]; !found || deep && output != nil && fillsIn(output, mock, true) {
			return true
		}
	}
	return false
}

func isEmpty(outputs any) bool {
	object, isObject := outputs.(map[string]any)
	return outputs == nil || isObject && len(object) == 0
}

// checkMocks returns an error if a unit would be applied with a mock value, or if that can't be ruled out. scratch is that
// of the apply.
func checkMocks(ctx context.Context, scratch, unit string) error {
	refused := func(block dependencyBlock, name, why string) error {
		advice := "Apply the dependency first, or change the block %q so that it doesn't allow mock_outputs for an apply"
		if block.Enabled != nil && !*block.Enabled {
			// Terragrunt then ignores mock_outputs_allowed_terraform_commands.
			advice = "Enable the block %q, or remove its mock_outputs"
		}
		return fmt.Errorf("gruntled refused to apply this unit: %s. "+advice, why, name)
	}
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
	// Terragrunt has evaluated the blocks in configurations that were read with read_terragrunt_config.
	for _, block := range findBlocks(config.Locals) {
		if block.mayUseMocks() && block.evaluatedWithMocks() {
			return refused(block, block.Name, fmt.Sprintf("a configuration that it reads uses mock_outputs of its dependency %q", block.Name))
		}
	}

	var names []string
	for _, name := range slices.Sorted(maps.Keys(config.Dependency)) {
		block := config.Dependency[name]
		if !block.mayUseMocks() {
			continue
		}
		if len(block.Expansion) > 0 && string(block.Expansion) != "null" {
			return refused(block, name, fmt.Sprintf("the dependency %q has an expansion block, so gruntled can't tell whether its mock_outputs are used", name))
		}
		if !filepath.IsAbs(block.ConfigPath) {
			block.ConfigPath = filepath.Join(dir, block.ConfigPath)
		}
		config.Dependency[name] = block
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	blocks := make([]dependencyBlock, len(names))
	for i, name := range names {
		blocks[i] = config.Dependency[name]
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
	for i, name := range names {
		if isEmpty(mocked[i]) && isEmpty(real[i]) || reflect.DeepEqual(mocked[i], real[i]) {
			continue
		}
		return refused(config.Dependency[name], name, fmt.Sprintf("it would use mock_outputs of its dependency %q, because these outputs are missing: %s",
			name, strings.Join(missingOutputs("", real[i], mocked[i]), ", ")))
	}
	return nil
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

// findBlocks returns the dependency blocks in configurations that are part of a value.
func findBlocks(value any) (blocks []dependencyBlock) {
	switch value := value.(type) {
	case []any:
		for _, element := range value {
			blocks = append(blocks, findBlocks(element)...)
		}
	case map[string]any:
		for key, element := range value {
			blocks = append(blocks, findBlocks(element)...)
			if key != "dependency" {
				continue
			}
			var found map[string]dependencyBlock
			if data, err := json.Marshal(element); err == nil && json.Unmarshal(data, &found) == nil {
				blocks = slices.AppendSeq(blocks, maps.Values(found))
			}
		}
	}
	return blocks
}

// sharesValue reports whether two values have the same leaf in the same place.
func sharesValue(a, b any) bool {
	objectA, isObjectA := a.(map[string]any)
	objectB, isObjectB := b.(map[string]any)
	if !isObjectA || !isObjectB {
		return reflect.DeepEqual(a, b)
	}
	for key, value := range objectA {
		if other, found := objectB[key]; found && sharesValue(value, other) {
			return true
		}
	}
	return false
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
