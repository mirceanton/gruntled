// Package server watches a repo on GitHub and plans its pull requests.
package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
	config config
	forge  forge.Forge
	log    *slog.Logger
	queue  *queue.Queue
	// answers remembers which answers were posted, as far as no run does.
	answers *answers
	// retries holds the commits that couldn't be planned yet.
	retries *retries
	// posts holds the commits whose answers couldn't be posted yet, for each part of an answer.
	posts map[part]*retries
	// wake makes the next poll happen now.
	wake chan struct{}
	// unposted holds what the last poll found unposted.
	unposted chan []posting
	// reporting protects the file with the details of the last problem. claiming can be locked while it is held.
	reporting sync.Mutex
}

// pullRequest is the newest commit of an open pull request.
type pullRequest struct {
	store.PullRequest
	title string
	// fork means that its code must never be fetched or run.
	fork bool
	// otherBranch means that it targets a branch that is never applied.
	otherBranch bool
}

// part is one of the places on GitHub where an answer is shown.
type part string

const (
	checkPart   part = "check"
	commentPart part = "comment"
)

// posting is a part of a pull request's answer that has to be posted.
type posting struct {
	pr   pullRequest
	part part
}

// Run plans pull requests until ctx is cancelled. Its configuration comes from the environment. What it writes to log
// can be public, so for an error that is only the reason, and the details go to a file in the work directory.
//
// Three things go on at once: polling, so that a plan that is outdated can be cancelled at any time, the work in the
// queue, and posting results, which can take long when GitHub is slow.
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
	s := newServer(config, forge.NewGitHub(config.github), slog.New(slog.NewTextHandler(log, nil)))
	s.log.Info("watching pull requests", "repo", config.github.Repo, "branch", config.branch, "interval", config.pollInterval)
	s.run(ctx)
	s.log.Info("stopped")
	return nil
}

func newServer(config config, github forge.Forge, log *slog.Logger) *server {
	s := &server{
		config: config, forge: github, log: log,
		retries: newRetries(config.pollInterval),
		posts:   map[part]*retries{checkPart: newRetries(config.pollInterval), commentPart: newRetries(config.pollInterval)},
		wake:    make(chan struct{}, 1), unposted: make(chan []posting, 1),
	}
	var err error
	if s.answers, err = loadAnswers(config.stateDir); err != nil {
		s.report("answers may be posted again", reason.Wrap("a file in GRUNTLED_STATE_DIR can't be read", err))
	}
	s.queue = queue.New(s.do)
	return s
}

// run returns once ctx is cancelled and everything it started is gone.
func (s *server) run(ctx context.Context) {
	var working sync.WaitGroup
	working.Go(func() { s.queue.Run(ctx) })
	working.Go(func() { s.postResults(ctx) })
	s.watch(ctx)
	working.Wait()
}

