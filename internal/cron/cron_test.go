package cron_test

import (
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/mirceanton/gruntled/internal/cron"
)

const layout = "2006-01-02 15:04 -0700"

func TestNext(t *testing.T) {
	for _, test := range []struct{ schedule, zone, after, want string }{
		{"30 2 * * *", "UTC", "2026-12-28 02:29 +0000", "2026-12-28 02:30 +0000"},
		// The same time doesn't count again.
		{"30 2 * * *", "UTC", "2026-12-28 02:30 +0000", "2026-12-29 02:30 +0000"},
		{"*/20 * * * *", "UTC", "2026-12-31 23:40 +0000", "2027-01-01 00:00 +0000"},
		{"5/25 * * * *", "UTC", "2026-12-28 00:30 +0000", "2026-12-28 00:55 +0000"},
		{"0 8-18/4,23 * * *", "UTC", "2026-12-28 16:00 +0000", "2026-12-28 23:00 +0000"},
		// 28 December 2026 is a Monday.
		{"0 3 * * 7", "UTC", "2026-12-28 00:00 +0000", "2027-01-03 03:00 +0000"},
		{"0 3 * * sun", "UTC", "2026-12-28 00:00 +0000", "2027-01-03 03:00 +0000"},
		{"0 3 * * mon-fri", "UTC", "2027-01-01 04:00 +0000", "2027-01-04 03:00 +0000"},
		{"0 3 * * 5-7", "UTC", "2027-01-02 04:00 +0000", "2027-01-03 03:00 +0000"},
		{"0 0 1 JAN,jul *", "UTC", "2026-12-28 00:00 +0000", "2027-01-01 00:00 +0000"},
		// With both, either is enough.
		{"0 0 15 * 3", "UTC", "2026-12-28 00:00 +0000", "2026-12-30 00:00 +0000"},
		{"0 0 */2 * 3", "UTC", "2026-12-28 00:00 +0000", "2027-01-13 00:00 +0000"},
		{"0 0 29 2 *", "UTC", "2096-03-01 00:00 +0000", "2104-02-29 00:00 +0000"},
		{"0 4 * * *", "Europe/Bucharest", "2026-12-28 01:59 +0000", "2026-12-28 04:00 +0200"},
		// The clock jumps from 03:00 to 04:00, so what is skipped comes right after that, and only once.
		{"30 3 * * *", "Europe/Bucharest", "2026-03-29 02:00 +0200", "2026-03-29 04:00 +0300"},
		{"30 3 * * *", "Europe/Bucharest", "2026-03-29 04:00 +0300", "2026-03-30 03:30 +0300"},
		{"*/30 * * * *", "Europe/Bucharest", "2026-03-29 04:00 +0300", "2026-03-29 04:30 +0300"},
		// The clock goes back from 04:00 to 03:00, and only the first time counts.
		{"30 3 * * *", "Europe/Bucharest", "2026-10-25 02:00 +0300", "2026-10-25 03:30 +0300"},
		{"30 3 * * *", "Europe/Bucharest", "2026-10-25 03:30 +0300", "2026-10-26 03:30 +0200"},
		{"30 3 * * *", "Europe/Bucharest", "2026-10-25 03:10 +0200", "2026-10-26 03:30 +0200"},
		// Here the clock skips midnight.
		{"0 0 * * *", "America/Havana", "2026-03-07 12:00 -0500", "2026-03-08 01:00 -0400"},
	} {
		schedule, err := cron.Parse(test.schedule)
		if err != nil {
			t.Errorf("%s: %v", test.schedule, err)
			continue
		}
		zone, err := time.LoadLocation(test.zone)
		if err != nil {
			t.Fatal(err)
		}
		after, err := time.Parse(layout, test.after)
		if err != nil {
			t.Fatal(err)
		}
		if got := schedule.Next(after.In(zone)).Format(layout); got != test.want {
			t.Errorf("%s after %s: got %s, want %s", test.schedule, test.after, got, test.want)
		}
	}
}

func TestInvalidSchedules(t *testing.T) {
	for _, text := range []string{
		"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * 32 * *", "* * * 13 *", "* * * * 8", "@daily",
		"-1 * * * *", "+1 * * * *", "5-1 * * * *", "*/0 * * * *", "1, * * * *", "a * * * *", "1-2-3 * * * *", "*/ * * * *", "1/2/3 * * * *", "mon * * * *",
		// This day never comes.
		"0 0 30 2 *",
	} {
		if _, err := cron.Parse(text); err == nil {
			t.Errorf("%q was accepted", text)
		}
	}
}
