// Package disk says how much space is left, and frees it.
package disk

import (
	"context"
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

// Empty deletes the files in a directory, which can take long if there are many. It stops when ctx ends, which is the only
// error it returns.
func Empty(ctx context.Context, path string) error {
	return filepath.WalkDir(path, func(path string, entry fs.DirEntry, _ error) error {
		if ctx.Err() == nil && entry != nil && !entry.IsDir() {
			_ = os.Remove(path)
		}
		return ctx.Err()
	})
}

// RemoveAll deletes a directory and everything in it, like os.RemoveAll, but also when directories in it are read-only.
// Those can be part of a module that was downloaded, and only root can delete what is in them.
func RemoveAll(path string) error {
	if os.RemoveAll(path) == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(path string, entry fs.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}