// watch polls GitHub until ctx is cancelled. Only a list that fails makes it wait longer. While the list works, new
// commits must be noticed soon, whatever else is wrong.
func (s *server) watch(ctx context.Context) {
	wait := s.config.pollInterval
	var next time.Time
	for woken := false; ctx.Err() == nil; {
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
	if err != nil {
		return !errors.Is(err, forge.ErrUnavailable)
	}
	// This comes before the plans are queued, because they take their titles from it.
	s.saveStatus(open)
	commits := s.commits(open)
	isCurrent := func(commit store.PullRequest) bool {
		return slices.ContainsFunc(commits, func(pr pullRequest) bool { return pr.PullRequest == commit })
	}
	s.retries.keep(isCurrent)
	for _, posts := range s.posts {
		posts.keep(isCurrent)
	}
	answered := make(map[int]bool)
	for _, pr := range commits {
		answered[pr.Number] = true
	}
	if err := s.answers.keep(answered); err != nil {
		s.report("could not forget closed pull requests", reason.Wrap(stateProblem, err))
	}
	var unposted []posting
	for _, pr := range commits {
		found, due, err := s.find(pr)
		switch {
		case err != nil:
			s.report("could not update the pull request", err, "pr", pr.Number, "commit", pr.Head)
		case found != nil:
			for _, part := range []part{checkPart, commentPart} {
				if !s.posted(pr, found, part) && s.posts[part].due(pr.PullRequest) {
					unposted = append(unposted, posting{pr, part})
				}
			}
		case due:
			s.queue.Add(queue.Item{Kind: queue.Plan, PR: pr.Number, Commit: pr.Head})
		}
	}
	s.queue.KeepPlans(func(item queue.Item) bool {
		return isCurrent(store.PullRequest{Number: item.PR, Head: item.Commit})
	})

	// Only the newest list matters. Nothing else sends, so there is room for it.
	select {
	case <-s.unposted:
	default:
	}
	s.unposted <- unposted
	return true
}

// list returns the open pull requests. It reports an error itself.
func (s *server) list(ctx context.Context) ([]pullRequest, error) {
	open, err := s.forge.ListPullRequests(ctx)
	if err != nil && ctx.Err() == nil {
		s.report("could not list pull requests", err)
	}
	return s.about(open), err
}

// about returns what decides whether pull requests are planned.
func (s *server) about(open []forge.PullRequest) (pullRequests []pullRequest) {
	for _, pr := range open {
		pullRequests = append(pullRequests, pullRequest{
			PullRequest: store.PullRequest{Number: pr.Number, Head: pr.Head}, title: pr.Title,
			fork: pr.Fork, otherBranch: pr.Base != s.config.branch,
		})
	}
	return pullRequests
}

// commits returns the pull requests that get an answer to their newest commit.
func (s *server) commits(open []pullRequest) (commits []pullRequest) {
	planned := make(map[string]bool)
	for _, pr := range open {
		planned[pr.Head] = planned[pr.Head] || !pr.fork && !pr.otherBranch
	}
	for _, pr := range open {
		// A check belongs to a commit, not to a pull request. So a fork that opens one with the commit of another could hide
		// a check that failed behind its own.
		if !pr.otherBranch && (!pr.fork || !planned[pr.Head]) {
			commits = append(commits, pr)
		}
	}
	return commits
}

// skipped returns why a pull request isn't planned, or nothing if it is. Nothing else decides this: plans, answers and what
// the private UI shows all follow from it.
func (s *server) skipped(pr pullRequest) result.NotPlanned {
	switch {
	case pr.otherBranch:
		// Merging it changes nothing that is applied. If its target changes, a later poll plans it.
		return result.OtherBranch
	case pr.fork:
		// A fork's code must never run here, because it would run with the secrets.
		return result.Fork
	case s.config.infraSetting != "" && s.answers.about(pr.Number).Unchanged == unchanged{pr.Head, s.config.infraSetting}:
		return result.NoInfrastructureChanges
	}
	return ""
}

// saveStatus saves what a poll found, because the private UI has no access to GitHub.
func (s *server) saveStatus(open []pullRequest) {
	status := store.ServerStatus{Repo: s.config.github.Repo, Branch: s.config.branch, PolledAt: time.Now(),
		// Rounded up, so that a short interval doesn't look like an unknown one.
		PollInterval: int64(math.Ceil(s.config.pollInterval.Seconds()))}
	for _, pr := range open {
		status.PullRequests = append(status.PullRequests,
			store.OpenPullRequest{Number: pr.Number, Title: pr.title, Head: pr.Head, Skipped: s.skipped(pr)})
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
			// An answer that failed before may take long to fail again, so the others go first. Anyone can open many pull
			// requests from forks, so those go last.
			waited := func(p posting) time.Duration { return s.posts[p.part].waited(p.pr.PullRequest) }
			isFork := func(p posting) int {
				if p.pr.fork {
					return 1
				}
				return 0
			}
			slices.SortStableFunc(unposted, func(a, b posting) int {
				return cmp.Or(cmp.Compare(isFork(a), isFork(b)), cmp.Compare(waited(a), waited(b)))
			})
			for _, next := range unposted {
				// A newer list has everything that is left of this one, and may have results that are more urgent.
				if !s.tryPost(ctx, next) || len(s.unposted) > 0 {
					break
				}
			}
		}
	}
}

// tryPost posts a part of an answer, unless it is outdated or has to wait. If that fails, that part has to wait longer than
// the last time, and nothing else does. It returns false if pull requests can't be listed, because then no result can be
// posted. The next poll that works finds them all again.
func (s *server) tryPost(ctx context.Context, next posting) bool {
	pr, posts := next.pr, s.posts[next.part]
	// The list may be from before the last attempt ended.
	if !posts.due(pr.PullRequest) {
		return true
	}
	// Posting the one before can have taken long, so the pull request may have changed since the last list. What is said
	// about a fork stays true, and there can be many of them, so no list is spent on those.
	if !pr.fork {
		open, err := s.list(ctx)
		if err != nil {
			return false
		}
		if !slices.ContainsFunc(s.commits(open), func(now pullRequest) bool { return now.PullRequest == pr.PullRequest && !now.fork }) {
			return true
		}
	}
	err := s.post(ctx, next)
	switch {
	case ctx.Err() != nil:
		return false
	case err != nil:
		posts.postpone(pr.PullRequest, false)
		s.report("could not post the "+string(next.part), err, "pr", pr.Number, "commit", pr.Head)
	default:
		posts.forget(pr.PullRequest)
	}
	return true
}

