package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/clock"
	"github.com/mirceanton/gruntled/internal/cron"
	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/publicurl"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
)

// config is the server's configuration. The variables and their defaults are in section 10 of docs/design.md.
type config struct {
	github forge.GitHubConfig
	// branch is what pull requests are merged into before they are planned.
	branch       string
	pollInterval time.Duration
	// runTimeout limits one attempt to plan a pull request, to check for drift or to apply, from fetching the commit to the end of
	// Terragrunt. What the server does for itself before and after that has the same limit once more for each step: cleaning up, and
	// checking itself.
	runTimeout time.Duration
	// shutdownTimeout is how long the server may take to stop before something kills it.
	shutdownTimeout time.Duration
	// retention says how long runs are kept.
	retention store.Retention
	// metricsAddress is where the metrics and the health check are served.
	metricsAddress string
	// heartbeatURL is called after each poll that worked, unless it is empty. It can hold a token, so it is private.
	heartbeatURL string
	// secretsDir holds one directory of secrets for Terragrunt and one for the server itself.
	secretsDir, workDir, cacheDir, stateDir string
	// requestsDir is where the private UI leaves its requests. Nothing in it can be trusted.
	requestsDir string
	run         run.Config
	// applyOnPush means that new commits on the branch are applied, and retry says how often.
	applyOnPush bool
	retry       run.Retry
	// applySchedule and driftSchedule say when to apply the branch and to check for drift. They are nil if they are off. driftIssue
	// means that the result of drift checks is shown in an issue.
	applySchedule, driftSchedule *cron.Schedule
	driftIssue                   bool
	// infraPaths holds the patterns of the files that plans read, and infraSetting is what they were made from.
	infraPaths   []string
	infraSetting string
}

const defaultInfraPaths = "root.hcl,infrastructure/**"

func configFromEnv(ctx context.Context) (config, error) {
	c := config{
		branch:         setting("BRANCH", "main"),
		metricsAddress: metricsAddress(),
		heartbeatURL:   setting("HEARTBEAT_URL", ""),
		secretsDir:     setting("SECRETS_DIR", "/secrets"),
		workDir:        setting("WORK_DIR", run.ServerWork),
		cacheDir:       setting("CACHE_DIR", "/data/cache"),
		stateDir:       setting("STATE_DIR", run.ServerState),
		requestsDir:    setting("REQUESTS_DIR", store.ServerRequests),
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
	if !store.IsRepo(repo) {
		return c, errors.New("GRUNTLED_REPO must be owner/name")
	}
	if c.github.AppID == "" {
		return c, errors.New("GRUNTLED_GITHUB_APP_ID is required")
	}
	if _, _, err := publicurl.Parse(c.github.PublicURL); err != nil {
		return c, err
	}
	if err := heartbeatURL(c.heartbeatURL); err != nil {
		return c, err
	}
	if !git.ValidBranch(ctx, c.branch) {
		return c, errors.New("GRUNTLED_BRANCH must be the name of a branch")
	}
	var err error
	if c.pollInterval, err = time.ParseDuration(setting("POLL_INTERVAL", "1m")); err != nil || c.pollInterval <= 0 {
		return c, errors.New("GRUNTLED_POLL_INTERVAL must be a duration such as 1m")
	}
	if c.runTimeout, err = time.ParseDuration(setting("RUN_TIMEOUT", "30m")); err != nil || c.runTimeout <= 0 {
		return c, errors.New("GRUNTLED_RUN_TIMEOUT must be a duration such as 30m")
	}
	if c.shutdownTimeout, err = time.ParseDuration(setting("SHUTDOWN_TIMEOUT", "15m")); err != nil || c.shutdownTimeout <= 0 {
		return c, errors.New("GRUNTLED_SHUTDOWN_TIMEOUT must be a duration such as 15m")
	}
	if c.retention.Applies, err = period("RETAIN_APPLIES", "90d"); err != nil {
		return c, err
	}
	if c.retention.Others, err = period("RETAIN_RUNS", "30d"); err != nil {
		return c, err
	}
	for _, dir := range []*string{&c.workDir, &c.cacheDir, &c.stateDir, &c.requestsDir} {
		if *dir, err = filepath.Abs(*dir); err != nil {
			return c, err
		}
	}
	if c.run, err = run.ConfigFromEnv(filepath.Join(c.workDir, planDir)); err != nil {
		return c, err
	}
	c.run.State, c.run.WorkDir = c.stateDir, c.workDir
	if c.applyOnPush, err = isOn("APPLY_ON_PUSH"); err != nil {
		return c, err
	}
	if err := clock.CheckZone(); err != nil {
		return c, err
	}
	if c.applySchedule, err = schedule("APPLY_SCHEDULE"); err != nil {
		return c, err
	}
	if c.driftSchedule, err = schedule("DRIFT_SCHEDULE"); err != nil {
		return c, err
	}
	if c.driftIssue, err = isOn("DRIFT_ISSUE"); err != nil {
		return c, err
	}
	if c.driftIssue && c.driftSchedule == nil {
		return c, errors.New("GRUNTLED_DRIFT_ISSUE needs a GRUNTLED_DRIFT_SCHEDULE, or nothing would ever update the issue")
	}
	if c.retry, err = run.RetryFromEnv(); err != nil {
		return c, err
	}
	c.infraSetting = setting("INFRA_PATHS", defaultInfraPaths)
	c.infraPaths, err = parseInfraPaths(c.infraSetting, c.run.WorkingDir)
	return c, err
}

// applies reports whether the server applies the branch, for whatever reason.
func (c config) applies() bool { return c.applyOnPush || c.applySchedule != nil }

// isOn reads a setting that is off by default.
func isOn(name string) (bool, error) {
	switch setting(name, "false") {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("GRUNTLED_%s must be true or false", name)
}

func schedule(name string) (*cron.Schedule, error) {
	text := setting(name, "")
	if text == "" {
		return nil, nil
	}
	schedule, err := cron.Parse(text)
	if err != nil {
		return nil, fmt.Errorf("GRUNTLED_%s can't be used: %w", name, err)
	}
	return schedule, nil
}

// comparison names everything that decides whether a commit changes infrastructure files.
func (c config) comparison() string {
	return fmt.Sprintf("%q %q %q", c.branch, c.run.WorkingDir, c.infraSetting)
}

// period reads a setting that is a number of days, such as 30d, or any other duration.
func period(name, missing string) (time.Duration, error) {
	value := setting(name, missing)
	period, err := time.ParseDuration(value)
	if number, inDays := strings.CutSuffix(value, "d"); inDays {
		const day = 24 * time.Hour
		var days uint64
		// So many days are still a valid duration.
		if days, err = strconv.ParseUint(number, 10, 16); err == nil {
			period = time.Duration(days) * day
		}
	}
	if err != nil || period <= 0 {
		return 0, fmt.Errorf("GRUNTLED_%s must be a period such as 30d or 12h", name)
	}
	return period, nil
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
		return nil, reason.Wrap("Terragrunt's secrets can't be read", err)
	}
	var env []string
	for _, entry := range entries {
		// Kubernetes keeps the real files in hidden directories and links to them.
		if entry.Name()[0] == '.' {
			continue
		}
		if !variableName.MatchString(entry.Name()) {
			return nil, reason.Wrap("a Terragrunt secret has a name that no environment variable can have",
				fmt.Errorf("%s: %q", dir, entry.Name()))
		}
		value, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, reason.Wrap("Terragrunt's secrets can't be read", err)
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
