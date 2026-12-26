// Package server watches a repo on GitHub and plans its pull requests.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mirceanton/gruntled/internal/forge"
	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/process"
	"github.com/mirceanton/gruntled/internal/queue"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

type server struct {
	config  config
	forge   forge.Forge
	log     *slog.Logger
	queue   *queue.Queue
	retries *retries
	// saved wakes up polling when there is a result to post.
	saved chan struct{}
	// noCommits means that the last commit that was wanted couldn't be downloaded because GitHub was unavailable.
	noCommits atomic.Bool
	// reporting protects the file with the details of the last problem.
	reporting sync.Mutex
}

// Run plans pull requests until ctx is cancelled. Its configuration comes from the environment. What it writes to log
// can be public, so for an error that is only the reason, and the details go to a file in the work directory.
//
// Polling goes on during a plan, so that a plan that is outdated can be cancelled. Only polling posts results.
func Run(ctx context.Context, log io.Writer) error {
	config, err := configFromEnv(ctx)
	if err != nil {
		return err
	}
	// The other server's files must be left alone, so this comes first.
	unlock, err := config.lock()
	if err != nil {
		return err
	}
	defer unlock()
	// Any other problem with the directory can be temporary, so it is reported when there is something to plan.
	if err := config.claim(); errors.Is(err, errForeign) {
		return err
	}
	s := &server{
		config: config, forge: forge.NewGitHub(config.github), log: slog.New(slog.NewTextHandler(log, nil)),
		retries: newRetries(config.pollInterval), saved: make(chan struct{}, 1),
	}
	s.queue = queue.New(s.do)
	s.log.Info("watching pull requests", "repo", config.github.Repo, "branch", config.branch, "interval", config.pollInterval)
	var working sync.WaitGroup
	working.Go(func() { s.queue.Run(ctx) })
	s.watch(ctx)
	working.Wait()
	s.log.Info("stopped")
	return nil
}

// watch polls GitHub until ctx is cancelled.
func (s *server) watch(ctx context.Context) {
	for wait := s.config.pollInterval; ctx.Err() == nil; {
		if s.poll(ctx) {
			wait = s.config.pollInterval
		} else {
			wait = min(2*wait, max(maxWait, s.config.pollInterval))
			if ctx.Err() == nil {
				s.log.Warn("GitHub is unavailable, waiting", "wait", wait)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		case <-s.saved:
		}
	}
}

// report logs why something failed, and saves the details where only the owner can read them.
func (s *server) report(message string, err error, about ...any) {
	s.reporting.Lock()
	defer s.reporting.Unlock()
	s.log.Error(message, append(about, "reason", reason.Of(err))...)
	if s.config.claim() == nil {
		details := fmt.Sprintf("%s %s %v\n%v\n", time.Now().UTC().Format(time.RFC3339), message, about, err)
		// Without the file there is still the log.
		_ = os.WriteFile(filepath.Join(s.config.workDir, problemFile), []byte(details), 0o600)
	}
}

// poll queues a plan for every open pull request that needs one, drops the plans that are outdated and posts results.
// What didn't work is tried again by the next poll. It reports whether GitHub was available, because only then is there
// no reason to wait longer.
func (s *server) poll(ctx context.Context) (available bool) {
	open, err := s.forge.ListPullRequests(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.report("could not list pull requests", err)
		}
		return !errors.Is(err, forge.ErrUnavailable)
	}
	s.retries.keep(func(old store.PullRequest) bool {
		return slices.ContainsFunc(open, func(pr forge.PullRequest) bool { return pr.Number == old.Number && pr.Head == old.Head })
	})
	current := map[queue.Item]bool{}
	var finished []*store.Run
	planning := false
	for _, pr := range open {
		// A fork's code must never run here, because it would run with the secrets.
		if pr.Fork {
			continue
		}
		// Merging it changes nothing that is applied. If its target changes, a later poll plans it.
		if pr.Base != s.config.branch {
			continue
		}
		saved, due, err := s.find(store.PullRequest{Number: pr.Number, Head: pr.Head})
		item := queue.Item{Kind: queue.Plan, PR: pr.Number, Commit: pr.Head}
		current[item] = true
		switch {
		case err != nil:
			s.report("could not update the pull request", err, "pr", pr.Number, "commit", pr.Head)
		case saved != nil:
			finished = append(finished, saved)
		case due:
			s.queue.Add(item)
			planning = true
		}
	}
	// This comes before anything that can take long, because the plan that is running may be outdated.
	s.queue.KeepPlans(func(item queue.Item) bool { return current[item] })

	if !planning {
		// Nothing would find out that commits can be downloaded again.
		s.noCommits.Store(false)
	}
	available = !s.noCommits.Load()
	for _, run := range finished {
		if err := s.post(ctx, run); err != nil {
			if ctx.Err() != nil {
				return available
			}
			s.report("could not post the result", err, "pr", run.PR(), "run", run.ID)
			available = available && !errors.Is(err, forge.ErrUnavailable)
		}
	}
	return available
}

// find returns the finished plan of a pull request's commit, if there is one. Otherwise due says whether to plan it now.
func (s *server) find(pr store.PullRequest) (saved *store.Run, due bool, err error) {
	saved, err = store.FindPlan(s.config.run.Results, pr)
	if err != nil {
		return nil, false, reason.Wrap("the saved runs can't be read", err)
	}
	return saved, saved == nil && s.retries.due(pr), nil
}

