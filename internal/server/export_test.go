package server

import (
	"sync/atomic"
	"testing"
	"time"
)

// AdvanceClock makes the schedules of every server that starts from now on see a clock that a test can set forward.
func AdvanceClock(t *testing.T) (advance func(time.Duration)) {
	var ahead atomic.Int64
	wallClock = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	t.Cleanup(func() { wallClock = time.Now })
	return func(by time.Duration) { ahead.Add(int64(by)) }
}
