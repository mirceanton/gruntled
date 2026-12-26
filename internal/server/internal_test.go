package server

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mirceanton/gruntled/internal/queue"
)

// Nothing queues these yet. If something did by mistake, they must not run as a plan.
func TestUnknownKindsAreRefused(t *testing.T) {
	for _, kind := range []queue.Kind{queue.Apply, queue.Drift, 99} {
		var log bytes.Buffer
		s := &server{log: slog.New(slog.NewTextHandler(&log, nil)), retries: newRetries(time.Minute)}
		s.config.workDir, s.config.run.Results = t.TempDir(), t.TempDir()
		s.config.secretsDir = t.TempDir()
		s.do(t.Context(), queue.Item{Kind: kind})
		if got := log.String(); strings.Contains(got, "msg=planning") || !strings.Contains(got, "can't do this kind of work") {
			t.Errorf("kind %d: got log %q", kind, got)
		}
	}
}

// The server must not start if the lock wouldn't stop another one.
func TestLockThatDoesNothing(t *testing.T) {
	realFlock, realFileSystem := flock, fileSystem
	t.Cleanup(func() { flock, fileSystem = realFlock, realFileSystem })
	for _, test := range []struct {
		name       string
		flock      func(int, int) error
		fileSystem func(string) (uint64, error)
		want       error
	}{
		{"real lock", realFlock, realFileSystem, nil},
		{"Docker Desktop", realFlock, func(string) (uint64, error) { return 0x6a656a63, nil }, errLockIsUnsafe},
		{"lock that is granted twice", func(int, int) error { return nil }, realFileSystem, errLockIsUnsafe},
		{"no locks", func(int, int) error { return syscall.ENOTSUP }, realFileSystem, errLockFailed},
		{"unknown file system", realFlock, func(string) (uint64, error) { return 0, syscall.EIO }, errLockFailed},
	} {
		flock, fileSystem = test.flock, test.fileSystem
		unlock, err := config{stateDir: t.TempDir()}.lock()
		if !errors.Is(err, test.want) || (unlock == nil) != (err != nil) {
			t.Errorf("%s: got error %v, want %v", test.name, err, test.want)
		}
		if unlock != nil {
			unlock()
		}
	}
}