// post posts the result of a finished run, unless that was done before. Results are read back from disk, so one that
// couldn't be posted is posted later, even after a restart.
func (s *server) post(ctx context.Context, run *store.Run) error {
	if run.Posted() {
		return nil
	}
	summary, err := run.Summary()
	if err != nil {
		return reason.Wrap("the saved result can't be read", err)
	}
	if err := s.forge.SetCheck(ctx, run.Head(), summary); err != nil {
		s.log.Warn("the result is kept and will be posted later", "pr", run.PR(), "run", run.ID)
		return err
	}
	s.log.Info("posted the check", "pr", run.PR(), "run", run.ID, "result", summary.Result, "risk", summary.Risk)
	if err := run.MarkPosted(time.Now()); err != nil {
		return reason.Wrap("the run can't be marked as posted", err)
	}
	return nil
}

// do does what the queue says is next. Only plans are ever queued so far.
func (s *server) do(ctx context.Context, item queue.Item) {
	pr := store.PullRequest{Number: item.PR, Head: item.Commit}
	about := []any{"pr", pr.Number, "commit", pr.Head}
	// An attempt can end just after a poll found that there was none, and then the poll queues another one.
	if _, due, err := s.find(pr); err != nil || !due {
		return
	}
	s.log.Info("planning", about...)
	planErr := s.plan(ctx, pr)
	if ctx.Err() != nil {
		// Whether it is still wanted is up to the next poll. If the run was saved as finished, that posts it.
		s.log.Info("the plan was cancelled", about...)
		return
	}
	saved, _, err := s.find(pr)
	if err != nil || saved == nil {
		s.report("could not update the pull request", errors.Join(planErr, err), about...)
		return
	}
	s.retries.forget(pr)
	if planErr != nil {
		// The run was saved as failed, so there is a result to post.
		s.report("the plan failed", planErr, "run", saved.ID)
	} else {
		s.log.Info("planned", "pr", pr.Number, "run", saved.ID)
	}
	select {
	case s.saved <- struct{}{}:
	default:
	}
}

// plan plans a pull request as it would be after merging it. If it returns an error without saving a run that failed,
// nothing is known about the pull request yet.
//
// A problem that a pull request can't cause is tried again for as long as it lasts. If the pull request may have caused
// it, there are only a few attempts, with longer and longer waits. The last one counts against the pull request.
//
// If ctx is cancelled, the attempt doesn't count. Otherwise it may take as long as the time limit.
func (s *server) plan(ctx context.Context, pr store.PullRequest) error {
	limited, stop := context.WithTimeout(ctx, s.config.runTimeout)
	defer stop()
	config := s.config.run
	config.PullRequest = &pr
	var err error
	if config.Env, err = s.config.terragruntEnv(); err != nil {
		return err
	}
	if err := s.config.check(limited, config.Env); err != nil {
		return err
	}
	space := s.config.watchSpace()
	defer space.stop()

	repo := filepath.Join(s.config.workDir, cloneDir)
	err = s.forge.Fetch(limited, repo, s.config.branch, pr.Head)
	if ctx.Err() == nil {
		s.noCommits.Store(errors.Is(err, forge.ErrUnavailable) && limited.Err() == nil)
	}
	if err != nil {
		full := space.problem()
		switch {
		case ctx.Err() != nil:
			return err
		// All of these can mean that the commit is too big.
		case full != nil:
			return s.failAttempt(ctx, pr, config, reason.Wrap(reason.Of(full), errors.New(err.Error())))
		case limited.Err() != nil:
			return s.failAttempt(ctx, pr, config, reason.Wrap("fetching the commit took longer than GRUNTLED_RUN_TIMEOUT", err))
		case errors.Is(err, git.ErrSlow):
			return s.failAttempt(ctx, pr, config, err)
		// Without GitHub, polls slow down instead.
		case !errors.Is(err, forge.ErrUnavailable):
			s.retries.postpone(pr, false)
		}
		return err
	}

	err = git.CheckOutMerged(limited, repo, config.Repo, s.config.branch, pr.Head)
	var unusable *git.UnusableError
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return err
	case errors.As(err, &unusable):
		return errors.Join(reason.Wrap(unusable.Reason, err), run.Fail(ctx, config, result.KindPlan, unusable.Details))
	case errors.Is(err, git.ErrBranch):
		s.retries.postpone(pr, false)
		return reason.Wrap("GRUNTLED_BRANCH can't be checked out", err)
	default:
		return s.failAttempt(ctx, pr, config, reason.Wrap("the merged commit could not be checked out", err))
	}

	var excused error
	if !s.retries.lastAttempt(pr) {
		config.Excuse = func(failure error) error {
			excused = s.excuse(limited, config.Env, space, failure)
			return excused
		}
	}
	_, err = run.Execute(limited, config, result.KindPlan)
	switch {
	case err == nil || ctx.Err() != nil:
	// Trying again would only take as long again, while everything else waits.
	case errors.Is(err, run.ErrTimeLimit):
		return reason.Wrap("it took longer than GRUNTLED_RUN_TIMEOUT", err)
	default:
		s.retries.postpone(pr, excused != nil)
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

// failAttempt postpones a commit that may have caused a problem. After the last attempt, it saves a run that failed.
func (s *server) failAttempt(ctx context.Context, pr store.PullRequest, config run.Config, err error) error {
	last := s.retries.lastAttempt(pr)
	s.retries.postpone(pr, true)
	if last {
		return errors.Join(err, run.Fail(ctx, config, result.KindPlan, err.Error()))
	}
	return err
}

// trimNewline removes the line end that most editors and tools add to a file.
func trimNewline(value []byte) string {
	return strings.TrimSuffix(strings.TrimSuffix(string(value), "\n"), "\r")
}
