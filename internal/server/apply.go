package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/mirceanton/gruntled/internal/block"
	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/queue"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/run"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

var fullHash = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// The backlog and the waits of posts are about pull requests. These numbers, which no pull request has, stand for the branch.
const (
	applyNumber = 0
	driftNumber = -1
)

func toApply(head string) store.PullRequest {
	return store.PullRequest{Number: applyNumber, Head: head}
}

func toCheck(commit string) store.PullRequest {
	return store.PullRequest{Number: driftNumber, Head: commit}
}

// blockedApplies returns why nothing can be applied, or nil if it can. After a failure to read that, applies are blocked, but
// nobody knows since when. An apply looks for unsaved states everywhere, but that takes too long here. It records what it finds.
func (s *server) blockedApplies() *store.Blocked {
	blocks, err := block.List(s.config.stateDir)
	if err != nil {
		return &store.Blocked{}
	}
	var blocked *store.Blocked
	for _, b := range blocks {
		// One that is running can still save its state.
		if b.Running {
			continue
		}
		if blocked == nil {
			blocked = &store.Blocked{Since: b.Since}
		}
		if b.Since.Before(blocked.Since) {
			blocked.Since = b.Since
		}
		if b.Unit != "" && !slices.Contains(blocked.Units, b.Unit) {
			blocked.Units = append(blocked.Units, b.Unit)
		}
	}
	if blocked != nil {
		slices.Sort(blocked.Units)
		return blocked
	}
	if files, err := terragrunt.UnsavedState(filepath.Join(s.config.workDir, unsavedDir)); len(files) > 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
		return &store.Blocked{}
	}
	return nil
}

// examineCrash finds out what an apply left that was running when an earlier server was killed. It is certain that no state is lost only
// if the journal of that apply says so and nothing else says the opposite. The operator can have run gruntled unblock before this server
// started, so a missing block proves nothing. This can take long.
func (s *server) examineCrash(attempts applyAttempts) crash {
	found := crash{attempts: attempts, lost: attempts.Run == "" && (attempts.Applying || !attempts.Journaled)}
	var locks []block.Lock
	if attempts.Run != "" {
		var err error
		// This also keeps anything that has outlived the server from applying something from now on.
		locks, err = block.CloseJournal(s.config.stateDir, attempts.Run)
		found.lost = err != nil
	}
	risk, err := run.FindRisk(s.config.stateDir, s.config.workDir)
	found.lost = found.lost || err != nil || risk.Any()
	if !found.lost && len(locks) > 0 {
		found.left = &terragrunt.LeftLocks{RunID: attempts.Run, Locks: locks}
	}
	return found
}

// unendedRun is a run that an earlier server never gave an end.
type unendedRun struct {
	run *store.Run
	// why is only for an apply, and empty until the server has read what was applied.
	why result.NotPlanned
}

// endRuns gives the runs of an earlier server an end, so that the check of an apply says what is known. crashed is the apply during which
// that server was killed, if this was found out just now.
func (s *server) endRuns(crashed *crash) (problems []problem) {
	if len(s.unended) == 0 || s.applies != nil && !s.applies.loaded() {
		return nil
	}
	var failed error
	for i := range s.unended {
		// What is known changes with the next apply, so this is only worked out once.
		if u := &s.unended[i]; u.run.Kind() == result.KindApply && u.why == "" {
			u.why = s.whyUnended(u.run, crashed)
		}
	}
	s.unended = slices.DeleteFunc(s.unended, func(u unendedRun) bool {
		err := u.run.End(u.why)
		failed = errors.Join(failed, err)
		return err == nil
	})
	if failed != nil {
		const message = "runs that an earlier server didn't finish can't be marked as interrupted yet"
		problems = append(problems, problem{message, message, reason.Wrap("GRUNTLED_RESULTS_DIR can't be written to", failed), nil})
	}
	return problems
}

func (s *server) whyUnended(apply *store.Run, crashed *crash) result.NotPlanned {
	if s.applies.lastRun() == apply.ID {
		return result.KilledLate
	}
	if crashed != nil && crashed.attempts.Head == apply.Head() {
		switch {
		case crashed.lost:
			return result.KilledUnsafely
		case crashed.attempts.Run == apply.ID && crashed.attempts.Applying:
			return result.KilledSafely
		case crashed.attempts.Run == apply.ID:
			return result.KilledEarly
		}
	}
	if apply.LockIdentity() == "" {
		return result.KilledEarly
	}
	// Its end couldn't be saved, or this server applies nothing. A missing block proves nothing here either.
	if _, err := block.CloseJournal(s.config.stateDir, apply.ID); err != nil {
		return result.KilledUnsafely
	}
	return result.ResultLost
}

