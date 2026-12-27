//go:build !linux

package disk

import (
	"errors"
	"os"
)

// Reserve only works on Linux.
func Reserve(*os.File, int64) error { return errors.ErrUnsupported }
