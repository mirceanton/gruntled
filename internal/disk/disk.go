// Package disk says how much space is left, and frees it.
package disk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Low is the free space in bytes below which a volume counts as full.
const Low = 1 << 20

// ForApply is the free space below which no unit is applied. A state that can't be saved, and what OpenTofu prints, must fit in it.
const ForApply = 16 << 20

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

// longPath is how long a path may get before RemoveAll moves what is behind it. Systems refuse paths above 4,096 bytes, or
// 1,024 on a Mac.
const longPath = 700

// RemoveAll deletes a file, or a directory and everything in it, even if directories in it are read-only. Those can be part
// of a module that was downloaded, and only root can delete what is in them.
//
// It can take long. If ctx ends first, it returns an error, and the next call goes on where this one stopped. before is
// called with each file that is about to be deleted, and can move it elsewhere. It can be nil.
func RemoveAll(ctx context.Context, path string, before func(file string) error) error {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	}
	r := removal{ctx: ctx, root: path, before: before}
	return r.remove(path, info.IsDir())
}

type removal struct {
	ctx    context.Context
	root   string
	before func(string) error
	moved  int
}

func (r *removal) remove(path string, isDir bool) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if !isDir {
		if r.before != nil {
			if err := r.before(path); err != nil {
				return err
			}
		}
		return missingIsFine(os.Remove(path))
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return err
	}
	if path != r.root && len(path)-len(r.root) > longPath {
		// The loop over the root finds it again under its new name.
		for {
			r.moved++
			to := filepath.Join(r.root, fmt.Sprintf(".deep-%d", r.moved))
			if _, err := os.Lstat(to); errors.Is(err, fs.ErrNotExist) {
				return os.Rename(path, to)
			}
		}
	}
	for {
		// A directory can have more entries than fit in memory.
		entries, err := readSome(path)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return missingIsFine(os.Remove(path))
		}
		for _, entry := range entries {
			if err := r.remove(filepath.Join(path, entry.Name()), entry.IsDir()); err != nil {
				return err
			}
		}
	}
}

func readSome(path string) ([]fs.DirEntry, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	entries, err := dir.ReadDir(100)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return entries, errors.Join(err, dir.Close())
}

func missingIsFine(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// RemoveAllIn is like RemoveAll for something in root, but it doesn't stop early. It never follows a link out of root.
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
