// Package server watches a repo on GitHub and plans its pull requests.
package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/clock"
	"github.com/mirceanton/gruntled/internal/disk"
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
	config config
	forge  forge.Forge
	log    *slog.Logger
	queue  *queue.Queue
	// retries holds the commits that couldn't be planned yet, and posts those whose results couldn't be posted yet.
	retries, posts *retries
	// wake makes the next poll happen now.
	wake chan struct{}
	// unposted holds the commits whose results the last poll found unposted.
	unposted chan []store.PullRequest
	// polled holds what the last polls found out about open pull requests, for the cleanup. Only polls use lists.
	polled chan store.OpenPullRequests
	lists  recentLists
	// history remembers the runs on disk, and backlog the commits that wait for one.
	history *store.History
	backlog backlog
	// pollProblems and cleanupProblems are what was wrong the last time.
	pollProblems, cleanupProblems reported
	// monitor is what the metrics and the health check know.
	monitor *monitor
	// reporting protects the file with the details of the last problem. claiming can be locked while it is held.
	reporting sync.Mutex
}

// Run plans pull requests until ctx is cancelled. Its configuration comes from the environment. What it writes to log
// can be public, so for an error that is only the reason, and the details go to a file in the work directory.
//
// These go on at once, so that none has to wait for another: polling, which can cancel a plan that is outdated at any time, the
// work in the queue, posting results, which can take long when GitHub is slow, deleting old runs, and answering requests for the
// metrics and the health check.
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
	listener, err := listen(ctx, config.metricsAddress)
	if err != nil {
		return err
	}
	s := newServer(config, forge.NewGitHub(config.github), slog.New(slog.NewTextHandler(log, nil)))
	s.log.Info("watching pull requests", "repo", config.github.Repo, "branch", config.branch, "interval", config.pollInterval)
	stopServing := s.serve(listener)
	defer stopServing()
	s.run(ctx)
	s.log.Info("stopped")
	return nil
}

func newServer(config config, github forge.Forge, log *slog.Logger) *server {
	clock := clock.System()
	s := &server{
		config: config, forge: github, log: log,
		retries: newRetries(config.pollInterval), posts: newRetries(config.pollInterval),
		wake: make(chan struct{}, 1), unposted: make(chan []store.PullRequest, 1),
		polled: make(chan store.OpenPullRequests, 1), monitor: newMonitor(config.pollInterval, config.run.Results, clock),
		history: store.NewHistory(config.run.Results, clock),
	}
	s.queue = queue.New(s.do)
	return s
}

// run returns once ctx is cancelled and everything it started is gone.
func (s *server) run(ctx context.Context) {
	var working sync.WaitGroup
	working.Go(func() { s.queue.Run(ctx) })
	working.Go(func() { s.postResults(ctx) })
	working.Go(func() { s.deleteOldRuns(ctx) })
	s.watch(ctx)
	working.Wait()
}

// watch polls GitHub until ctx is cancelled. Only a list that fails makes it wait longer. While the list works, new
// commits must be noticed soon, whatever else is wrong.
func (s *server) watch(ctx context.Context) {
	wait := s.config.pollInterval
	var next time.Time
	for woken := false; ctx.Err() == nil; {
		s.monitor.pollStarts()
		if s.poll(ctx) {
			wait = s.config.pollInterval
			next = time.Now().Add(wait)
		} else if !woken {
			wait = longer(wait, s.config.pollInterval)
			next = time.Now().Add(wait)
			if ctx.Err() == nil {
				s.log.Warn("GitHub is unavailable, waiting", "wait", wait)
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Until(next)):
			woken = false
		// If this poll fails, the next one comes when it would have come anyway.
		case <-s.wake:
			woken = true
		}
	}
}

