// Package server watches a repo on GitHub and plans its pull requests.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/process"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

const (
	// maxWait is the longest wait between polls while GitHub is unavailable, and between attempts to plan a commit.
	maxWait = 15 * time.Minute
	// maxAttempts is how many plans of a commit may fail for a reason that seems to have nothing to do with it. A commit
	// can cause such failures too, for example by using up all memory, so it can't have more.
	maxAttempts = 5
)

type server struct {
	config config
	forge  forge.Forge
	log    *slog.Logger
	// retries holds the commits that couldn't be planned yet.
	retries map[store.PullRequest]retry
}

// retry says when to try to plan a commit again.
type retry struct {
	wait  time.Duration
	after time.Time
	// attempts counts the plans that failed after the commit was fetched.
	attempts int
}

// Run plans pull requests until ctx is cancelled. Its configuration comes from the environment. What it writes to log
// can be public, so for an error that is only the reason, and the details go to a file in the work directory.
func Run(ctx context.Context, log io.Writer) error {
	config, err := configFromEnv(ctx)
	if err != nil {
		return err
	}
	// Any other problem with the directory can be temporary, so it is reported when there is something to plan.
	if err := config.claim(); errors.Is(err, errForeign) {
		return err
	}
	s := &server{
		config: config, forge: forge.NewGitHub(config.github), log: slog.New(slog.NewTextHandler(log, nil)),
		retries: map[store.PullRequest]retry{},
	}
	s.log.Info("watching pull requests", "repo", config.github.Repo, "branch", config.branch, "interval", config.pollInterval)
	for wait := config.pollInterval; ; {
		if s.poll(ctx) {
			wait = config.pollInterval
		} else {
			wait = min(2*wait, max(maxWait, config.pollInterval))
			if ctx.Err() == nil {
				s.log.Warn("GitHub is unavailable, waiting", "wait", wait)
			}
		}
		select {
		case <-ctx.Done():
			s.log.Info("stopped")
			return nil
		case <-time.After(wait):
		}
	}
}

// report logs why something failed, and saves the details where only the owner can read them.
func (s *server) report(message string, err error, about ...any) {
	s.log.Error(message, append(about, "reason", reason.Of(err))...)
	if s.config.claim() == nil {
		details := fmt.Sprintf("%s %s %v\n%v\n", time.Now().UTC().Format(time.RFC3339), message, about, err)
		// Without the file there is still the log.
		_ = os.WriteFile(filepath.Join(s.config.workDir, problemFile), []byte(details), 0o600)
	}
}

// poll brings every open pull request up to date. What didn't work is tried again by the next poll. It reports whether
// GitHub was available, because only then is there no reason to wait longer.
func (s *server) poll(ctx context.Context) (available bool) {
	open, err := s.forge.ListPullRequests(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.report("could not list pull requests", err)
		}
		return !errors.Is(err, forge.ErrUnavailable)
	}
	maps.DeleteFunc(s.retries, func(old store.PullRequest, _ retry) bool {
		return !slices.ContainsFunc(open, func(pr forge.PullRequest) bool { return pr.Number == old.Number && pr.Head == old.Head })
	})
	s.saveStatus(open)
	available = true
	for _, pr := range open {
		// A fork's code must never run here, because it would run with the secrets.
		if pr.Fork {
			continue
		}
		// Merging it changes nothing that is applied. If its target changes, a later poll plans it.
		if pr.Base != s.config.branch {
			continue
		}
		if err := s.update(ctx, store.PullRequest{Number: pr.Number, Head: pr.Head}); err != nil {
			if ctx.Err() != nil {
				return available
			}
			s.report("could not update the pull request", err, "pr", pr.Number, "commit", pr.Head)
			available = available && !errors.Is(err, forge.ErrUnavailable)
		}
	}
	return available
}

// saveStatus saves what the private UI can't know otherwise, because it has no access to GitHub.
func (s *server) saveStatus(open []forge.PullRequest) {
	status := store.ServerStatus{Repo: s.config.github.Repo, Branch: s.config.branch, PolledAt: time.Now(),
		// Rounded up, so that a short interval doesn't look like an unknown one.
		PollInterval: int64(math.Ceil(s.config.pollInterval.Seconds()))}
	for _, pr := range open {
		saved := store.OpenPullRequest{Number: pr.Number, Title: pr.Title, Head: pr.Head}
		switch {
		case pr.Fork:
			saved.Skipped = store.SkippedFork
		case pr.Base != s.config.branch:
			saved.Skipped = store.SkippedOtherBranch
		}
		status.PullRequests = append(status.PullRequests, saved)
	}
	if err := store.SaveServerStatus(s.config.run.Results, status); err != nil {
		s.report("could not save the status for the private UI", reason.Wrap("GRUNTLED_RESULTS_DIR can't be written to", err))
	}
}

// title returns the title of a pull request that saveStatus saved last. If it couldn't save the last poll, that is an older
// title or nothing, which is good enough for something that only readers see.
func (s *server) title(number int) string {
	status, err := store.ReadServerStatus(s.config.run.Results)
	if err != nil || status == nil {
		return ""
	}
	for _, pr := range status.PullRequests {
		if pr.Number == number {
			return pr.Title
		}
	}
	return ""
}

