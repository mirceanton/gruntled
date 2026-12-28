package server

import (
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mirceanton/gruntled/internal/cron"
)

func TestTimetable(t *testing.T) {
	zone, err := time.LoadLocation("Europe/Bucharest")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 2, 0, 0, 0, zone)
	wallClock = func() time.Time { return now }
	t.Cleanup(func() { wallClock = time.Now })
	schedule, err := cron.Parse("30 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	table := newTimetable(schedule)
	for _, step := range []struct {
		what   string
		now    time.Time
		passed string
	}{
		{"before it", time.Date(2026, 12, 28, 3, 29, 59, 0, zone), ""},
		{"after it", time.Date(2026, 12, 28, 3, 30, 1, 0, zone), "28 03:30"},
		{"again", time.Date(2026, 12, 28, 3, 31, 0, 0, zone), ""},
		{"a small correction of the clock", time.Date(2026, 12, 28, 3, 29, 59, 0, zone), ""},
		{"the same time again", time.Date(2026, 12, 28, 3, 30, 0, 0, zone), ""},
		{"three days later", time.Date(2026, 12, 31, 12, 0, 0, 0, zone), "29 03:30"},
		{"only once", time.Date(2026, 12, 31, 12, 1, 0, 0, zone), ""},
		{"the clock is a year ahead", time.Date(2027, 12, 31, 12, 0, 0, 0, zone), "01 03:30"},
		{"the clock is right again", time.Date(2026, 12, 31, 12, 2, 0, 0, zone), ""},
		{"the next day", time.Date(2027, 1, 1, 4, 0, 0, 0, zone), "01 03:30"},
	} {
		now = step.now
		got := ""
		if at := table.passed(); !at.IsZero() {
			got = at.Format("02 15:04")
		}
		if got != step.passed {
			t.Errorf("%s: got %q, want %q", step.what, got, step.passed)
		}
	}
	if at := newTimetable(nil).passed(); !at.IsZero() {
		t.Errorf("got %s without a schedule", at)
	}
}

// The last apply can end right after a time has passed, before anybody has asked for that.
func TestTimeJustBeforeTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		advance := AdvanceClock(t)
		daily, err := cron.Parse("0 3 * * *")
		if err != nil {
			t.Fatal(err)
		}
		c := config{stateDir: t.TempDir(), applySchedule: daily, driftSchedule: daily, pollInterval: time.Hour}
		a := loaded(t, c)
		seeing(t, a, worldCommits[0])
		s := &server{config: c, applies: a, log: slog.New(slog.DiscardHandler), applyTimes: newTimetable(daily), driftTimes: newTimetable(daily)}
		worked, ended := make(chan struct{}), make(chan struct{})
		go func() { s.watchSchedules(worked); close(ended) }()
		synctest.Wait()
		advance(24 * time.Hour)
		close(worked)
		<-ended
		// This is what the next server knows.
		if next := loaded(t, c).saved; !next.ApplyDue || !next.Drift.Pending {
			t.Errorf("got %+v", next)
		}
	})
}
