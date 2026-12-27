// Package disk says how much space is left, and frees it.
package disk

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Low is the free space in bytes below which a volume counts as full.
const Low = 1 << 20

// Free returns the free space of the volume that holds a directory, in bytes. It is 0 if no more files can be created.
// Tests replace it.
var Free = func(dir string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, err
	}
	// Some file systems don't count files, and report none at all.
	if stat.Files > 0 && stat.Ffree == 0 {
		return 0, nil
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

// RemoveAll deletes a directory and everything in it, like os.RemoveAll, but also when directories in it are read-only.
// Those can be part of a module that was downloaded, and only root can delete what is in them.
func RemoveAll(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return RemoveAllIn(root, filepath.Base(path))
}

// RemoveAllIn is like RemoveAll for something in root. It never follows a link out of root.
func RemoveAllIn(root *os.Root, name string) error {
	if root.RemoveAll(name) == nil {
		return nil
	}
	_ = fs.WalkDir(root.FS(), name, func(path string, entry fs.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			_ = root.Chmod(path, 0o700)
		}
		return nil
	})
	return root.RemoveAll(name)
}
