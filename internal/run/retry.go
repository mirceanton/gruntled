package run

import (
	"context"
	"errors"
	"os"
	"strconv"
	"time"

	"github.com/mirceanton/gruntled/internal/git"
	"github.com/mirceanton/gruntled/internal/result"
	"github.com/mirceanton/gruntled/internal/store"
	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// Retry says how often an apply that fails is tried, and how long to wait in between.
type Retry struct {
	// Attempts includes the first one.
	Attempts int
	// First is the first wait. Each one after it is twice as long, up to Longest.
	First, Longest time.Duration
}

// RetryFromEnv returns the settings in section 10 of docs/design.md.
func RetryFromEnv() (Retry, error) {
	retry := Retry{Attempts: 3, First: time.Minute, Longest: 15 * time.Minute}
	if text := os.Getenv("GRUNTLED_RETRY_MAX_ATTEMPTS"); text != "" {
		var err error
		if retry.Attempts, err = strconv.Atoi(text); err != nil || retry.Attempts < 1 {
			return retry, errors.New("GRUNTLED_RETRY_MAX_ATTEMPTS must be a number of at least 1")
		}
	}
	for _, setting := range []struct {
		name string
		wait *time.Duration
	}{{"GRUNTLED_RETRY_INITIAL_BACKOFF", &retry.First}, {"GRUNTLED_RETRY_MAX_BACKOFF", &retry.Longest}} {
		if text := os.Getenv(setting.name); text != "" {
			var err error
			if *setting.wait, err = time.ParseDuration(text); err != nil || *setting.wait <= 0 {
				return retry, errors.New(setting.name + " must be a duration such as 1m")
			}
		}
	}
	return retry, nil
}

// Wait returns how long to wait after an attempt that failed. attempt counts from 1.
func (r Retry) Wait(attempt int) time.Duration {
	wait := min(r.First, r.Longest)
	for ; attempt > 1 && wait < r.Longest; attempt-- {
		if wait > r.Longest/2 {
			return r.Longest
		}
		wait *= 2
	}
	return wait
}

// Attempt is one attempt to apply every unit.
type Attempt struct {
	// Number counts from 1.
	Number int
	// Outcome and Err are what Execute returned.
	Outcome *Outcome
	Err     error
	// Wait is how long it takes until the next attempt, or 0 if this was the last one.
	Wait time.Duration
}

// Apply applies every unit with Execute, and tries again after a failure that could be temporary. Each attempt is a run of
// its own, and done is called right after it. The result is that of the last attempt. If ctx is cancelled during a wait, no
// other attempt starts.
func Apply(ctx context.Context, config Config, retry Retry, done func(Attempt)) (*Outcome, error) {
	// An apply can leave files behind that aren't committed, and then a later attempt couldn't tell the commit any more.
	commit := git.Commit(ctx, config.Repo)
	config.commit = &commit
	for attempt := (Attempt{Number: 1}); ; attempt.Number++ {
		config.Attempt = attempt.Number
		attempt.Outcome, attempt.Err = Execute(ctx, config, result.KindApply)
		attempt.Wait = 0
		if attempt.Number < retry.Attempts && ctx.Err() == nil && MayBeTemporary(attempt.Outcome, attempt.Err) {
			attempt.Wait = retry.Wait(attempt.Number)
		}
		done(attempt)
		if attempt.Wait == 0 {
			return attempt.Outcome, attempt.Err
		}
		select {
		case <-ctx.Done():
			return attempt.Outcome, errors.New("interrupted while waiting for the next attempt")
		case <-time.After(attempt.Wait):
		}
	}
}

// MayHaveLostState reports whether an apply that ended may not have saved a state, or its plan. Then applies are blocked.
func MayHaveLostState(outcome *Outcome, err error) bool {
	return outcome != nil && outcome.Unsaved.Possible || errors.Is(err, terragrunt.ErrUnsavedByHook)
}

// MayBeTemporary reports whether an apply is worth repeating, and safe to repeat.
func MayBeTemporary(outcome *Outcome, err error) bool {
	switch {
	case errors.Is(err, ErrBlocked) || MayHaveLostState(outcome, err):
		return false
	case errors.Is(err, ErrTimeLimit):
		// It would only take as long again, and create again whatever it was stopped at.
		return false
	case outcome == nil:
		// Nothing was applied.
		return err != nil
	default:
		// If every unit was applied, only the cleanup failed.
		return outcome.Status == store.Failed && outcome.Summary.Result != result.Complete
	}
}
