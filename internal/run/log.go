package run

import (
	"bytes"
	"fmt"
	"slices"
	"sync"

	"github.com/mirceanton/gruntled/internal/block"
)

// maxLog is how many bytes of the log of a plan or drift check are kept. Tests lower it.
var maxLog = 16 << 20

// shortLog keeps the beginning and the end of a log in memory. A log can be made endless, and it stays as long as its run.
// It is safe for concurrent use, and writing never fails.
type shortLog struct {
	mu         sync.Mutex
	start, end []byte
	// written counts everything that didn't fit into start.
	written int64
	// printed searches everything, because a text that says that a state is lost can be in the part that is cut.
	printed printedState
}

// printedState notices when OpenTofu says that it printed a state instead of saving it, however the output is divided.
type printedState struct {
	end   []byte
	found bool
}

func (f *printedState) Write(data []byte) (int, error) {
	seen := slices.Concat(f.end, data)
	f.found = f.found || bytes.Contains(seen, block.PrintedMessage)
	f.end = slices.Clone(seen[max(0, len(seen)-len(block.PrintedMessage)+1):])
	return len(data), nil
}

func (l *shortLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.printed.Write(data)
	size, half := len(data), maxLog/2
	first := min(size, half-len(l.start))
	l.start = append(l.start, data[:first]...)
	data = data[first:]
	l.written += int64(len(data))
	// Dropping what is too old only now and then avoids moving everything each time.
	l.end = append(l.end, data[max(0, len(data)-half):]...)
	if len(l.end) > 2*half {
		l.end = append(l.end[:0], l.end[len(l.end)-half:]...)
	}
	return size, nil
}

// text returns the log, and how many bytes were cut from its middle. The text says where.
func (l *shortLog) text() (text []byte, cut int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	end := l.end[max(0, len(l.end)-maxLog/2):]
	if cut = l.written - int64(len(end)); cut == 0 {
		return slices.Concat(l.start, end), 0
	}
	mark := fmt.Sprintf("\n\n=== gruntled cut %d bytes here, because it keeps only %d bytes of a log ===\n\n", cut, maxLog)
	return slices.Concat(l.start, []byte(mark), end), cut
}
