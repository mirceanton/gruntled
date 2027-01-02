package store

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/mirceanton/gruntled/internal/result"
)

// ServerRequests is where the private UI leaves its requests for the server, unless GRUNTLED_REQUESTS_DIR says something else.
const ServerRequests = "/data/requests"

// retryPrefix starts the name of a file that asks for another plan. The ID of the run to replace follows. The file is empty: the private
// UI can write it, so the server must not have to trust anything in it.
const retryPrefix = "retry-"

// RequestRetry asks the server to plan a pull request again, because of a run. dir is the directory for requests.
func RequestRetry(dir, run string) error {
	if id, valid := parseID(run); !valid || id.kind != result.KindPlan || id.pr == 0 {
		return errors.New("only the plan of a pull request can be retried")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(retryPrefix+run, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

// RetryRequests returns the IDs of the runs for which RequestRetry was called. Without the directory there are none.
func RetryRequests(dir string) (runs []string, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	for _, entry := range entries {
		if run, found := strings.CutPrefix(entry.Name(), retryPrefix); found {
			if _, valid := parseID(run); valid {
				runs = append(runs, run)
			}
		}
	}
	return runs, err
}

// EndRetryRequest deletes a request that the server has dealt with.
func EndRetryRequest(dir, run string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.Remove(retryPrefix + run)
}