// loadApplies reads what was applied, and saves what couldn't be saved before. It needs no GitHub, so that nobody can recover a
// state and clear the block before the server knows whose it was.
func (s *server) loadApplies() (problems []problem) {
	if s.applies == nil {
		return s.endRuns(nil)
	}
	fail := func(message, why string, err error) {
		problems = append(problems, problem{message + why, message, reason.Wrap(why, err), nil})
	}
	crashed, err := s.applies.load(s.examineCrash)
	switch {
	case errors.Is(err, errDamaged):
		s.report("nobody knows what was applied last, so the server starts again at the newest commit",
			reason.Wrap(appliedFile+" in GRUNTLED_STATE_DIR can't be used. It was renamed to "+appliedFile+damagedSuffix, err))
	case err != nil && crashed == nil:
		fail("nothing is applied", appliedFile+" in GRUNTLED_STATE_DIR can't be read or written", err)
	}
	if crashed != nil {
		head := crashed.attempts.Head
		lost, next := "every state is saved", "it is tried again"
		if crashed.lost {
			lost, next = "a state may not be saved", "it isn't applied again, only the next push"
		} else if known, _ := s.applies.about(); known.of(head).GaveUp {
			next = "it " + s.afterGivingUp(known.of(head))
		}
		s.log.Warn("the server was killed while it applied this", "commit", head, "found", lost, "next", next)
	}
	problems = append(problems, s.endRuns(crashed)...)
	return append(problems, s.saveApplies()...)
}

// saveApplies tries again to save what couldn't be saved before.
func (s *server) saveApplies() (problems []problem) {
	if s.applies == nil {
		return nil
	}
	fail := func(message, why string, err error) {
		problems = append(problems, problem{message + why, message, reason.Wrap(why, err), nil})
	}
	stateErr, runErr := s.applies.saveRest()
	if stateErr != nil {
		fail("what was applied may be forgotten after a restart", stateProblem, stateErr)
	}
	if runErr != nil {
		fail("the result of an apply can't be saved yet, so it isn't posted", "GRUNTLED_RESULTS_DIR can't be written to", runErr)
	}
	return problems
}

// afterGivingUp says when a commit that was given up is applied again.
func (s *server) afterGivingUp(attempts applyAttempts) string {
	if s.config.applySchedule != nil && attempts.repeatable() {
		return "isn't tried again until the branch changes or GRUNTLED_APPLY_SCHEDULE asks for it"
	}
	return "isn't tried again until the branch changes"
}

// watchSchedules saves what is due as soon as its time comes, until worked is closed. That is when nothing runs any more, because a server
// that finishes an apply before it stops is only busy. It needs neither a poll nor GitHub, so a restart at any time loses nothing.
func (s *server) watchSchedules(worked <-chan struct{}) {
	for {
		_ = s.askSchedules()
		// The clock can be changed, so this never sleeps for long.
		wait := s.config.pollInterval
		for _, table := range []*timetable{s.applyTimes, s.driftTimes} {
			if left := table.comes().Sub(wallClock()); left > 0 {
				wait = min(wait, left)
			}
		}
		select {
		case <-worked:
			// No poll comes after this one.
			s.remembered(s.askSchedules())
			return
		case <-time.After(wait):
		}
	}
}

// askSchedules saves what has to be done because its time has come. If that fails, the next poll reports it and tries again. It is safe
// for concurrent use.
func (s *server) askSchedules() (err error) {
	if s.applies == nil || !s.applies.loaded() {
		return nil
	}
	if at := s.applyTimes.passed(); !at.IsZero() {
		err = s.applies.scheduleApply()
		s.log.Info("an apply is due", "scheduled", at)
	}
	if at := s.driftTimes.passed(); !at.IsZero() {
		err = errors.Join(err, s.applies.scheduleDrift(at))
		s.log.Info("a drift check is due", "scheduled", at)
	}
	return err
}

