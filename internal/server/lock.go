package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// lockFile is in the state directory. It stays there, because only the lock on it means something.
const lockFile = "runner.lock"

var errInUse = errors.New("another gruntled server is using GRUNTLED_STATE_DIR. Run only one for each volume")

// lock makes sure that no other server uses the same volume until unlock is called. The kernel holds the lock and
// releases it when this process ends, however that happens. So it works between containers, which can't see each other's
// processes, and a server that was killed leaves nothing that needs to be cleaned up.
//
// Nothing here can go to last-problem.txt, which may belong to the other server. So the errors are safe to publish.
func (c config) lock() (unlock func(), err error) {
	file, err := openLockFile(c.stateDir)
	if err != nil {
		return nil, unlockable(err)
	}
	// Go closes the file in every process it starts, so nothing else can keep the lock.
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errInUse
		}
		return nil, unlockable(err)
	}
	return func() { _ = file.Close() }, nil
}

func openLockFile(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
}

// unlockable leaves out the path that the error names.
func unlockable(err error) error {
	var pathError *fs.PathError
	if errors.As(err, &pathError) {
		err = pathError.Err
	}
	return fmt.Errorf("GRUNTLED_STATE_DIR can't be locked, so another server could be using it: %w", err)
}
