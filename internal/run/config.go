package run

import (
	"os"
	"path/filepath"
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
	config.Scratch, err = filepath.Abs(scratch)
	return config, err
}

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