// pollBranch queues what the newest commit of the branch needs. It returns what waits for that, the results that must be posted
// and what is wrong. asked is false if it needed that commit, but couldn't ask for it.
func (s *server) pollBranch(ctx context.Context, blocked bool) (waiting []store.PullRequest, unposted []posting, asked bool, problems []problem) {
	if s.applies == nil || !s.applies.loaded() {
		return nil, nil, true, nil
	}
	fail := func(message, why string, err error) {
		if ctx.Err() == nil {
			if why != "" {
				err = reason.Wrap(why, err)
			}
			problems = append(problems, problem{message + reason.Of(err), message, err, nil})
		}
	}
	// If this fails, attempts that wait can still go on with the last commit that was found.
	found, confirmed, err := s.newest(ctx)
	asked = err == nil
	if err != nil {
		fail("could not look for new commits to apply", "", err)
	} else if first, skipped, err := s.applies.see(found, s.config.comparison(), confirmed); err != nil {
		fail("nothing is applied", stateProblem, err)
	} else {
		if first {
			s.log.Info("nobody knows what was applied before, so nothing is applied until the next change. Checking for drift instead", "commit", found)
		}
		if skipped {
			s.log.Warn("the scheduled apply is skipped, because the newest commit may not be applied again. Push another one", "commit", found)
		}
	}
	head, wanted, due := s.applies.next(s.config.comparison(), blocked)
	if wanted {
		waiting = append(waiting, toApply(head))
	}
	if due {
		s.queue.Add(queue.Item{Kind: queue.Apply, Commit: head})
	}
	known, _ := s.applies.about()
	if commit, _ := s.applies.toCheck(); known.Drift.Pending && commit != "" {
		waiting = append(waiting, toCheck(commit))
		if s.applies.driftDue() {
			s.queue.Add(queue.Item{Kind: queue.Drift, Commit: commit})
		}
	}
	if found := known.Checked; s.config.driftIssue && found.Result != "" && !found.Posted {
		unposted = append(unposted, posting{pr: pullRequest{PullRequest: toCheck(found.Commit)}, part: issuePart, drift: &found})
	}

	runs, err := store.LastApplies(s.config.run.Results)
	if err != nil {
		fail("could not post the results of all applies", "the saved runs can't be read", err)
	}
	for _, run := range runs {
		if !run.Posted() {
			unposted = append(unposted, posting{pr: pullRequest{PullRequest: toApply(run.Head())}, part: checkPart, apply: run})
		}
	}
	return waiting, unposted, asked, problems
}

// newest returns the newest commit of the branch. confirmed means that the answer can't be outdated. It is only asked for that way if
// the server would forget something, because that takes longer.
func (s *server) newest(ctx context.Context) (head string, confirmed bool, err error) {
	head, err = s.forge.BranchHead(ctx, s.config.branch)
	if err != nil || !s.applies.confirms(head, s.config.comparison()) {
		return head, false, err
	}
	head, err = s.forge.FetchHead(ctx, s.config.branch)
	return head, err == nil, err
}

// postApply posts the check of an apply on its commit.
func (s *server) postApply(ctx context.Context, apply *store.Run) error {
	// The poll that found it can have been before the last post.
	if err := apply.Refresh(); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return reason.Wrap("the saved result can't be read", err)
	}
	if apply.Posted() {
		return nil
	}
	summary, err := apply.Summary()
	if err != nil {
		return reason.Wrap("the saved result can't be read", err)
	}
	if _, err := s.forge.SetCheck(ctx, apply.Head(), summary); err != nil {
		return err
	}
	s.log.Info("posted the check", "run", apply.ID, "result", summary.Result)
	if err := s.applies.markPosted(apply, summary); err != nil {
		return reason.Wrap("the run can't be marked as posted", err)
	}
	return nil
}

// postDrift makes the issue about drift show a result. Only a clean one closes it.
func (s *server) postDrift(ctx context.Context, found driftResult) error {
	if known, _ := s.applies.about(); known.Checked != found {
		// A newer one, or an apply that has started since, makes this one outdated.
		return nil
	}
	if found.Result == result.Clean {
		if err := s.forge.CloseDriftIssue(ctx); err != nil {
			return err
		}
	} else {
		// Without units, this says that the drift check failed.
		summary := result.Summarise("", result.KindDrift, 0, found.Commit[:min(7, len(found.Commit))], terragrunt.Versions{}, nil)
		if found.Result == notConverged {
			summary.NotPlanned = result.NotConverged
		} else if found.Run != "" {
			saved, err := store.DriftSummary(s.config.run.Results, found.Run)
			if err == nil {
				summary = saved
			} else {
				// Trying again would find the same, and the issue would go on showing an older result.
				s.report("the issue about drift only says that the check failed", reason.Wrap("the saved result can't be read", err), "run", found.Run)
			}
		}
		if err := s.forge.UpsertDriftIssue(ctx, summary); err != nil {
			return err
		}
	}
	s.log.Info("the issue about drift is up to date", "result", found.Result)
	s.remembered(s.applies.driftPosted(found))
	return nil
}

