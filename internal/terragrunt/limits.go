package terragrunt

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"time"

	"github.com/mirceanton/gruntled/internal/process"
)

// These limit what the units of one plan or drift check can make gruntled save. Tests lower them.
var (
	// maxPlanTexts is for all readable plans together. A unit whose plan doesn't fit can't be reviewed, so it is unknown.
	maxPlanTexts int64 = 32 << 20
	// maxErrorText is for the error of one unit, and maxErrorTexts for all of them.
	maxErrorText, maxErrorTexts = 1 << 20, 8 << 20
)

var errPlanTooLong = errors.New("the readable plan is too long to be saved, so nobody could review it")

// limitedBuffer keeps the first bytes that are written to it, up to most. Writing never fails.
type limitedBuffer struct {
	bytes.Buffer
	most int64
	over bool
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	fits := min(int64(len(data)), b.most-int64(b.Len()))
	_, _ = b.Buffer.Write(data[:fits])
	b.over = b.over || fits < int64(len(data))
	return len(data), nil
}

// takeSpace reports whether size more bytes fit into most, and counts them if so.
func takeSpace(used *atomic.Int64, size, most int64) bool {
	if used.Add(size) <= most {
		return true
	}
	used.Add(-size)
	return false
}

// limitErrors shortens the error texts of units.
func limitErrors(units []Unit) {
	left := maxErrorTexts
	for i := range units {
		text := units[i].ErrorText
		most := min(maxErrorText, left)
		if len(text) > most {
			mark := fmt.Sprintf("\n=== gruntled cut %d bytes here, because the errors of this run are too long ===\n", len(text)-most)
			text = text[:most/2] + mark + text[len(text)-(most-most/2):]
			units[i].ErrorText = text
		}
		left = max(0, left-len(text))
	}
}

// runWithLog runs a command that writes to log. Unlike with cmd.Stdout, a process that the command leaves behind can't hold
// this up, and log needn't be a file. The command never waits for anything but log itself.
func runWithLog(cmd *exec.Cmd, log io.Writer) error {
	if file, ok := log.(*os.File); ok {
		cmd.Stdout, cmd.Stderr = file, file
		return process.Run(cmd)
	}
	from, to, err := os.Pipe()
	if err != nil {
		return err
	}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(log, from)
	}()
	cmd.Stdout, cmd.Stderr = to, to
	err = process.Run(cmd)
	_ = to.Close()
	// Everything in the command's process group is gone, but something could have left it and still write.
	_ = from.SetReadDeadline(time.Now().Add(time.Second))
	<-copied
	_ = from.Close()
	return err
}
