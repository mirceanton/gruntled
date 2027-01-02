// Package server watches a repo on GitHub, plans its pull requests and applies its main branch.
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
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/clock"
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
	// applies remembers what was applied and checked for drift. It is nil if the server does neither.
	applies *applies
	// started is when this server started, and unended holds the runs that say since before that they are running. Only polls use it.
	started time.Time
	unended []unendedRun
	// applyTimes and driftTimes say when the schedules ask for something.
	applyTimes, driftTimes *timetable
	// compares holds the commits that were compared while the server can't plan anything, because that is worth doing only
	// once.
	compares *retries
	// posts holds the commits whose answers couldn't be posted yet, for each part of an answer.
	posts map[part]*retries
	// wake makes the next poll happen now.
	wake chan struct{}
	// beat holds a value if a poll has worked since the last heartbeat. It is nil without GRUNTLED_HEARTBEAT_URL.
	beat chan struct{}
	// unposted holds what the last poll found unposted.
	unposted chan []posting
	// ranOut means that a volume ran out of space, and nothing has been cleaned up since. Only the worker uses it.
	ranOut bool
	// polled holds what the last polls found out about open pull requests, for the cleanup. Only polls use lists.
	polled chan store.OpenPullRequests
	lists  recentLists
	// commentsSeen is when the newest comment that a poll has seen was changed. Only polls use it.
	commentsSeen time.Time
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
	issuePart   part = "issue about drift"
)

// posting is a part of a pull request's answer that has to be posted, the check of an apply, or the result of a drift check.
type posting struct {
	pr   pullRequest
	part part
	// apply and drift are nil for a pull request.
	apply *store.Run
	drift *driftResult
}

// aboutBranch reports whether this isn't about a pull request.
func (p posting) aboutBranch() bool { return p.apply != nil || p.drift != nil }

// Run plans pull requests, and applies the branch if that is turned on, until ctx is cancelled. Its configuration comes from the environment. What it writes to log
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
		config: config, forge: github, log: log, started: time.Now(),
		compares: newRetries(config.pollInterval),
		posts:    map[part]*retries{checkPart: newRetries(config.pollInterval), commentPart: newRetries(config.pollInterval), issuePart: newRetries(config.pollInterval)},
		wake:     make(chan struct{}, 1), unposted: make(chan []posting, 1),
		polled: make(chan store.OpenPullRequests, 1), monitor: newMonitor(config.pollInterval, config.run.Results, clock),
		history: store.NewHistory(config.run.Results, clock),
	}
	if config.applies() || config.driftSchedule != nil {
		s.applies = newApplies(config)
	} else {
		s.remembered(forgetSchedules(config.stateDir))
	}
	s.applyTimes, s.driftTimes = newTimetable(config.applySchedule), newTimetable(config.driftSchedule)
	if config.heartbeatURL != "" {
		s.beat = make(chan struct{}, 1)
	}
	var err error
	if s.answers, err = loadAnswers(config.stateDir, config.pollInterval); err != nil {
		s.report("answers may be posted again, and every commit has all its attempts again",
			reason.Wrap(answersFile+" in GRUNTLED_STATE_DIR can't be read. If possible, it was renamed to "+answersFile+damagedSuffix, err))
	}
	crashed, err := s.answers.endCrashed()
	for _, pr := range crashed {
		s.log.Warn("the server stopped during an attempt to plan this, which counts against it",
			"pr", pr.Number, "commit", pr.Head, "attempts", s.answers.attemptsOf(pr).Count, "most", result.MaxAttempts)
	}
	if err != nil {
		s.report("attempts to plan a pull request may be forgotten", reason.Wrap(stateProblem, err))
	}
	// This server has started none yet and no other one is running, so these were killed. The command line can use the directory too, but
	// Unended leaves out its runs. After an error, the rest stays as it is.
	unended, err := store.Unended(config.run.Results)
	if err != nil {
		s.report("some runs of an earlier server may never be marked as interrupted", reason.Wrap("GRUNTLED_RESULTS_DIR can't be read", err))
	}
	for _, run := range unended {
		s.unended = append(s.unended, unendedRun{run: run})
	}
	// The private UI can only mount it once it exists.
	if err := os.MkdirAll(config.requestsDir, 0o700); err != nil {
		s.report("the private UI can't ask for another plan", reason.Wrap("GRUNTLED_REQUESTS_DIR can't be created", err))
	}
	s.queue = queue.New(s.do, func(item queue.Item) bool {
		return item.Kind == queue.Plan && s.answers.crashed(store.PullRequest{Number: item.PR, Head: item.Commit})
	})
	return s
}