// remembered reports that something about applies couldn't be saved.
func (s *server) remembered(err error) {
	if err != nil {
		s.report("what was applied may be forgotten after a restart", reason.Wrap(stateProblem, err))
	}
}

// applyCommit makes one attempt to apply the newest commit of the branch. The waits between attempts are up to the polls, so that
// something else can run meanwhile.
func (s *server) applyCommit(ctx context.Context, item queue.Item) {
	// A poll can queue it just after an attempt ended.
	head, _, due := s.applies.next(s.config.comparison(), s.blockedApplies() != nil)
	if head != item.Commit || !due {
		return
	}
	id, err := s.apply(ctx, head)
	s.history.SetRunning("")
	known, _ := s.applies.about()
	// What wasn't recorded any other way was stopped before it was over.
	if known.of(head).Running {
		s.remembered(s.applies.cancel(head))
	}
	_, wanted, _ := s.applies.next(s.config.comparison(), false)
	s.backlog.end(toApply(head), !wanted)
	switch {
	case errors.Is(err, errStopped):
		s.log.Info("the apply was cancelled", "commit", head)
		return
	case errors.Is(err, errOutdated):
		// The next poll finds the newer one.
		s.log.Info("nothing was applied, because there is a newer commit already", "commit", head)
	case err != nil:
		s.report("could not apply", err, "commit", head)
	}
	if id != "" || err == nil {
		// There is a result to post, or pull requests have to be planned again.
		s.pollNow()
	}
}

// errStopped means that an attempt was stopped before it was over, only because the server stops.
var errStopped = errors.New("the server stops")