// stateProblem is why something couldn't be remembered.
const stateProblem = "GRUNTLED_STATE_DIR can't be written to"

// answer is what a pull request gets for its newest commit: the result of a run, or the reason why there is none.
type answer struct {
	// run is nil if nothing had to be planned, and then why says so.
	run *store.Run
	why result.NotPlanned
}

// id tells the answers to one commit apart.
func (a *answer) id() string {
	if a.run != nil {
		return a.run.ID
	}
	return string(a.why)
}

func (a *answer) summary(pr pullRequest) (result.PublicSummary, error) {
	if a.run != nil {
		return a.run.Summary()
	}
	summary := result.Summarise("", result.KindPlan, pr.Number, pr.Head[:7], terragrunt.Versions{}, nil)
	summary.NotPlanned = a.why
	return summary, nil
}

// find returns the answer to a pull request's commit, if there is one. Otherwise due says whether to plan it now.
func (s *server) find(pr pullRequest) (found *answer, due bool, err error) {
	if why := s.skipped(pr); why != "" {
		return &answer{why: why}, false, nil
	}
	run, err := store.FindPlan(s.config.run.Results, pr.PullRequest)
	switch {
	case err != nil:
		return nil, false, reason.Wrap("the saved runs can't be read", err)
	case run != nil:
		return &answer{run: run}, false, nil
	}
	return nil, s.retries.due(pr.PullRequest), nil
}

// posted reports whether GitHub has a part of an answer, or doesn't need it.
func (s *server) posted(pr pullRequest, found *answer, part part) bool {
	known, wanted := s.answers.about(pr.Number), shown{pr.Head, found.id()}
	switch {
	case part == checkPart && found.run != nil:
		return found.run.Posted()
	case part == checkPart:
		return known.Check == wanted
	// A fork is never planned, so there is no comment that could be outdated.
	case pr.fork:
		return true
	case found.run == nil && known.NoComment:
		return true
	default:
		return known.Comment == wanted
	}
}

// post posts a part of a pull request's answer, unless that was done before. Results are read back from disk, so one that
// couldn't be posted is posted later, even after a restart.
func (s *server) post(ctx context.Context, next posting) error {
	pr := next.pr
	found, _, err := s.find(pr)
	if err != nil || found == nil || s.posted(pr, found, next.part) {
		return err
	}
	summary, err := found.summary(pr)
	if err != nil {
		return reason.Wrap("the saved result can't be read", err)
	}
	var posted bool
	if next.part == checkPart {
		posted, err = s.forge.SetCheck(ctx, pr.Head, summary)
	} else {
		// If the server stops before it knows whether GitHub created the comment, the next one has to look for it.
		s.remember(pr, func(known *answered) { known.NoComment = false })
		posted, err = s.forge.UpsertComment(ctx, summary)
	}
	about := []any{"pr", pr.Number, "answer", found.id()}
	if err != nil {
		s.log.Warn("the "+string(next.part)+" will be posted later", about...)
		return err
	}
	if posted {
		if found.run != nil {
			about = append(about, "result", summary.Result, "risk", summary.Risk)
		}
		s.log.Info("posted the "+string(next.part), about...)
	}
	switch {
	case next.part == checkPart && found.run != nil:
		if err := found.run.MarkPosted(time.Now()); err != nil {
			return reason.Wrap("the run can't be marked as posted", err)
		}
	case next.part == checkPart:
		s.remember(pr, func(known *answered) { known.Check = shown{pr.Head, found.id()} })
	case posted:
		s.remember(pr, func(known *answered) { known.Comment = shown{pr.Head, found.id()} })
	default:
		s.remember(pr, func(known *answered) { known.Comment, known.NoComment = shown{}, true })
	}
	return nil
}