// run returns once ctx is cancelled and everything it started is gone.
func (s *server) run(ctx context.Context) {
	var working sync.WaitGroup
	applies, interrupt := context.WithCancel(context.WithoutCancel(ctx))
	defer interrupt()
	worked := make(chan struct{})
	working.Go(func() {
		defer close(worked)
		s.queue.Run(ctx, applies)
	})
	working.Go(func() {
		<-ctx.Done()
		s.stopApply(worked, interrupt)
	})
	working.Go(func() { s.postResults(ctx) })
	working.Go(func() { s.deleteOldRuns(ctx) })
	working.Go(func() { s.watchRequests(ctx) })
	if s.beat != nil {
		working.Go(func() { s.sendHeartbeats(ctx) })
	}
	if s.config.applySchedule != nil || s.config.driftSchedule != nil {
		working.Go(func() { s.watchSchedules(worked) })
	}
	s.watch(ctx)
	working.Wait()
	// No poll will do this any more.
	s.pollProblems.update(s, s.saveApplies(), false)
}

// stopApply gives an apply that is running as much of the shutdown timeout as it can have, and then interrupts it. OpenTofu needs the
// rest to save its state. worked is closed once nothing is running.
func (s *server) stopApply(worked <-chan struct{}, interrupt func()) {
	// From now on nothing is polled, and a health check that fails could cut the apply short.
	s.monitor.stops()
	left := s.config.shutdownTimeout - min(time.Minute, s.config.shutdownTimeout/2)
	if s.applies != nil {
		if known, _ := s.applies.about(); known.Attempts.Running {
			s.log.Info("the server finishes the apply that is running before it stops", "commit", known.Attempts.Head, "longest", left)
		}
	}
	select {
	case <-worked:
	case <-time.After(left):
		s.log.Warn("GRUNTLED_SHUTDOWN_TIMEOUT is almost over, so the server interrupts what is still running")
		interrupt()
	}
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
	// The file comes first, so that whoever sees the log finds the details.
	if s.config.claim() == nil {
		details := fmt.Sprintf("%s %s %v\n%v\n", time.Now().UTC().Format(time.RFC3339), message, about, err)
		if err := store.SaveFile(s.config.workDir, problemFile, []byte(details)); err != nil {
			// A full volume may still have room for it in the place of the old one. Without the file there is still the log.
			_ = os.WriteFile(filepath.Join(s.config.workDir, problemFile), []byte(details), 0o600)
		}
	}
	s.log.Error(message, append(about, "reason", reason.Of(err))...)
}

