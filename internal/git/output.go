package git

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"

	"github.com/mirceanton/gruntled/internal/process"
)

// outputLimit is how many bytes git may print about a commit's files. A few small objects can describe a tree with more
// files than any disk could hold. Tests lower it.
var outputLimit = 32 << 20

// messageLimit is how much is kept of what git prints for people.
const messageLimit = 1 << 20

// errTooMuch means that git printed more than outputLimit.
var errTooMuch = errors.New("the commit has too many files to look at all of them")

// eachRecord runs a git command and calls do with each part of its output that ends with a NUL. It never holds more than one
// of them in memory. It stops git at the first error of do, and after limit bytes, unless that is 0.
func eachRecord(cmd *exec.Cmd, limit int, do func(string) error) error {
	out := &records{do: do, limit: limit}
	err := outputTo(cmd, out)
	if out.err != nil {
		// git was stopped because of this, whatever it says itself.
		return out.err
	}
	return err
}

type records struct {
	do          func(string) error
	limit, size int
	started     []byte
	err         error
}

func (r *records) Write(data []byte) (int, error) {
	r.size += len(data)
	if r.limit > 0 && r.size > r.limit {
		r.err = errTooMuch
		return 0, r.err
	}
	for rest := data; ; {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			r.started = append(r.started, rest...)
			return len(data), nil
		}
		record := string(r.started) + string(rest[:end])
		r.started, rest = r.started[:0], rest[end+1:]
		if r.err = r.do(record); r.err != nil {
			return 0, r.err
		}
	}
}

// start is a writer that keeps only the first messageLimit bytes.
type start struct{ bytes.Buffer }

func (s *start) Write(data []byte) (int, error) {
	_, _ = s.Buffer.Write(data[:min(len(data), messageLimit-s.Len())])
	return len(data), nil
}

// output runs a command and returns what it prints. The error includes what it wrote to stderr, so it is private.
func output(cmd *exec.Cmd) (string, error) {
	var stdout bytes.Buffer
	err := outputTo(cmd, &stdout)
	return string(bytes.TrimSpace(stdout.Bytes())), err
}

func outputTo(cmd *exec.Cmd, stdout io.Writer) error {
	var stderr start
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	if err := process.RunExpendable(cmd); err != nil {
		return fmt.Errorf("git: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	return nil
}