// remember updates what is known about a pull request. If it can't be saved, only a restart forgets it, so nothing has to be
// done again now.
func (s *server) remember(pr pullRequest, change func(*answered)) {
	if err := s.answers.update(pr.Number, change); err != nil {
		s.report("an answer may be worked out or posted again after a restart", reason.Wrap(stateProblem, err), "pr", pr.Number)
	}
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
	if _, due, err := s.find(pullRequest{PullRequest: pr}); err != nil || !due {
		return
	}
	s.log.Info("planning", about...)
	planErr := s.plan(ctx, pr)
	if ctx.Err() != nil {
		// The poll that cancelled it has queued what follows. If the run was saved as finished, the next one posts it.
		s.log.Info("the plan was cancelled", about...)
		return
	}
	found, _, err := s.find(pullRequest{PullRequest: pr})
	if planErr == nil && err == nil && found == nil {
		s.log.Info("the pull request was closed", about...)
		return
	}
	if err != nil || found == nil {
		// There is nothing to post, and another attempt has to wait.
		s.report("could not update the pull request", errors.Join(planErr, err), about...)
		return
	}
	s.retries.forget(pr)
	switch {
	case planErr != nil:
		// The run was saved as failed, so there is a result to post.
		s.report("the plan failed", planErr, "run", found.id())
	case found.run == nil:
		s.log.Info("nothing to plan", "pr", pr.Number, "answer", found.id())
	default:
		s.log.Info("planned", "pr", pr.Number, "run", found.id())
	}
	s.pollNow()
}

// plan plans a pull request as it would be after merging it, unless it changes no infrastructure. If it returns an error
// without saving a run that failed, nothing is known about the pull request yet.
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
	config.PullRequest, config.Title = &pr, s.title(pr.Number)
	// It was for another value of GRUNTLED_INFRA_PATHS, and must not come back once there is a plan.
	s.remember(pullRequest{PullRequest: pr}, func(known *answered) { known.Unchanged = unchanged{} })
	var err error
	config.Env, err = s.config.terragruntEnv()
	if err == nil {
		err = s.check(limited, config.Env)
	}
	if err != nil {
		// A pull request that needs no plan needs little of what can be wrong. If this fails too, it proves nothing.
		if s.config.claim() == nil && s.forge.Fetch(limited, s.clone(), s.config.branch, pr.Head) == nil {
			if changes, compareErr := s.compare(limited, pr); compareErr == nil && changes == nil {
				return nil
			}
		}
		return err
	}
	space := s.config.watchSpace()
	defer space.stop()

	repo := s.clone()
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

	changes, compareErr := s.compare(limited, pr)
	if compareErr == nil {
		if changes == nil {
			return nil
		}
		config.RemovedUnits = removedUnits(config.WorkingDir, changes)
	}
	// If the comparison failed, this normally fails too, and finds out why.
	err = git.CheckOutMerged(limited, repo, config.Repo, s.config.branch, pr.Head)
	if err == nil {
		err = compareErr
	}
	var unusable *git.UnusableError
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return err
	case errors.As(err, &unusable):
		var why result.NotPlanned
		if unusable.Conflict {
			why = result.MergeConflict
		}
		return errors.Join(reason.Wrap(unusable.Reason, err), run.Fail(ctx, config, result.KindPlan, why, unusable.Details))
	case limited.Err() != nil:
		return s.failAttempt(ctx, pr, config, reason.Wrap("checking out the commit took longer than GRUNTLED_RUN_TIMEOUT", err))
	case errors.Is(err, git.ErrBranch):
		s.retries.postpone(pr, false)
		return reason.Wrap("GRUNTLED_BRANCH can't be checked out", err)
	default:
		return s.failAttempt(ctx, pr, config, reason.Wrap("the merged commit could not be checked out", err))
	}

	var excused error
	if !s.retries.lastAttempt(pr) {
		config.Excuse = func(failure error) error {
			excused = s.excuse(ctx, config.Env, space, failure)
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

// clone returns the path of the bare repo that commits are fetched into.
func (s *server) clone() string { return filepath.Join(s.config.workDir, cloneDir) }

// compare returns what merging a commit, which must have been fetched, would change. If that can't affect a plan, it saves
// this as the pull request's answer and returns nil.
func (s *server) compare(ctx context.Context, pr store.PullRequest) (*git.Changes, error) {
	changes, err := git.CompareMerged(ctx, s.clone(), s.config.branch, pr.Head)
	if err != nil || changesInfrastructure(ctx, s.config.infraPaths, changes) {
		return changes, err
	}
	s.remember(pullRequest{PullRequest: pr}, func(known *answered) { known.Unchanged = unchanged{pr.Head, s.config.infraSetting} })
	return nil, nil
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
		return errors.Join(err, run.Fail(ctx, config, result.KindPlan, "", err.Error()))
	}
	return err
}

// trimNewline removes the line end that most editors and tools add to a file.
func trimNewline(value []byte) string {
	return strings.TrimSuffix(strings.TrimSuffix(string(value), "\n"), "\r")
}
