package server

import (
	"sync"
	"time"

	"github.com/mirceanton/gruntled/internal/cron"
)

// clockSetBack is how much earlier than before it can be without the clock having been set back on purpose.
const clockSetBack = 5 * time.Minute

// wallClock says what time it is for the schedules. Tests replace it.
var wallClock = time.Now

// timetable says when a schedule comes next. It is safe for concurrent use.
//
// It starts with the server, so what a schedule had before that is skipped. From then on, a time that passes is kept until somebody
// asks, however long that takes. If there were several until then, they count as one.
type timetable struct {
	// schedule is nil if there is none.
	schedule *cron.Schedule

	// mu protects everything below.
	mu   sync.Mutex
	next time.Time
	// asked is when somebody last asked.
	asked time.Time
}

func newTimetable(schedule *cron.Schedule) *timetable {
	t := &timetable{schedule: schedule}
	if schedule != nil {
		t.asked = wallClock().Round(0)
		t.next = schedule.Next(t.asked)
	}
	return t
}

// comes returns when the schedule comes next. It is zero without one.
func (t *timetable) comes() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.next
}

// passed returns the time that has passed since the last call. It is zero if there was none.
func (t *timetable) passed() (at time.Time) {
	if t.schedule == nil {
		return time.Time{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := wallClock().Round(0)
	setBack := now.Before(t.asked.Add(-clockSetBack))
	t.asked = now
	switch {
	case setBack:
		// Otherwise nothing would run until the clock is where it was.
	case now.Before(t.next):
		return time.Time{}
	default:
		at = t.next
	}
	t.next = t.schedule.Next(now)
	return at
}
