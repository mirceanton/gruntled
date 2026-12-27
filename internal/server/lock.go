package server

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// lockFile is in the state directory. It stays there, because only the lock on it means something.
const lockFile = "runner.lock"

// Why a server can't have the volume for itself. They are printed, and nothing can go to last-problem.txt, which may
// belong to the other server. So they are complete, and never include what the operating system said.
var (
	errInUse        = errors.New("another gruntled server is using GRUNTLED_STATE_DIR. Run only one for each volume")
	errStateDir     = errors.New("GRUNTLED_STATE_DIR can't be used. The server must be able to create and write files in it")
	errLockFailed   = errors.New("GRUNTLED_STATE_DIR can't be locked, so another server could be using it")
	errLockIsUnsafe = errors.New("GRUNTLED_STATE_DIR is on a file system where a lock doesn't keep other containers out, " +
		"such as a bind mount in Docker Desktop. Use a named volume for it")
)

// fakeOwner is the type of the file system that Docker Desktop puts between containers and a directory of the host. A lock
// there isn't noticed by other containers.
const fakeOwner = 0x6a656a63

// flock and fileSystem are system calls that tests replace.
var (
	flock      = syscall.Flock
	fileSystem = func(dir string) (uint64, error) {
		var stat syscall.Statfs_t
		err := syscall.Statfs(dir, &stat)
		return uint64(stat.Type), err
	}
)

// lock makes sure that no other server uses the same volume until unlock is called. The kernel holds the lock and
// releases it when this process ends, however that happens. So it works between containers, which can't see each other's
// processes, and a server that was killed leaves nothing that needs to be cleaned up.
func (c config) lock() (unlock func(), err error) {
	if os.MkdirAll(c.stateDir, 0o700) != nil {
		return nil, errStateDir
	}
	if kind, err := fileSystem(c.stateDir); err != nil {
		return nil, errLockFailed
	} else if kind == fakeOwner {
		return nil, errLockIsUnsafe
	}
	path := filepath.Join(c.stateDir, lockFile)
	// Go closes the file in every process it starts, so nothing else can keep the lock.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errStateDir
	}
	if err := tryLock(file); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errInUse
		}
		return nil, errLockFailed
	}
	if err := checkLock(path); err != nil {
		_ = file.Close()
		return nil, err
	}
	return func() { _ = file.Close() }, nil
}

func tryLock(file *os.File) error {
	for {
		if err := flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// checkLock returns an error if the lock on a file, which this process holds, does nothing. A real one is refused to
// anyone who opens the file again, even here. Docker Desktop's file system grants it, and others may as well.
func checkLock(path string) error {
	again, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return errStateDir
	}
	defer func() { _ = again.Close() }()
	switch err := tryLock(again); {
	case err == nil:
		return errLockIsUnsafe
	case errors.Is(err, syscall.EWOULDBLOCK):
		return nil
	default:
		return errLockFailed
	}
}