// poll queues a plan for every open pull request that needs one, drops the plans that are outdated and hands over the
// results that must be posted. It reports whether GitHub was available.
func (s *server) poll(ctx context.Context) (available bool) {
	loading := s.loadApplies()
	_ = s.askSchedules()
	open, err := s.list(ctx)
	replace(s.polled, s.lists.add(s.linked(open), err == nil))
	blocked := s.blockedApplies()
	if err != nil {
		s.saveBlocked(blocked)
		s.pollProblems.update(s, loading, false)
		return !errors.Is(err, forge.ErrUnavailable)
	}
	// Plans that are older than the last apply don't count, so this comes before anything about pull requests.
	waiting, unposted, asked, problems := s.pollBranch(ctx, blocked != nil)
	if asked {
		s.monitor.pollWorked()
		if s.beat != nil {
			replace(s.beat, struct{}{})
		}
	}
	problems = append(loading, problems...)
	problems = append(problems, s.takeRetries(ctx, open)...)
	// This comes before the plans are queued, because they take their titles from it.
	s.saveStatus(open, blocked, asked)
	toAnswer := s.toAnswer(open)
	isCurrent := func(commit store.PullRequest) bool {
		return slices.ContainsFunc(toAnswer, func(pr pullRequest) bool { return pr.PullRequest == commit })
	}
	s.compares.keep(isCurrent)
	for _, posts := range s.posts {
		posts.keep(func(commit store.PullRequest) bool {
			return isCurrent(commit) || slices.ContainsFunc(unposted, func(p posting) bool { return p.pr.PullRequest == commit })
		})
	}
	numbers := make(map[int]bool)
	for _, pr := range toAnswer {
		numbers[pr.Number] = true
	}
	if err := s.answers.keep(numbers); err != nil {
		s.report("could not forget closed pull requests", reason.Wrap(stateProblem, err))
	}
	// The queue may start the first plan before it has the others.
	crashed := func(pr pullRequest) bool { return s.answers.crashed(pr.PullRequest) }
	toAnswer = append(slices.DeleteFunc(slices.Clone(toAnswer), crashed),
		slices.DeleteFunc(toAnswer, func(pr pullRequest) bool { return !crashed(pr) })...)
	for _, pr := range toAnswer {
		found, due, err := s.find(pr)
		// One that was given up gets no other plan, even if that couldn't be saved yet.
		if found == nil && !s.answers.attemptsOf(pr.PullRequest).exhausted() {
			waiting = append(waiting, pr.PullRequest)
		}
		switch {
		case err != nil:
			problems = append(problems, problem{fmt.Sprintf("%d %v", pr.Number, err), "could not update the pull request", err,
				[]any{"pr", pr.Number, "commit", pr.Head}})
		case found != nil:
			for _, part := range []part{checkPart, commentPart} {
				if !s.posted(pr, found, part) && s.posts[part].due(pr.PullRequest) {
					unposted = append(unposted, posting{pr: pr, part: part})
				}
			}
		case due:
			s.queue.Add(queue.Item{Kind: queue.Plan, PR: pr.Number, Commit: pr.Head})
		}
	}
	s.pollProblems.update(s, problems, true)
	s.backlog.set(waiting)
	s.queue.KeepPlans(func(item queue.Item) bool {
		return slices.ContainsFunc(toAnswer, func(pr pullRequest) bool {
			return pr.Number == item.PR && pr.Head == item.Commit && !pr.otherBranch
		})
	})

	// Only the newest list matters.
	replace(s.unposted, unposted)
	return true
}

// linked returns the commits whose runs GitHub can link to: the newest one of each open pull request, and the one that its
// comment still shows until the newest one has an answer.
func (s *server) linked(open []pullRequest) (commits []store.PullRequest) {
	for _, pr := range open {
		commits = append(commits, pr.PullRequest)
		if shown := s.answers.about(pr.Number).Comment.Head; shown != "" && shown != pr.Head {
			commits = append(commits, store.PullRequest{Number: pr.Number, Head: shown})
		}
	}
	return commits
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

// toAnswer returns the pull requests that get an answer to their newest commit. If one targets another branch, that is only
// so that no comment goes on showing a plan.
func (s *server) toAnswer(open []pullRequest) (toAnswer []pullRequest) {
	planned := make(map[string]bool)
	for _, pr := range open {
		planned[pr.Head] = planned[pr.Head] || !pr.fork && !pr.otherBranch
	}
	for _, pr := range open {
		// A check belongs to a commit, not to a pull request. So a fork that opens one with the commit of another could hide
		// a check that failed behind its own.
		if !pr.fork || !pr.otherBranch && !planned[pr.Head] {
			toAnswer = append(toAnswer, pr)
		}
	}
	return toAnswer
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
	case s.unchanged(pr.PullRequest):
		return result.NoInfrastructureChanges
	}
	return ""
}

