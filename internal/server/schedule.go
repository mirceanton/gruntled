package server

import (
	"time"
	// The image has no time zones of its own, and TZ says which one the schedules are in.
	_ "time/tzdata"

	"github.com/mirceanton/gruntled/internal/cron"
)

// clockSetBack is how much earlier than before it can be without the clock having been set back on purpose.
const clockSetBack = 5 * time.Minute

// wallClock says what time it is for the schedules. Tests replace it.
var wallClock = time.Now

// timetable says when a schedule comes next. Only polls use it.
//
// It starts with the server, so what a schedule had before that is skipped. From then on, a time that passes is kept until a poll
// asks, however long that takes. If there were several until then, they count as one.
type timetable struct {
	// schedule is nil if there is none.
	schedule *cron.Schedule
	next     time.Time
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

// passed returns the time that has passed since the last call. It is zero if there was none.
func (t *timetable) passed() (at time.Time) {
	if t.schedule == nil {
		return time.Time{}
	}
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
