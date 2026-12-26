package server

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/run"
)

// config is the server's configuration. The variables and their defaults are in section 10 of docs/design.md.
type config struct {
	github       forge.GitHubConfig
	pollInterval time.Duration
	// secretsDir holds one directory of secrets for Terragrunt and one for the server itself.
	secretsDir, workDir, cacheDir string
	run                           run.Config
}

var repoName = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)

func configFromEnv() (config, error) {
	c := config{
		secretsDir: setting("SECRETS_DIR", "/secrets"),
		workDir:    setting("WORK_DIR", "/data/work"),
		cacheDir:   setting("CACHE_DIR", "/data/cache"),
	}
	repo := setting("REPO", "")
	c.github = forge.GitHubConfig{
		Repo:      repo,
		APIURL:    setting("GITHUB_API_URL", "https://api.github.com"),
		GitURL:    setting("GIT_URL", "https://github.com/"+repo+".git"),
		AppID:     setting("GITHUB_APP_ID", ""),
		KeyFile:   filepath.Join(c.secretsDir, "app", "private-key.pem"),
		PublicURL: setting("PUBLIC_URL", ""),
	}
	if !repoName.MatchString(repo) {
		return c, errors.New("GRUNTLED_REPO must be owner/name")
	}
	if c.github.AppID == "" {
		return c, errors.New("GRUNTLED_GITHUB_APP_ID is required")
	}
	if public, err := url.Parse(c.github.PublicURL); err != nil || public.Host == "" ||
		public.Scheme != "http" && public.Scheme != "https" {
		return c, errors.New("GRUNTLED_PUBLIC_URL must be the URL of the private UI")
	}
	var err error
	if c.pollInterval, err = time.ParseDuration(setting("POLL_INTERVAL", "1m")); err != nil || c.pollInterval <= 0 {
		return c, errors.New("GRUNTLED_POLL_INTERVAL must be a duration such as 1m")
	}
	for _, dir := range []*string{&c.workDir, &c.cacheDir} {
		if *dir, err = filepath.Abs(*dir); err != nil {
			return c, err
		}
	}
	c.run, err = run.ConfigFromEnv(filepath.Join(c.workDir, "plan"))
	return c, err
}

func setting(name, missing string) string {
	if value := os.Getenv("GRUNTLED_" + name); value != "" {
		return value
	}
	return missing
}

var variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// terragruntEnv returns the whole environment of Terragrunt and everything it starts. It reads the secrets again each
// time, because they can be replaced while the server runs.
func (c config) terragruntEnv() ([]string, error) {
	dir := filepath.Join(c.secretsDir, "terragrunt")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var env []string
	for _, entry := range entries {
		// Kubernetes keeps the real files in hidden directories and links to them.
		if entry.Name()[0] == '.' {
			continue
		}
		if !variableName.MatchString(entry.Name()) {
			return nil, fmt.Errorf("%s: %q can't be the name of an environment variable", dir, entry.Name())
		}
		value, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		env = append(env, entry.Name()+"="+trimNewline(value))
	}
	// The last value of a variable counts, so a secret can't replace these.
	return append(env,
		"HOME="+os.Getenv("HOME"),
		"PATH="+os.Getenv("PATH"),
		"TG_NON_INTERACTIVE=true",
		"TG_PROVIDER_CACHE_DIR="+filepath.Join(c.cacheDir, "providers"),
	), nil
}
