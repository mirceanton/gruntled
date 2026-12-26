package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const statusName = "status.json"

// ServerStatus is what the server knows apart from its runs. It is the content of status.json, which only the private UI
// reads.
type ServerStatus struct {
	Schema int `json:"schema"`
	// Repo is owner/name, and Branch is the one that gets applied.
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	// PolledAt is when GitHub last listed the pull requests.
	PolledAt     time.Time         `json:"polled_at"`
	PullRequests []OpenPullRequest `json:"pull_requests"`
	// Blocked is set while applies are blocked, and NextDriftCheck while one is scheduled. The server does neither yet.
	Blocked        *Blocked   `json:"blocked,omitempty"`
	NextDriftCheck *time.Time `json:"next_drift_check,omitempty"`
}

// OpenPullRequest is a pull request that was open at the last poll.
type OpenPullRequest struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	// Head is the full hash of its newest commit.
	Head string `json:"head"`
	// Skipped says why it is never planned: "fork" or "other_branch". It is empty if it is planned.
	Skipped string `json:"skipped,omitempty"`
}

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
	return (&Run{Dir: root}).saveJSON(statusName, status)
}

// ReadServerStatus returns nil if no server has saved anything under root.
func ReadServerStatus(root string) (*ServerStatus, error) {
	// It has the same protection as the files of a run.
	data, size, err := (&SavedRun{dir: root}).read(statusName, 0, maxJSON)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var status ServerStatus
	if size > int64(len(data)) || json.Unmarshal(data, &status) != nil {
		return nil, fmt.Errorf("%s is damaged", filepath.Join(root, statusName))
	}
	if status.Schema != 1 {
		return nil, fmt.Errorf("%s was written by another version of gruntled", filepath.Join(root, statusName))
	}
	return &status, nil
}