// apply returns the ID of the run, if there is one. The attempt has ended when it returns, unless the error is errStopped.
func (s *server) apply(ctx context.Context, head string) (id string, err error) {
	config := s.config.run
	config.Repo, config.Commit = s.applyDir(), head
	config.Started = func(started string) {
		id = started
		s.history.SetRunning(started)
	}
	postpone := func(err error) (string, error) { return id, s.postponeApply(ctx, head, err) }
	// Until the attempt begins, only the server can be to blame.
	if config.Env, err = s.prepare(ctx); err != nil {
		return postpone(err)
	}
	number, err := s.applies.begin(head)
	if err != nil {
		return id, err
	}
	limited, space, stop := s.limit(ctx)
	defer stop()

	wanted, err := s.fetchApply(limited, head)
	if err != nil {
		return postpone(err)
	}
	if !wanted {
		s.log.Info("the new commits change no infrastructure files, so nothing is applied", "commit", head)
		s.remembered(s.applies.skip(head, s.config.comparison()))
		return id, nil
	}
	// This comes before the last apply's checkout is touched, because someone may need it to recover a state. But it comes after the
	// comparison, or a commit that needs no apply would get a check that fails, and nothing would ever replace that.
	switch blocked, err := run.Blocked(ctx, config); {
	case err != nil:
		return postpone(reason.Wrap("nobody knows whether applies are blocked", err))
	case blocked:
		s.remembered(s.applies.block(head))
		return id, reason.Wrap("applies are blocked. Recover the state, then run gruntled unblock", run.ErrBlocked)
	}
	config.Attempt = number
	known, _ := s.applies.about()
	config.Journal, config.Left = true, known.Left
	if err := s.deleteApply(limited); err != nil {
		return postpone(reason.Wrap("the checkout of the last apply can't be deleted", err))
	}
	err = git.CheckOut(limited, s.clone(), config.Repo, head)
	if unusable := new(git.UnusableError); errors.As(err, &unusable) {
		s.remembered(s.applies.fail(head, unusableCommit))
		return id, errors.Join(reason.Wrap(unusable.Reason, err), run.Fail(context.WithoutCancel(ctx), config, result.KindApply, "", err.Error()))
	}
	if err != nil {
		return postpone(reason.Wrap("GRUNTLED_BRANCH can't be checked out", err))
	}

	if err := s.spaceForApply(limited); err != nil {
		return postpone(err)
	}

	s.log.Info("applying", "commit", head, "attempt", number)
	config.Runs = func() error {
		if err := s.applies.runs(head, id); err != nil {
			return reason.Wrap("GRUNTLED_STATE_DIR can't be written to, so nothing was applied", err)
		}
		return nil
	}
	config.Applying = func() error {
		// The plan can have used up what there was before it.
		if err := s.spaceForApply(limited); err != nil {
			return fmt.Errorf("%w: %w", errNoSpace, err)
		}
		if err := s.applies.started(head); err != nil {
			return reason.Wrap("GRUNTLED_STATE_DIR can't be written to, so nothing was applied", err)
		}
		return nil
	}
	config.Excuse = func(failure error) error {
		if errors.Is(failure, errNoSpace) {
			return reason.New("there is too little space for an apply")
		}
		return nil
	}
	config.MakeSpace = func() {
		if space.problem() != nil {
			s.ranOut = true
			deleting, stop := context.WithTimeout(ctx, s.config.runTimeout)
			defer stop()
			if err := s.deletePlans(deleting); err != nil && ctx.Err() == nil {
				s.report("a volume ran out of space during an apply and stays full for now", reason.Wrap("what earlier plans left can't be deleted", err))
			}
			return
		}
		// The end of the apply can still need more than there is. If it does, a later poll saves it.
		_ = s.spaceForApply(ctx)
	}
	config.Unsaved = s.applies.keep
	s.backlog.start(toApply(head))
	// The server can be killed while the apply ends.
	ended, saved := make(chan struct{}), make(chan struct{})
	forget := context.AfterFunc(limited, func() {
		defer close(saved)
		if !errors.Is(limited.Err(), context.DeadlineExceeded) {
			return
		}
		// Once the server stops, no poll would try this again.
		for s.applies.tooLong(head) != nil {
			select {
			case <-ended:
				return
			case <-time.After(time.Second):
			}
		}
	})
	outcome, err := run.Execute(limited, config, result.KindApply)
	close(ended)
	if !forget() {
		<-saved
	}
	return id, s.endApply(ctx, head, id, outcome, err)
}

// postponeApply ends an attempt that says nothing about the commit.
func (s *server) postponeApply(ctx context.Context, head string, err error) error {
	if ctx.Err() != nil {
		return errors.Join(errStopped, err)
	}
	s.remembered(s.applies.postpone(head))
	return err
}

// endApply records how an attempt has ended, from what run.Execute returned. ctx only says whether the server stops. An attempt that had
// ended before that, in whatever way, counts like any other.
func (s *server) endApply(ctx context.Context, head, id string, outcome *run.Outcome, err error) error {
	tooLong := errors.Is(err, run.ErrTimeLimit)
	switch {
	case run.MayHaveLostState(outcome, err):
		s.remembered(s.applies.fail(head, lostState))
		return reason.Wrap("a state may not have been saved, so applies are blocked. Recover it, then run gruntled unblock", errors.Join(run.ErrBlocked, err))
	case err == nil && outcome.Status == store.Succeeded:
		s.log.Info("applied", "commit", head, "run", id)
		s.remembered(s.applies.succeed(head, id))
		return nil
	case errors.Is(err, run.ErrHidden):
		s.remembered(s.applies.fail(head, lostState))
		why := "the server had to interrupt it"
		if tooLong {
			why = "it took longer than GRUNTLED_RUN_TIMEOUT"
		}
		return reason.Wrap(why+", and the repo has hooks, run_cmd or something else that can apply something unnoticed. "+
			"It isn't applied again. Check the states that those change, then push a new commit", err)
	case errors.Is(err, run.ErrBlocked):
		s.remembered(s.applies.block(head))
		return reason.Wrap("applies are blocked. Recover the state, then run gruntled unblock", err)
	case tooLong:
		// Whatever else went wrong, another attempt would take as long.
	case errors.Is(err, run.ErrInterrupted) || outcome == nil && ctx.Err() != nil:
		return errors.Join(errStopped, err)
	case errors.Is(err, errNoSpace):
		return s.postponeApply(ctx, head, err)
	case err == nil && outcome.NoSpace:
		return s.postponeApply(ctx, head, reason.Wrap("there was too little space to apply every unit", errors.New("see run "+id)))
	}
	why := gaveUpFor("")
	switch {
	case run.MayBeTemporary(outcome, err):
	case tooLong:
		why = tooSlow
	case outcome != nil && outcome.Summary.Result == result.Complete:
		why = afterwards
	default:
		why = lostState
	}
	s.remembered(s.applies.fail(head, why))
	known, _ := s.applies.about()
	next := "is tried again"
	if known.of(head).GaveUp {
		next = s.afterGivingUp(known.of(head))
	}
	what := "a unit wasn't applied"
	switch {
	case tooLong:
		what = "it took longer than GRUNTLED_RUN_TIMEOUT"
	case err != nil:
		what = "the apply failed"
	case outcome.Locked():
		what = "the state of a unit is locked, and the run's page says by whom. gruntled clears only locks that its own applies certainly left"
	}
	return reason.Wrap(what+". It "+next, errors.Join(errors.New("see run "+id), err))
}

