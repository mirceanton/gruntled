package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/mirceanton/gruntled/internal/disk"
	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/reason"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
)

// attempts is what is known about the attempts to plan one commit. It is on disk before an attempt touches anything of the
// commit, because a commit can make the server crash. So an attempt that never ended counts against it.
type attempts struct {
	Head string `json:"head"`
	// Count is how many attempts count against the commit, including one that is running. It can't have more than
	// result.MaxAttempts.
	Count int `json:"count"`
	// Running means that an attempt has started and hasn't ended.
	Running bool `json:"running,omitempty"`
	// Crashed means that the last attempt never ended.
	Crashed bool `json:"crashed,omitempty"`
	// Damaged means that an attempt found the clone damaged, and wasn't counted because of that.
	Damaged bool `json:"damaged,omitempty"`
	// Unsaved means that an attempt left a state that may not be saved. Another one could create the same resources again.
	Unsaved bool `json:"unsaved,omitempty"`
	waiting
}

// attemptsOf returns what is known about the attempts to plan a commit. Those of another commit don't matter.
func (a *answers) attemptsOf(pr store.PullRequest) attempts {
	if known := a.about(pr.Number).Attempts; known.Head == pr.Head {
		return known
	}
	return attempts{Head: pr.Head}
}

func (a *answers) updateAttempts(pr store.PullRequest, change func(*attempts)) error {
	return a.update(pr.Number, func(known *record) {
		if known.Attempts.Head != pr.Head {
			known.Attempts = attempts{Head: pr.Head}
		}
		change(&known.Attempts)
	})
}

// due reports whether a commit doesn't have to wait. If it has no attempt left, only that has to be recorded.
func (a *answers) due(pr store.PullRequest) bool {
	known := a.attemptsOf(pr)
	return known.exhausted() || known.due()
}

// exhausted reports whether no other attempt may start.
func (a attempts) exhausted() bool { return !a.Running && (a.Unsaved || a.Count >= result.MaxAttempts) }

// crashed reports whether the last attempt to plan a commit never ended.
func (a *answers) crashed(pr store.PullRequest) bool { return a.attemptsOf(pr).Crashed }

// crashedCommit returns the commit of a pull request whose last attempt never ended, if that is so.
func (a *answers) crashedCommit(number int) (pr store.PullRequest, crashed bool) {
	known := a.about(number).Attempts
	return store.PullRequest{Number: number, Head: known.Head}, known.Crashed
}

// lastAttempt reports whether no attempt may follow the one that is running.
func (a *answers) lastAttempt(pr store.PullRequest) bool {
	known := a.attemptsOf(pr)
	return known.Unsaved || known.Count >= result.MaxAttempts
}

// begin records that an attempt starts. After an error it must not start.
func (a *answers) begin(pr store.PullRequest) error {
	err := a.updateAttempts(pr, func(known *attempts) { known.Count, known.Running = known.Count+1, true })
	if err != nil {
		// This can't be saved either, but what is on disk doesn't have the attempt.
		_ = a.cancelAttempt(pr)
	}
	return err
}

// cancelAttempt forgets the attempt that is running, if there is one.
func (a *answers) cancelAttempt(pr store.PullRequest) error {
	return a.updateAttempts(pr, func(known *attempts) {
		if known.Running {
			known.Count, known.Running = known.Count-1, false
		}
	})
}

// failAttempt records that the attempt that is running failed, so that the next one waits longer. counts says whether it
// counts against the commit.
func (a *answers) failAttempt(pr store.PullRequest, counts bool) error {
	return a.updateAttempts(pr, func(known *attempts) {
		if known.Running && !counts {
			known.Count--
		}
		known.Running, known.Crashed = false, false
		known.postpone(a.shortest)
	})
}

// leaveState records that no other attempt may start, because this one left a state that may not be saved.
func (a *answers) leaveState(pr store.PullRequest) error {
	return a.updateAttempts(pr, func(known *attempts) { known.Unsaved = true })
}

// forgetAttempts is for a commit that has a result.
func (a *answers) forgetAttempts(pr store.PullRequest) error {
	return a.update(pr.Number, func(known *record) { known.Attempts = attempts{} })
}