// unchanged reports whether a commit is known to change no infrastructure files.
func (s *server) unchanged(pr store.PullRequest) bool {
	known := s.answers.about(pr.Number).Unchanged
	return s.config.infraSetting != "" && known.Head == pr.Head && known.Settings == s.config.comparison() && !s.applies.outdates(known.AppliedRun)
}

// saveStatus saves what a poll found, because the private UI has no access to GitHub.
func (s *server) saveStatus(open []pullRequest, blocked *store.Blocked, worked bool) {
	status := store.ServerStatus{Repo: s.config.github.Repo, Branch: s.config.branch, PolledAt: time.Now(), Blocked: blocked,
		// Rounded up, so that a short interval doesn't look like an unknown one.
		PollInterval:  int64(math.Ceil(s.config.pollInterval.Seconds())),
		RetainApplies: int64(math.Ceil(s.config.retention.Applies.Seconds())), RetainRuns: int64(math.Ceil(s.config.retention.Others.Seconds()))}
	if !worked {
		last, err := store.ReadServerStatus(s.config.run.Results)
		if err != nil || last == nil {
			// Without a poll that worked, there is no time to show.
			return
		}
		status.PolledAt = last.PolledAt
	}
	if s.applies != nil {
		status.NotConverged, status.DriftCheckCrashed, status.NextDriftCheck = s.applies.notConverged(), s.applies.checkCrashed(), s.nextDriftCheck()
	}
	for _, pr := range open {
		status.PullRequests = append(status.PullRequests,
			store.OpenPullRequest{Number: pr.Number, Title: pr.title, Head: pr.Head, Skipped: s.skipped(pr),
				Retried: s.answers.about(pr.Number).RetriedRun})
	}
	if err := store.SaveServerStatus(s.config.run.Results, status); err != nil {
		s.report("could not save the status for the private UI", reason.Wrap("GRUNTLED_RESULTS_DIR can't be written to", err))
	}
}

// nextDriftCheck returns when the next scheduled drift check is due, or since when one is. It returns nil without a schedule.
func (s *server) nextDriftCheck() *time.Time {
	if s.config.driftSchedule == nil {
		return nil
	}
	next := s.driftTimes.comes().UTC()
	if known, _ := s.applies.about(); !known.Drift.DueSince.IsZero() {
		next = known.Drift.DueSince
	}
	return &next
}