// plentyForApply is how much space applies should have. Terragrunt applies many units at once, and block reserves 9 MiB for each.
const plentyForApply = 256 << 20

// spaceForApply returns an error if there is too little space to apply anything. If space is short, it deletes the clone first, which
// the checkout doesn't need any more. The next fetch creates it again.
func (s *server) spaceForApply(ctx context.Context) error {
	// These are the volumes where the stand-in for OpenTofu looks.
	volumes := []volume{{"GRUNTLED_WORK_DIR", s.config.workDir}, {"GRUNTLED_STATE_DIR", s.config.stateDir}, {"GRUNTLED_SCRATCH_DIR", s.config.run.Scratch}}
	// What OpenTofu prints is reserved in the state directory, and there must be enough left after that.
	enough := func(setting string) uint64 {
		if setting == "GRUNTLED_STATE_DIR" {
			return disk.ForApply + block.Reserved
		}
		return disk.ForApply
	}
	below := func(least func(setting string) uint64) *volume {
		for _, volume := range volumes {
			if free, err := disk.Free(volume.dir); err == nil && free < least(volume.setting) {
				return &volume
			}
		}
		return nil
	}
	if below(func(string) uint64 { return plentyForApply }) == nil {
		return nil
	}
	if err := disk.RemoveAll(ctx, s.clone(), nil); err != nil {
		return reason.Wrap("the clone can't be deleted to make space", err)
	}
	if full := below(enough); full != nil {
		return reason.New(full.setting + fmt.Sprintf(" has too little space for an apply, which needs %d MiB", enough(full.setting)>>20))
	}
	return nil
}

// errNoSpace means that an apply didn't start after its plan, because there is too little space.
var errNoSpace = errors.New("nothing was applied")

// fetchApply fetches the newest commit of the branch, and reports whether it has to be applied. An error says nothing about the
// commit.
func (s *server) fetchApply(ctx context.Context, head string) (wanted bool, err error) {
	known, _ := s.applies.about()
	err = s.forge.Fetch(ctx, s.clone(), s.config.branch, known.Commit)
	lost := errors.Is(err, git.ErrMissing)
	if lost {
		// Someone has replaced the branch's history, and nobody can tell what has changed since.
		err = s.forge.FetchBranch(ctx, s.clone(), s.config.branch)
	}
	if err != nil {
		return false, err
	}
	newest, err := git.Head(ctx, s.clone(), s.config.branch)
	if err != nil {
		return false, reason.Wrap("git can't read GRUNTLED_BRANCH in the server's clone", err)
	}
	if newest != head {
		return false, fmt.Errorf("%w: %s", errOutdated, newest)
	}
	if known.Partial || lost || known.Lost != "" || known.of(head).Scheduled {
		return true, nil
	}
	changes, err := git.Compare(ctx, s.clone(), known.Commit, head)
	if err != nil {
		return false, reason.Wrap("what has changed since the last apply could not be worked out", err)
	}
	return changesInfrastructure(ctx, s.config.infraPaths, changes), nil
}

func (s *server) applyDir() string { return filepath.Join(s.config.workDir, applyDir) }