// endCrashed ends the attempts that were running when an earlier server stopped, and returns the pull requests. Their waits
// start now, so that others are planned before the server can crash again.
func (a *answers) endCrashed() (crashed []store.PullRequest, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for number, known := range a.saved {
		if !known.Attempts.Running {
			continue
		}
		known.Attempts.Running, known.Attempts.Crashed = false, true
		known.Attempts.postpone(a.shortest)
		a.saved[number] = known
		crashed = append(crashed, store.PullRequest{Number: number, Head: known.Attempts.Head})
	}
	if len(crashed) == 0 {
		return nil, nil
	}
	return crashed, a.save()
}

// recordAttempt saves what became of an attempt. If that fails, it is still known until the server restarts. Then the
// attempt counts as one that never ended.
func (s *server) recordAttempt(pr store.PullRequest, err error) {
	if err != nil {
		s.report("the end of an attempt may be forgotten after a restart", reason.Wrap(stateProblem, err), "pr", pr.Number)
	}
}

// failAttempt ends an attempt that the commit may be to blame for. After the last one, it saves a run that says that
// gruntled gave up.
func (s *server) failAttempt(pr store.PullRequest, err error) error {
	last := s.answers.lastAttempt(pr)
	s.recordAttempt(pr, s.answers.failAttempt(pr, true))
	if last {
		return errors.Join(err, s.giveUp(pr, err.Error()))
	}
	return err
}

// giveUpNow is giveUp for a commit whose last attempt couldn't be saved.
func (s *server) giveUpNow(ctx context.Context, pr store.PullRequest) error {
	const why = "The last one never ended or couldn't be saved, for example because the server ran out of memory or space."
	err := s.giveUp(pr, why)
	if err != nil && s.cleanUp(ctx) == nil {
		// What the last attempt left may have needed the space.
		err = s.giveUp(pr, why)
	}
	text := fmt.Sprintf("gruntled gave up after %d attempts", result.MaxAttempts)
	if s.answers.attemptsOf(pr).Unsaved {
		text = leftState
	}
	return errors.Join(reason.New(text), err)
}

// leftState is why a commit isn't planned again.
const leftState = "a hook in the plan may have left a state that isn't saved"

// giveUp saves a failed run for a commit that had all its attempts. It needs nothing from the commit.
func (s *server) giveUp(pr store.PullRequest, details string) error {
	if s.answers.attemptsOf(pr).Unsaved {
		return s.saveFailed(pr, result.UnsavedState, "a hook may have left a state that couldn't be saved\n"+details)
	}
	return s.saveFailed(pr, result.GaveUp, fmt.Sprintf("gave up after %d attempts\n%s", result.MaxAttempts, details))
}

// failDamaged ends an attempt that found the clone damaged. Usually a disk or a crash is to blame, so the first time doesn't
// count. But nobody can tell, so it does if this happens again.
func (s *server) failDamaged(pr store.PullRequest, err error) error {
	if s.answers.attemptsOf(pr).Damaged {
		return s.failAttempt(pr, err)
	}
	s.recordAttempt(pr, errors.Join(s.answers.updateAttempts(pr, func(known *attempts) { known.Damaged = true }), s.answers.failAttempt(pr, false)))
	return err
}

// failFull ends an attempt during which a volume ran out of space. It counts, unless the branch doesn't even fit on its own.
func (s *server) failFull(ctx, limited context.Context, pr store.PullRequest, err error) error {
	fits := s.branchFits(ctx, limited)
	switch {
	case ctx.Err() != nil:
		return err
	case !fits && limited.Err() == nil:
		s.recordAttempt(pr, s.answers.failAttempt(pr, false))
		return err
	}
	return s.failAttempt(pr, err)
}

// branchFits reports whether the branch can be fetched and checked out if there is nothing of any pull request.
func (s *server) branchFits(ctx, limited context.Context) bool {
	s.ranOut = true
	if s.cleanUp(ctx) != nil {
		return false
	}
	space := s.config.watchSpace()
	defer space.stop()
	branch := "refs/heads/" + s.config.branch
	if s.forge.FetchBranch(limited, s.clone(), s.config.branch) != nil {
		return false
	}
	err := git.CheckOutMerged(limited, s.clone(), s.config.run.Repo, s.config.branch, branch)
	fits := err == nil && space.problem() == nil
	// Nothing ran in it, so a state in it is one of the branch.
	return disk.RemoveAll(context.WithoutCancel(ctx), s.config.run.Repo, nil) == nil && fits
}
