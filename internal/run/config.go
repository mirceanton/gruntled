package run

import (
	"os"
	"path/filepath"

	"github.com/mirceanton/gruntled/internal/block"
)

// ConfigFromEnv returns the configuration for a run in repo. The defaults are in section 4 of docs/design.md.
func ConfigFromEnv(repo string) (Config, error) {
	config := Config{Repo: repo, WorkingDir: "infrastructure"}
	results, err := resultsDir()
	if err != nil {
		return config, err
	}
	scratch := os.Getenv("GRUNTLED_SCRATCH_DIR")
	if scratch == "" {
		scratch = os.TempDir()
	}
	if config.Results, err = filepath.Abs(results); err != nil {
		return config, err
	}
	if config.Scratch, err = filepath.Abs(scratch); err != nil {
		return config, err
	}
	state := os.Getenv("GRUNTLED_STATE_DIR")
	if state == "" {
		// By default, the block stays with the checkout that has the unsaved state, because one user can have several.
		state = ownState(filepath.Join(config.Repo, config.WorkingDir))
		config.serverState = ServerState
	}
	if config.serverWork = os.Getenv("GRUNTLED_WORK_DIR"); config.serverWork == "" {
		config.serverWork = ServerWork
	}
	config.State, err = filepath.Abs(state)
	return config, err
}

// ServerState and ServerWork are the default state and work directories of the server.
const (
	ServerState = "/data/state"
	ServerWork  = "/data/work"
)

// ownState returns the default state directory of the CLI for a working directory. It isn't in Terragrunt's cache, which
// users delete.
func ownState(dir string) string { return filepath.Join(dir, block.OwnDir) }

func resultsDir() (string, error) {
	if dir := os.Getenv("GRUNTLED_RESULTS_DIR"); dir != "" {
		return dir, nil
	}
	// The XDG specification says to ignore a relative path.
	if state := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(state) {
		return filepath.Join(state, "gruntled"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "gruntled"), nil
}