// deleteApply deletes the checkout of the last apply, unless someone may need it: to recover a state, or because something from a
// server that was killed is still applying in it. Then it returns an error.
func (s *server) deleteApply(ctx context.Context) error {
	dir := s.applyDir()
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	// This comes first, because after a part is deleted, the rest is of less use.
	risk, err := run.FindRisk(s.config.stateDir, dir)
	switch {
	case risk.Blocked || risk.Running:
		return errApplyNeeded
	case risk.File || err != nil:
		return errors.Join(errUnsavedApply, err)
	}
	return disk.RemoveAll(ctx, dir, func(file string) error {
		if filepath.Base(file) == block.StateFile {
			return errUnsavedApply
		}
		return nil
	})
}

// errApplyNeeded means that a state in the checkout of the last apply may not be saved, or that something is still applying in it.
var errApplyNeeded = errors.New("the checkout of the last apply is still needed")

// errUnsavedApply means that the checkout of the last apply has a state that nothing may delete.
var errUnsavedApply = errors.New("there is an " + block.StateFile + " in the checkout of the last apply, or it can't be searched for one")

// checkForDrift does the drift check that is due. If its time hasn't come from a schedule, it is the one that a server does when it
// starts for the first time, because it can't know who applied what is there.
func (s *server) checkForDrift(ctx context.Context, item queue.Item) {
	commit, converged := s.applies.toCheck()
	if commit != item.Commit || !s.applies.driftDue() {
		return
	}
	found, err := driftResult{Result: notConverged, Commit: commit, At: now()}, error(nil)
	if converged {
		if err := s.applies.beginDrift(commit); err != nil {
			s.backlog.end(toCheck(commit), false)
			s.report("could not check for drift, and will try again", err)
			return
		}
		found, err = s.checkDrift(ctx, commit)
		s.history.SetRunning("")
	} else {
		s.log.Warn("drift isn't checked, because the last apply didn't succeed", "result", notConverged)
	}
	s.backlog.end(toCheck(commit), err == nil)
	switch {
	case err == nil:
		s.remembered(s.applies.endDrift(found))
		s.pollNow()
	case ctx.Err() != nil:
		s.remembered(s.applies.repeatDrift(true))
		s.log.Info("the drift check was cancelled")
	default:
		s.remembered(s.applies.repeatDrift(false))
		s.report("could not check for drift, and will try again", err)
	}
}

// checkDrift returns an error only if there is no result, and the server is to blame.
func (s *server) checkDrift(ctx context.Context, commit string) (found driftResult, err error) {
	config := s.config.run
	config.Commit = commit
	id := ""
	ended := func(result result.Completion) driftResult {
		return driftResult{Result: result, Commit: commit, Run: id, At: now()}
	}
	config.Started = func(started string) {
		id = started
		s.history.SetRunning(started)
	}
	if config.Env, err = s.prepare(ctx); err != nil {
		return found, err
	}
	limited, space, stop := s.limit(ctx)
	defer stop()
	if err := s.forge.Fetch(limited, s.clone(), s.config.branch, commit); err != nil {
		return found, err
	}
	s.rememberCheckout(driftOwner)
	err = git.CheckOut(limited, s.clone(), config.Repo, commit)
	if unusable := new(git.UnusableError); errors.As(err, &unusable) {
		err := run.Fail(context.WithoutCancel(ctx), config, result.KindDrift, "", err.Error())
		return ended(result.Incomplete), err
	}
	if err != nil {
		return found, reason.Wrap("GRUNTLED_BRANCH can't be checked out", err)
	}
	config.Excuse = func(failure error) error { return s.excuse(ctx, config.Env, space, failure) }
	s.log.Info("checking for drift", "commit", commit)
	s.backlog.start(toCheck(commit))
	outcome, err := run.Execute(limited, config, result.KindDrift)
	switch {
	case ctx.Err() != nil:
		return found, errors.Join(ctx.Err(), err)
	case err == nil:
		s.log.Info("checked for drift", "run", outcome.Summary.RunID, "result", outcome.Summary.Result)
		return ended(outcome.Summary.Result), nil
	}
	// The run is there unless it could not be saved or was excused. Another attempt would only find the same.
	runs, findErr := store.OpenRuns(s.config.run.Results, time.Now)
	if findErr != nil {
		return found, errors.Join(err, findErr)
	}
	if saved, findErr := runs.Get(id); findErr == nil && saved.Outcome() == store.DidFail {
		s.report("the drift check failed", err, "run", id)
		return ended(result.Incomplete), nil
	}
	return found, err
}
