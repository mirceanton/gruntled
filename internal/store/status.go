package store

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"regexp"
	"time"

	"github.com/mirceanton/gruntled/internal/result"
)

const statusName = "status.json"

// ServerStatus is what the server knows apart from its runs. It is the content of status.json, which only the private UI
// reads.
type ServerStatus struct {
	Schema int `json:"schema"`
	// Repo is owner/name, and Branch is the one that gets applied.
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	// PolledAt is when a poll last worked. If the server needs the newest commit of the branch, one that couldn't ask for it didn't.
	PolledAt     time.Time         `json:"polled_at"`
	PullRequests []OpenPullRequest `json:"pull_requests"`
	// PollInterval is how many seconds the server waits between polls while GitHub is available. It is 0 if that isn't known.
	PollInterval int64 `json:"poll_interval,omitempty"`
	// RetainApplies and RetainRuns are how many seconds applies and other runs are kept. They are 0 if that isn't known.
	RetainApplies int64 `json:"retain_applies,omitempty"`
	RetainRuns    int64 `json:"retain_runs,omitempty"`
	// Blocked is set while applies are blocked.
	Blocked *Blocked `json:"blocked,omitempty"`
	// NotConverged is when the first apply started that didn't succeed since the last one that did. It is nil if there was none.
	NotConverged *time.Time `json:"not_converged_since,omitempty"`
	// DriftCheckCrashed is when the last drift check was given up because the server crashed during each attempt. It is nil if it wasn't.
	DriftCheckCrashed *time.Time `json:"drift_check_crashed_at,omitempty"`
	// NextDriftCheck is nil unless there is a schedule for it. One that is overdue is in the past.
	NextDriftCheck *time.Time `json:"next_drift_check,omitempty"`
}

// OpenPullRequest is a pull request that was open at the last poll.
type OpenPullRequest struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	// Head is the full hash of its newest commit.
	Head string `json:"head"`
	// Skipped says why it isn't planned. It is empty if it is.
	Skipped result.NotPlanned `json:"skipped,omitempty"`
	// Retried is the ID of the last run that somebody wanted to have again. Once there is a newer one, it means nothing.
	Retried string `json:"retried,omitempty"`
}

var repo = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)

// IsRepo reports whether name looks like owner/name.
func IsRepo(name string) bool { return repo.MatchString(name) }

// Blocked says why nothing is applied: the state of these units couldn't be saved.
type Blocked struct {
	Since time.Time `json:"since"`
	Units []string  `json:"units"`
}

// SaveServerStatus replaces status.json under root.
func SaveServerStatus(root string, status ServerStatus) error {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	status.Schema = 1
	status.PolledAt = status.PolledAt.UTC().Truncate(time.Second)
	if status.PullRequests == nil {
		// Without a list, readers couldn't know that there are none.
		status.PullRequests = []OpenPullRequest{}
	}
	return saveJSON(root, statusName, status)
}

// ReadServerStatus returns nil if no server has saved anything under root.
func ReadServerStatus(root string) (*ServerStatus, error) {
	var status ServerStatus
	switch err := readJSON(root, statusName, &status); {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	case status.Schema != 1:
		return nil, errors.New("status.json was written by another version of gruntled")
	case status.PullRequests == nil || status.PolledAt.IsZero():
		return nil, errors.New("status.json is incomplete")
	case !possible(status.PollInterval):
		return nil, errors.New("status.json has an impossible poll interval")
	case !possible(status.RetainApplies) || !possible(status.RetainRuns):
		return nil, errors.New("status.json has an impossible period")
	}
	for _, pr := range status.PullRequests {
		// Without these, a pull request could be shown with another one's plan.
		if pr.Number <= 0 || pr.Head == "" {
			return nil, errors.New("status.json has a pull request without a number or a commit")
		}
	}
	return &status, nil
}

// possible reports whether a number of seconds can be a time.Duration that isn't negative.
func possible(seconds int64) bool { return seconds >= 0 && seconds <= math.MaxInt64/int64(time.Second) }