// pollNow makes watch poll right away. Never call it after a failure, or failures could follow each other without a wait.
func (s *server) pollNow() {
	select {
	case s.wake <- struct{}{}:
	default:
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

// poll queues a plan for every open pull request that needs one, drops the plans that are outdated and hands over the
// results that must be posted. It reports whether GitHub was available.
func (s *server) poll(ctx context.Context) (available bool) {
	open, err := s.list(ctx)
	replace(s.polled, s.lists.add(open, err == nil))
	if err != nil {
		return !errors.Is(err, forge.ErrUnavailable)
	}
	s.monitor.pollWorked()
	// This comes before the plans are queued, because they take their titles from it.
	s.saveStatus(open)
	commits := s.commits(open)
	isCurrent := func(pr store.PullRequest) bool { return slices.Contains(commits, pr) }
	s.retries.keep(isCurrent)
	s.posts.keep(isCurrent)
	var unposted, waiting []store.PullRequest
	var problems []problem
	for _, pr := range commits {
		saved, due, err := s.find(pr)
		if saved == nil {
			waiting = append(waiting, pr)
		}
		switch {
		case err != nil:
			problems = append(problems, problem{fmt.Sprintf("%d %v", pr.Number, err), "could not update the pull request", err,
				[]any{"pr", pr.Number, "commit", pr.Head}})
		case saved != nil:
			if !saved.Posted() && s.posts.due(pr) {
				unposted = append(unposted, pr)
			}
		case due:
			s.queue.Add(queue.Item{Kind: queue.Plan, PR: pr.Number, Commit: pr.Head})
		}
	}
	s.pollProblems.update(s, problems, true)
	s.backlog.set(waiting)
	s.queue.KeepPlans(func(item queue.Item) bool {
		return isCurrent(store.PullRequest{Number: item.PR, Head: item.Commit})
	})

	// Only the newest list matters.
	replace(s.unposted, unposted)
	return true
}

// list returns the open pull requests. It reports an error itself.
func (s *server) list(ctx context.Context) ([]forge.PullRequest, error) {
	open, err := s.forge.ListPullRequests(ctx)
	if err != nil && ctx.Err() == nil {
		s.report("could not list pull requests", err)
	}
	return open, err
}

// commits returns the newest commit of each pull request that this server plans.
func (s *server) commits(open []forge.PullRequest) (commits []store.PullRequest) {
	for _, pr := range open {
		if s.skipped(pr) == "" {
			commits = append(commits, store.PullRequest{Number: pr.Number, Head: pr.Head})
		}
	}
	return commits
}

// skipped returns why a pull request is never planned, or nothing if it is.
func (s *server) skipped(pr forge.PullRequest) store.Skipped {
	switch {
	case pr.Fork:
		// A fork's code must never run here, because it would run with the secrets.
		return store.SkippedFork
	case pr.Base != s.config.branch:
		// Merging it changes nothing that is applied. If its target changes, a later poll plans it.
		return store.SkippedOtherBranch
	}
	return ""
}

// saveStatus saves what a poll found, because the private UI has no access to GitHub.
func (s *server) saveStatus(open []forge.PullRequest) {
	status := store.ServerStatus{Repo: s.config.github.Repo, Branch: s.config.branch, PolledAt: time.Now(),
		// Rounded up, so that a short interval doesn't look like an unknown one.
		PollInterval:  int64(math.Ceil(s.config.pollInterval.Seconds())),
		RetainApplies: int64(math.Ceil(s.config.retention.Applies.Seconds())), RetainRuns: int64(math.Ceil(s.config.retention.Others.Seconds()))}
	for _, pr := range open {
		status.PullRequests = append(status.PullRequests,
			store.OpenPullRequest{Number: pr.Number, Title: pr.Title, Head: pr.Head, Skipped: s.skipped(pr)})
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

// postResults posts what polls find unposted until ctx is cancelled.
func (s *server) postResults(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case unposted := <-s.unposted:
			// A result that failed before may take long to fail again, so the others go first.
			slices.SortStableFunc(unposted, func(a, b store.PullRequest) int {
				return cmp.Compare(s.posts.waited(a), s.posts.waited(b))
			})
			for _, pr := range unposted {
				// A newer list has everything that is left of this one, and may have results that are more urgent.
				if !s.tryPost(ctx, pr) || len(s.unposted) > 0 {
					break
				}
			}
		}
	}
}

// tryPost posts a result, unless it is outdated or has to wait. If that fails, the result has to wait longer than the
// last time, and nothing else does. It returns false if pull requests can't be listed, because then no result can be
// posted. The next poll that works finds them all again.
func (s *server) tryPost(ctx context.Context, pr store.PullRequest) bool {
	// The list may be from before the last attempt ended.
	if !s.posts.due(pr) {
		return true
	}
	// Posting the one before can have taken long, so the pull request may have changed since the last list.
	open, err := s.list(ctx)
	if err != nil {
		return false
	}
	if !slices.Contains(s.commits(open), pr) {
		return true
	}
	err = s.post(ctx, pr)
	switch {
	case ctx.Err() != nil:
		return false
	case err != nil:
		s.posts.postpone(pr, false)
		s.report("could not post the result", err, "pr", pr.Number, "commit", pr.Head)
	default:
		s.posts.forget(pr)
	}
	return true
}

// find returns the finished plan of a pull request's commit, if there is one. Otherwise due says whether to plan it now.
func (s *server) find(pr store.PullRequest) (saved *store.Run, due bool, err error) {
	saved, err = store.FindPlan(s.config.run.Results, pr)
	if err != nil {
		return nil, false, reason.Wrap("the saved runs can't be read", err)
	}
	return saved, saved == nil && s.retries.due(pr), nil
}

// post posts the result of a finished plan, unless that was done before. Results are read back from disk, so one that
// couldn't be posted is posted later, even after a restart.
func (s *server) post(ctx context.Context, pr store.PullRequest) error {
	run, _, err := s.find(pr)
	if err != nil || run == nil || run.Posted() {
		return err
	}
	summary, err := run.Summary()
	if err != nil {
		return reason.Wrap("the saved result can't be read", err)
	}
	if err := s.forge.SetCheck(ctx, pr.Head, summary); err != nil {
		s.log.Warn("the result is kept and will be posted later", "pr", pr.Number, "run", run.ID)
		return err
	}
	s.log.Info("posted the check", "pr", pr.Number, "run", run.ID, "result", summary.Result, "risk", summary.Risk)
	if err := run.MarkPosted(time.Now()); err != nil {
		return reason.Wrap("the run can't be marked as posted", err)
	}
	return nil
}

// do does what the queue says is next.
func (s *server) do(ctx context.Context, item queue.Item) {
	switch item.Kind {
	case queue.Plan:
		s.planCommit(ctx, item)
	default:
		s.log.Error("the server can't do this kind of work yet", "kind", int(item.Kind))
	}
}

// planCommit makes one attempt to plan a pull request's commit.
func (s *server) planCommit(ctx context.Context, item queue.Item) {
	pr := store.PullRequest{Number: item.PR, Head: item.Commit}
	about := []any{"pr", pr.Number, "commit", pr.Head}
	// An attempt can end just after a poll found that there was none, and then the poll queues another one.
	if _, due, err := s.find(pr); err != nil || !due {
		return
	}
	s.log.Info("planning", about...)
	planErr := s.plan(ctx, pr)
	s.history.SetRunning("")
	saved, _, err := s.find(pr)
	s.backlog.end(pr, saved != nil)
	if ctx.Err() != nil {
		// The poll that cancelled it has queued what follows. If the run was saved as finished, the next one posts it.
		s.log.Info("the plan was cancelled", about...)
		return
	}
	if err != nil || saved == nil {
		// There is nothing to post, and another attempt has to wait.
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
	s.pollNow()
}

// plan plans a pull request as it would be after merging it. If it returns an error without saving a run that failed,
// nothing is known about the pull request yet.
//
// A problem that a pull request can't cause is tried again for as long as it lasts. If the pull request may have caused
// it, there are only a few attempts, with longer and longer waits. The last one counts against the pull request.
//
// If ctx is cancelled, the attempt doesn't count. Otherwise it may take as long as the time limit. So everything that can
// take long uses limited, and ctx only says whether the attempt was cancelled. What happens after the limit, such as saving
// a run that failed, uses ctx too.
func (s *server) plan(ctx context.Context, pr store.PullRequest) error {
	limited, stop := context.WithTimeout(ctx, s.config.runTimeout)
	defer stop()
	config := s.config.run
	config.PullRequest, config.Title, config.Started = &pr, s.title(pr.Number), s.history.SetRunning
	var err error
	if config.Env, err = s.config.terragruntEnv(); err != nil {
		return err
	}
	if err := s.check(limited, config.Env); err != nil {
		return err
	}
	space := s.config.watchSpace()
	defer space.stop()

	repo := filepath.Join(s.config.workDir, cloneDir)
	err = s.forge.Fetch(limited, repo, s.config.branch, pr.Head)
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
		default:
			s.retries.postpone(pr, false)
			return err
		}
	}

	if err := s.keepUnsavedState(); err != nil {
		s.retries.postpone(pr, false)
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
	case limited.Err() != nil:
		return s.failAttempt(ctx, pr, config, reason.Wrap("checking out the commit took longer than GRUNTLED_RUN_TIMEOUT", err))
	case errors.Is(err, git.ErrBranch):
		s.retries.postpone(pr, false)
		return reason.Wrap("GRUNTLED_BRANCH can't be checked out", err)
	default:
		return s.failAttempt(ctx, pr, config, reason.Wrap("the merged commit could not be checked out", err))
	}

	switch files, err := terragrunt.UnsavedState(config.Repo); {
	case err != nil:
		return s.failAttempt(ctx, pr, config, reason.Wrap("the merged commit can't be searched for an errored.tfstate", err))
	case len(files) > 0:
		// It is committed, so deleting the checkout loses nothing. Left there, it would look like one that a plan left.
		return errors.Join(reason.New("the commit contains an errored.tfstate"), disk.RemoveAll(config.Repo),
			run.Fail(ctx, config, result.KindPlan, fmt.Sprintf("Recover the states in these files and remove them from the commit: %q", files)))
	}

	var excused error
	if !s.retries.lastAttempt(pr) {
		config.Excuse = func(failure error) error {
			excused = s.excuse(ctx, config.Env, space, failure)
			return excused
		}
	}
	s.backlog.start(pr)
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

// keepUnsavedState moves the last plan's checkout out of the way if it holds a state that couldn't be saved, or may hold one,
// because the next checkout replaces it. A plan saves no state itself, but a hook in it can apply something.
func (s *server) keepUnsavedState() error {
	checkout := s.config.run.Repo
	if _, err := os.Lstat(checkout); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	files, err := terragrunt.UnsavedState(checkout)
	if err == nil && len(files) == 0 {
		return nil
	}
	kept := filepath.Join(s.config.workDir, "unsaved-"+time.Now().UTC().Format("20060102T150405.000000000Z"))
	// The block comes first. It is about the whole work directory, so it is right wherever the checkout is after a crash or a
	// failure, and one is enough for all of them.
	blocks, listErr := block.List(s.config.stateDir)
	if listErr != nil || !slices.ContainsFunc(blocks, func(b block.Block) bool { return b.Dir == s.config.workDir }) {
		if err := block.Add(s.config.stateDir, block.Block{Dir: s.config.workDir, Checkout: block.AnyCheckout}); err != nil {
			return reason.Wrap("a plan's hook left a state that isn't saved, and applies can't be blocked because of it", errors.Join(listErr, err))
		}
	}
	if err := os.Rename(checkout, kept); err != nil {
		return reason.Wrap("a plan's hook left a state that isn't saved, and its checkout can't be moved out of the way", err)
	}
	s.report("a plan's hook may have left a state that isn't saved, so applies are blocked",
		reason.Wrap("a state must be recovered", errors.Join(err, fmt.Errorf("the checkout is now in %s: %q", kept, files))))
	return nil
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
	// What is left of the plan's time says nothing about the server, so this has the whole limit for itself.
	return s.check(ctx, env)
}

// check returns an error if this server can't plan anything at the moment, or can't tell within the time limit.
func (s *server) check(ctx context.Context, env []string) error {
	limited, stop := context.WithTimeout(ctx, s.config.runTimeout)
	defer stop()
	err := s.config.check(limited, env)
	if err != nil && errors.Is(limited.Err(), context.DeadlineExceeded) {
		return reason.Wrap("the server's check of itself took longer than GRUNTLED_RUN_TIMEOUT", err)
	}
	return err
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
