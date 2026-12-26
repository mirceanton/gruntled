// Package disk says how much space is left.
package disk

import "syscall"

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