// saveBlocked saves whether applies are blocked while GitHub is unavailable. The rest stays as the last poll that worked found it.
func (s *server) saveBlocked(blocked *store.Blocked) {
	status, err := store.ReadServerStatus(s.config.run.Results)
	if err != nil || status == nil || reflect.DeepEqual(status.Blocked, blocked) {
		// Without a list there is nothing to show either.
		return
	}
	status.Blocked = blocked
	if err := store.SaveServerStatus(s.config.run.Results, *status); err != nil {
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
			// requests from forks, so those go last. What is about the branch has already happened, so it goes before anything new.
			waited := func(p posting) time.Duration { return s.posts[p.part].waited(p.pr.PullRequest) }
			turn := func(p posting) int {
				switch {
				case p.pr.fork:
					return 1
				case p.aboutBranch():
					return -1
				}
				return 0
			}
			slices.SortStableFunc(unposted, func(a, b posting) int {
				return cmp.Or(cmp.Compare(turn(a), turn(b)), cmp.Compare(waited(a), waited(b)))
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
	if !pr.fork && !next.aboutBranch() {
		open, err := s.list(ctx)
		if err != nil {
			return false
		}
		if !slices.ContainsFunc(s.toAnswer(open), func(now pullRequest) bool {
			return now.PullRequest == pr.PullRequest && !now.fork && now.otherBranch == pr.otherBranch
		}) {
			return true
		}
	}
	about, err := []any{"pr", pr.Number, "commit", pr.Head}, error(nil)
	switch {
	case next.apply != nil:
		about, err = about[2:], s.postApply(ctx, next.apply)
	case next.drift != nil:
		about, err = about[2:], s.postDrift(ctx, *next.drift)
	default:
		err = s.post(ctx, next)
	}
	switch {
	case ctx.Err() != nil:
		return false
	case err != nil:
		posts.postpone(pr.PullRequest)
		s.report("could not post the "+string(next.part), err, about...)
		// Without a list before each one, nothing else would notice that GitHub is gone. The others come first anyway, so this
		// holds up only other forks.
		return !pr.fork && !next.aboutBranch() || !errors.Is(err, forge.ErrUnavailable)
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
	return s.findPlan(pr.PullRequest)
}

// findPlan is find for a pull request that nothing but its changes can keep from being planned.
func (s *server) findPlan(pr store.PullRequest) (found *answer, due bool, err error) {
	if s.unchanged(pr) {
		return &answer{why: result.NoInfrastructureChanges}, false, nil
	}
	run, err := store.FindPlan(s.config.run.Results, pr)
	switch {
	case err != nil:
		return nil, false, reason.Wrap("the saved runs can't be read", err)
	case run != nil && !s.outdated(run):
		return &answer{run: run}, false, nil
	}
	return nil, s.answers.due(pr), nil
}

// outdated reports whether a plan has to be made again, because something was applied since or somebody asked for it. A commit that
// gruntled gave up on is only planned again if somebody asks, and one that may have left a state that isn't saved never is.
func (s *server) outdated(plan *store.Run) bool {
	switch plan.NotPlanned() {
	case result.UnsavedState:
		return false
	case result.GaveUp:
		return s.retried(plan)
	}
	return s.retried(plan) || s.applies.outdates(plan.AppliedRun())
}

// retried reports whether somebody asked for another plan because of this one.
func (s *server) retried(plan *store.Run) bool {
	return s.answers.about(plan.PR()).RetriedRun == plan.ID
}

// posted reports whether GitHub has a part of an answer, or doesn't need it.
func (s *server) posted(pr pullRequest, found *answer, part part) bool {
	known, wanted := s.answers.about(pr.Number), shown{pr.Head, found.id()}
	switch {
	// This is about the commit's check for another branch, which nothing here can say anything about.
	case part == checkPart && pr.otherBranch:
		return true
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
		// If no answer arrives, nobody knows whether GitHub created or changed the comment.
		s.remember(pr.Number, func(known *record) { known.Comment, known.NoComment = shown{}, false })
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
		s.remember(pr.Number, func(known *record) { known.Check = shown{pr.Head, found.id()} })
	case posted:
		s.remember(pr.Number, func(known *record) { known.Comment = shown{pr.Head, found.id()} })
	default:
		s.remember(pr.Number, func(known *record) { known.NoComment = true })
	}
	return nil
}

// remember updates what is known about a pull request. If it can't be saved, only a restart forgets it, so nothing has to be
// done again now.
func (s *server) remember(number int, change func(*record)) {
	if err := s.answers.update(number, change); err != nil {
		s.report("an answer may be worked out or posted again after a restart", reason.Wrap(stateProblem, err), "pr", number)
	}
}

// do does what the queue says is next.
func (s *server) do(ctx context.Context, item queue.Item) {
	switch {
	case item.Kind == queue.Plan:
		s.planCommit(ctx, item)
	case item.Kind == queue.Apply && s.applies.applying():
		s.applyCommit(ctx, item)
	case item.Kind == queue.Drift && s.applies != nil:
		s.checkForDrift(ctx, item)
	default:
		s.log.Error("the server can't do this kind of work", "kind", int(item.Kind))
		return
	}
	// A state that a run left should soon be where it stays. If this fails, the next run reports it.
	_ = s.cleanUp(ctx)
}

// planCommit makes one attempt to plan a pull request's commit.
func (s *server) planCommit(ctx context.Context, item queue.Item) {
	pr := store.PullRequest{Number: item.PR, Head: item.Commit}
	about := []any{"pr", pr.Number, "commit", pr.Head}
	// An attempt can end just after a poll found that there was none, and then the poll queues another one.
	if _, due, err := s.findPlan(pr); err != nil || !due {
		return
	}
	var planErr error
	if s.answers.attemptsOf(pr).exhausted() {
		planErr = s.giveUpNow(ctx, pr)
	} else {
		s.log.Info("planning", about...)
		planErr = s.plan(ctx, pr)
	}
	s.history.SetRunning("")
	found, _, err := s.findPlan(pr)
	s.backlog.end(pr, found != nil)
	if ctx.Err() != nil {
		s.recordAttempt(pr, s.answers.cancelAttempt(pr))
		// The poll that cancelled it has queued what follows. If the run was saved as finished, the next one posts it.
		s.log.Info("the plan was cancelled", about...)
		return
	}
	if planErr == nil && err == nil && found == nil {
		s.log.Info("the pull request was closed", about...)
		return
	}
	if err != nil || found == nil {
		// There is nothing to post, and another attempt has to wait. This is only for an attempt whose result couldn't be saved.
		if s.answers.attemptsOf(pr).Running {
			s.recordAttempt(pr, s.answers.failAttempt(pr, true))
		}
		s.report("could not update the pull request", errors.Join(planErr, err), about...)
		return
	}
	s.recordAttempt(pr, s.answers.forgetAttempts(pr))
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
// it, there are only a few attempts, with longer and longer waits. The last one counts against the pull request. So does an
// attempt that never ended, and therefore nothing may touch the commit before its attempt is on disk.
//
// If ctx is cancelled, the attempt doesn't count. Otherwise it may take as long as the time limit. So everything that can
// take long uses limited, and ctx only says whether the attempt was cancelled. What happens after the limit, such as saving
// a run that failed, uses neither.
func (s *server) plan(ctx context.Context, pr store.PullRequest) error {
	config := s.config.run
	config.PullRequest, config.Title, config.Started = &pr, s.title(pr.Number), s.history.SetRunning
	config.AppliedRun = s.applies.lastRun()
	// This comes before the attempt, so that no pull request pays for what another one left.
	var err error
	if config.Env, err = s.prepare(ctx); err != nil {
		if ctx.Err() != nil {
			return err
		}
		answered, compareErr := s.planNothing(ctx, pr)
		if answered {
			return nil
		}
		return errors.Join(err, compareErr)
	}
	if s.answers.attemptsOf(pr).exhausted() {
		// The cleanup found a state that a crash had left.
		return s.giveUpNow(ctx, pr)
	}
	if err := s.begin(pr); err != nil {
		return err
	}
	limited, space, stop := s.limit(ctx)
	defer stop()

	repo := s.clone()
	err = s.forge.Fetch(limited, repo, s.config.branch, pr.Head)
	if err != nil {
		full := space.problem()
		switch {
		case ctx.Err() != nil:
			return err
		// All of these can mean that the commit is too big.
		case full != nil:
			return s.failFull(ctx, limited, pr, reason.Wrap(reason.Of(full), errors.New(err.Error())))
		case limited.Err() != nil:
			return s.failAttempt(pr, reason.Wrap("fetching the commit took longer than GRUNTLED_RUN_TIMEOUT", err))
		case errors.Is(err, git.ErrSlow):
			return s.failAttempt(pr, err)
		// The clone is gone, so the branch could be downloaded whatever the reason was.
		case errors.Is(err, git.ErrDamaged):
			return s.failDamaged(pr, err)
		case errors.Is(err, git.ErrMissing):
			s.recordAttempt(pr, s.answers.failAttempt(pr, false))
			return err
		}
		// git says neither whose fault it is nor whether the system killed a part of it. If the branch can be downloaded, only
		// the commit is left.
		branchErr := s.forge.FetchBranch(limited, repo, s.config.branch)
		switch {
		case ctx.Err() != nil:
			return err
		// What the commit left may be in the way.
		case branchErr != nil && space.problem() != nil:
			return s.failFull(ctx, limited, pr, reason.Wrap(reason.Of(space.problem()), errors.New(err.Error())))
		case errors.Is(branchErr, git.ErrDamaged):
			return s.failDamaged(pr, branchErr)
		case branchErr != nil && limited.Err() == nil:
			s.recordAttempt(pr, s.answers.failAttempt(pr, false))
			return err
		}
		return s.failAttempt(pr, reason.Wrap("the commit can't be downloaded, but GRUNTLED_BRANCH can", errors.New(err.Error())))
	}

	changes, compareErr := s.compare(limited, pr)
	if compareErr == nil {
		if changes == nil {
			return nil
		}
		config.RemovedUnits = removedUnits(config.WorkingDir, changes)
	}
	s.rememberPlan(pr)
	// If the comparison failed, this normally fails too, and finds out why.
	err = git.CheckOutMerged(limited, repo, config.Repo, s.config.branch, pr.Head)
	var unusable *git.UnusableError
	switch {
	case ctx.Err() != nil:
		return errors.Join(ctx.Err(), err)
	case errors.As(err, &unusable):
		var why result.NotPlanned
		switch {
		case unusable.Conflict:
			why = result.MergeConflict
		case unusable.State:
			why = result.CommittedState
		}
		return errors.Join(reason.Wrap(unusable.Reason, err), s.saveFailed(pr, why, unusable.Details))
	case limited.Err() != nil:
		return s.failAttempt(pr, reason.Wrap("checking out the commit took longer than GRUNTLED_RUN_TIMEOUT", errors.Join(limited.Err(), err)))
	case errors.Is(err, git.ErrBranch) && (errors.Is(err, git.ErrSpace) || space.problem() != nil):
		// The commits of the pull request take space in the clone, whether or not they can be checked out.
		return s.failFull(ctx, limited, pr, reason.Wrap("GRUNTLED_WORK_DIR ran out of space", err))
	case errors.Is(err, git.ErrBranch):
		s.recordAttempt(pr, s.answers.failAttempt(pr, false))
		return reason.Wrap("GRUNTLED_BRANCH can't be checked out", err)
	case errors.Is(err, git.ErrDamaged):
		return s.failDamaged(pr, reason.Wrap("the clone was damaged and will be fetched again", err))
	case err != nil:
		return s.failAttempt(pr, reason.Wrap("the merged commit could not be checked out", err))
	case compareErr != nil:
		return s.failAttempt(pr, reason.Wrap("what the pull request changes could not be worked out", compareErr))
	}

	excused := false
	config.LastAttempt = s.answers.lastAttempt(pr)
	config.Excuse = func(failure error) error {
		problem := s.excuse(ctx, config.Env, space, failure)
		excused = problem != nil
		return problem
	}
	config.MakeSpace = func() {
		// On a full volume, this can only be saved once there is space again. The run needs that too.
		if err := s.answers.leaveState(pr); err != nil || space.problem() != nil {
			s.ranOut = true
			_ = s.cleanUp(ctx)
			s.recordAttempt(pr, s.answers.leaveState(pr))
		}
	}
	s.backlog.start(pr)
	_, err = run.Execute(limited, config, result.KindPlan)
	switch {
	case ctx.Err() == nil && s.answers.attemptsOf(pr).Unsaved:
		err = reason.Wrap(leftState, err)
		s.recordAttempt(pr, s.answers.failAttempt(pr, true))
		if found, _, findErr := s.findPlan(pr); found == nil {
			err = errors.Join(err, findErr, s.giveUpNow(ctx, pr))
		}
		return err
	case err == nil || ctx.Err() != nil:
	// Trying again would only take as long again, while everything else waits.
	case errors.Is(err, run.ErrTimeLimit):
		return reason.Wrap("it took longer than GRUNTLED_RUN_TIMEOUT", err)
	case !excused && space.problem() != nil:
		// Not even the start or the end of the run could be saved. If one was saved, this attempt is forgotten.
		return s.failFull(ctx, limited, pr, reason.Wrap(reason.Of(space.problem()), err))
	default:
		s.recordAttempt(pr, s.answers.failAttempt(pr, excused))
	}
	return err
}

// begin starts an attempt. After an error, nothing of the commit may be touched.
func (s *server) begin(pr store.PullRequest) error {
	if err := s.answers.begin(pr); err != nil {
		return reason.Wrap("GRUNTLED_STATE_DIR can't be written to, so no attempt to plan can start", err)
	}
	// This was for other settings, and must not come back once there is a plan.
	s.remember(pr.Number, func(known *record) { known.Unchanged = unchanged{} })
	return nil
}

// planNothing is for a server that can't plan at the moment. A pull request without infrastructure changes gets its answer
// all the same, which answered reports. Each commit is compared only once, or again after a wait if that fails.
func (s *server) planNothing(ctx context.Context, pr store.PullRequest) (answered bool, err error) {
	if s.config.claim() != nil || !s.compares.due(pr) {
		return false, nil
	}
	if err := s.begin(pr); err != nil {
		return false, err
	}
	// The server's check of itself may have used up the attempt's time.
	limited, _, stop := s.limit(ctx)
	defer stop()
	err = s.forge.Fetch(limited, s.clone(), s.config.branch, pr.Head)
	var changes *git.Changes
	if err == nil {
		changes, err = s.compare(limited, pr)
	}
	switch {
	case ctx.Err() != nil:
		return false, err
	case err != nil:
		s.compares.postpone(pr)
		err = reason.Wrap("the pull request could not be compared either", err)
	case changes != nil:
		s.compares.settle(pr)
	default:
		return true, nil
	}
	// The server is to blame for whatever keeps the plan from starting, and the next poll tries again.
	s.recordAttempt(pr, s.answers.cancelAttempt(pr))
	return false, err
}

// saveFailed saves a failed run for a commit that couldn't be planned at all. why is public, and details are private.
func (s *server) saveFailed(pr store.PullRequest, why result.NotPlanned, details string) error {
	config := s.config.run
	config.PullRequest, config.Title, config.AppliedRun = &pr, s.title(pr.Number), s.applies.lastRun()
	return run.Fail(context.Background(), config, result.KindPlan, why, details)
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
	s.remember(pr.Number, func(known *record) { known.Unchanged = unchanged{pr.Head, s.config.comparison(), s.applies.lastRun()} })
	return nil, nil
}

// prepare does what comes before anything that runs Terragrunt: it cleans up, reads the secrets and checks this server. env is for
// Terragrunt. After an error, only the server is to blame.
func (s *server) prepare(ctx context.Context) (env []string, err error) {
	if err := s.cleanUp(ctx); err != nil {
		return nil, err
	}
	if env, err = s.config.terragruntEnv(); err != nil {
		return nil, err
	}
	return env, s.check(ctx, env)
}

// limit starts the time of one attempt and watches the free space during it. stop has to be called at its end, and makes space
// if a volume ran out of it.
func (s *server) limit(ctx context.Context) (limited context.Context, space *spaceWatch, stop func()) {
	limited, cancel := context.WithTimeout(ctx, s.config.runTimeout)
	space = s.config.watchSpace()
	return limited, space, func() {
		s.freeSpace(ctx, space)
		cancel()
	}
}

// excuse returns why a plan or drift check may have failed for a reason that has nothing to do with the commit, or nil. If ctx was
// cancelled, nobody knows, and the error says that.
func (s *server) excuse(ctx context.Context, env []string, space *spaceWatch, failure error) (problem error) {
	defer func() {
		if ctx.Err() != nil {
			problem = errors.Join(ctx.Err(), problem)
		}
	}()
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

// trimNewline removes the line end that most editors and tools add to a file.
func trimNewline(value []byte) string {
	return strings.TrimSuffix(strings.TrimSuffix(string(value), "\n"), "\r")
}
