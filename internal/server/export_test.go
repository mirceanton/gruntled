package server

import (
	"sync/atomic"
	"testing"
	"time"
)

// AdvanceClock makes the schedules of every server that starts from now on see a clock that a test can set forward. It starts at noon on
// a day in March, so that no test depends on when it runs.
func AdvanceClock(t *testing.T) (advance func(time.Duration)) {
	var ahead atomic.Int64
	began := time.Now()
	wallClock = func() time.Time {
		return time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC).Add(time.Since(began) + time.Duration(ahead.Load()))
	}
	t.Cleanup(func() { wallClock = time.Now })
	return func(by time.Duration) { ahead.Add(int64(by)) }
}
