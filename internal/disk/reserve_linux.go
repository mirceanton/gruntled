package disk

import (
	"os"
	"syscall"
)

// Reserve sets space aside for what will be written to a file, so that this works even once the disk is full. The file's size
// stays the same. Not every file system can do it.
func Reserve(file *os.File, size int64) error {
	const keepSize = 1 // FALLOC_FL_KEEP_SIZE
	return syscall.Fallocate(int(file.Fd()), keepSize, 0, size)
}