// update plans a pull request's commit and posts the result, unless that was done before. Results are read back from
// disk, so one that couldn't be posted is posted later, even after a restart.
func (s *server) update(ctx context.Context, pr store.PullRequest) error {
	saved, err := store.FindPlan(s.config.run.Results, pr)
	if err != nil {
		return reason.Wrap("the saved runs can't be read", err)
	}
	if saved == nil {
		if time.Now().Before(s.retries[pr].after) {
			return nil
		}
		s.log.Info("planning", "pr", pr.Number, "commit", pr.Head)
		planErr := s.plan(ctx, pr)
		if saved, err = store.FindPlan(s.config.run.Results, pr); err != nil || saved == nil {
			return errors.Join(planErr, err)
		}
		delete(s.retries, pr)
		if planErr != nil {
			// The run was saved as failed, so there is a result to post.
			s.report("the plan failed", planErr, "run", saved.ID)
		}
	}
	if saved.Posted() {
		return nil
	}
	summary, err := saved.Summary()
	if err != nil {
		return reason.Wrap("the saved result can't be read", err)
	}
	if err := s.forge.SetCheck(ctx, pr.Head, summary); err != nil {
		s.log.Warn("the result is kept and will be posted later", "pr", pr.Number, "run", saved.ID)
		return err
	}
	s.log.Info("posted the check", "pr", pr.Number, "run", saved.ID, "result", summary.Result, "risk", summary.Risk)
	if err := saved.MarkPosted(time.Now()); err != nil {
		return reason.Wrap("the run can't be marked as posted", err)
	}
	return nil
}

// plan plans a pull request as it would be after merging it. If it returns an error without saving a run that failed,
// nothing is known about the pull request yet.
//
// A problem that a pull request can't cause is tried again for as long as it lasts. If the pull request may have caused
// it, there are only a few attempts, with longer and longer waits. The last one counts against the pull request.
func (s *server) plan(ctx context.Context, pr store.PullRequest) error {
	config := s.config.run
	config.PullRequest, config.Title = &pr, s.title(pr.Number)
	var err error
	if config.Env, err = s.config.terragruntEnv(); err != nil {
		return err
	}
	if err := s.config.check(ctx, config.Env); err != nil {
		return err
	}
	space := s.config.watchSpace()
	defer space.stop()

	repo := filepath.Join(s.config.workDir, cloneDir)
	if err := s.forge.Fetch(ctx, repo, s.config.branch, pr.Head); err != nil {
		full := space.problem()
		switch {
		case ctx.Err() != nil:
			return err
		// Both can mean that the commit is too big.
		case full != nil:
			return s.failAttempt(ctx, pr, config, reason.Wrap(reason.Of(full), errors.New(err.Error())))
		case errors.Is(err, git.ErrSlow):
			return s.failAttempt(ctx, pr, config, err)
		// Without GitHub, polls slow down instead.
		case !errors.Is(err, forge.ErrUnavailable):
			s.postpone(pr, false)
		}
		return err
	}

	err = git.CheckOutMerged(ctx, repo, config.Repo, s.config.branch, pr.Head)
	var unusable *git.UnusableError
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return err
	case errors.As(err, &unusable):
		return errors.Join(reason.Wrap(unusable.Reason, err), run.Fail(ctx, config, result.KindPlan, unusable.Details))
	case errors.Is(err, git.ErrBranch):
		s.postpone(pr, false)
		return reason.Wrap("GRUNTLED_BRANCH can't be checked out", err)
	default:
		return s.failAttempt(ctx, pr, config, reason.Wrap("the merged commit could not be checked out", err))
	}

	var excused error
	if !s.lastAttempt(pr) {
		config.Excuse = func(failure error) error {
			excused = s.excuse(ctx, config.Env, space, failure)
			return excused
		}
	}
	if _, err = run.Execute(ctx, config, result.KindPlan); err != nil && ctx.Err() == nil {
		s.postpone(pr, excused != nil)
	}
	return err
}

// excuse returns why a plan may have failed for a reason that has nothing to do with the pull request, or nil.
func (s *server) excuse(ctx context.Context, env []string, space *spaceWatch, failure error) error {
	switch {
	case process.Killed(failure):
		return reason.New("Terragrunt or git was killed")
	// Neither has run anything from the pull request yet.
	case errors.Is(failure, git.ErrSubmodules):
		return reason.New("git can't read the checkout")
	case errors.Is(failure, terragrunt.ErrStandIn):
		return reason.New("GRUNTLED_SCRATCH_DIR can't be used")
	}
	if err := space.problem(); err != nil {
		return err
	}
	return s.config.check(ctx, env)
}

// lastAttempt reports whether the next failure counts against the pull request.
func (s *server) lastAttempt(pr store.PullRequest) bool {
	return s.retries[pr].attempts+1 >= maxAttempts
}

// failAttempt postpones a commit that may have caused a problem. After the last attempt, it saves a run that failed.
func (s *server) failAttempt(ctx context.Context, pr store.PullRequest, config run.Config, err error) error {
	last := s.lastAttempt(pr)
	s.postpone(pr, true)
	if last {
		return errors.Join(err, run.Fail(ctx, config, result.KindPlan, err.Error()))
	}
	return err
}

// postpone makes the next attempt to plan a commit wait longer than the last. counts says whether this attempt is one of
// maxAttempts.
func (s *server) postpone(pr store.PullRequest, counts bool) {
	next := s.retries[pr]
	next.wait = min(max(2*next.wait, s.config.pollInterval), max(maxWait, s.config.pollInterval))
	next.after = time.Now().Add(next.wait)
	if counts {
		next.attempts++
	}
	s.retries[pr] = next
}

// trimNewline removes the line end that most editors and tools add to a file.
func trimNewline(value []byte) string {
	return strings.TrimSuffix(strings.TrimSuffix(string(value), "\n"), "\r")
}
