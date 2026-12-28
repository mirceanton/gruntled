// Package cron works out when a schedule in the usual format of cron comes next.
package cron

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Schedule is a schedule with five fields: minute, hour, day of the month, month and day of the week.
type Schedule struct {
	minutes, hours, days, months, weekdays []bool
	// eitherDay means that both kinds of day are limited. Then one of them is enough, as in every other cron.
	eitherDay bool
}

type field struct {
	least, most int
	// names stand for the numbers from least on.
	names []string
}

var fields = []field{
	{0, 59, nil}, {0, 23, nil}, {1, 31, nil},
	{1, 12, []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}},
	// Sunday is 0 and 7.
	{0, 7, []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}},
}

var errInvalid = errors.New("a schedule must have five fields, as in 30 2 * * *: minute, hour, day of the month, month and day of the week")

// Parse reads a schedule. Lists, ranges, steps and the English names of months and days are allowed.
func Parse(text string) (*Schedule, error) {
	parts := strings.Fields(text)
	if len(parts) != len(fields) {
		return nil, errInvalid
	}
	var sets [5][]bool
	for i, part := range parts {
		if sets[i] = fields[i].parse(strings.ToLower(part)); sets[i] == nil {
			return nil, errInvalid
		}
	}
	s := &Schedule{sets[0], sets[1], sets[2], sets[3], sets[4], parts[2][0] != '*' && parts[4][0] != '*'}
	s.weekdays[0] = s.weekdays[0] || s.weekdays[7]
	if s.Next(time.Unix(0, 0).UTC()).IsZero() {
		return nil, errors.New("the schedule names a day that never comes")
	}
	return s, nil
}

// parse returns which numbers a field allows, or nil if it is invalid.
func (f field) parse(text string) []bool {
	allowed := make([]bool, f.most+1)
	for item := range strings.SplitSeq(text, ",") {
		numbers, stepText, stepped := strings.Cut(item, "/")
		from, to, step := f.least, f.most, 1
		if numbers != "*" {
			first, last, isRange := strings.Cut(numbers, "-")
			from = f.number(first)
			switch {
			case isRange:
				to = f.number(last)
			case !stepped:
				to = from
			}
		}
		if stepped {
			step = number(stepText)
		}
		if from < f.least || to > f.most || from > to || step < 1 {
			return nil
		}
		for i := from; i <= to; i += step {
			allowed[i] = true
		}
	}
	return allowed
}

func (f field) number(text string) int {
	if i := slices.Index(f.names, text); i >= 0 {
		return f.least + i
	}
	return number(text)
}

// number returns -1 for anything but digits.
func number(text string) int {
	n, err := strconv.ParseUint(text, 10, 16)
	if err != nil {
		return -1
	}
	return int(n)
}

// Next returns the first time of the schedule after another one, in the same time zone. A time that the clock skips when daylight
// saving time begins comes right after the gap, and one that comes twice when it ends counts only the first time.
func (s *Schedule) Next(after time.Time) time.Time {
	year, month, day := after.Date()
	// There can be 8 years between two leap days.
	const most = 8*366 + 1
	for i := range most {
		// The day is only a date here, so its time zone doesn't matter.
		date := time.Date(year, month, day+i, 0, 0, 0, 0, time.UTC)
		if !s.allows(date) {
			continue
		}
		for hour, allowed := range s.hours {
			for minute := range s.minutes {
				if !allowed || !s.minutes[minute] {
					continue
				}
				if at := first(date, hour, minute, after.Location()); at.After(after) {
					return at
				}
			}
		}
	}
	return time.Time{}
}

func (s *Schedule) allows(date time.Time) bool {
	day, weekday := s.days[date.Day()], s.weekdays[date.Weekday()]
	if s.eitherDay {
		return s.months[date.Month()] && (day || weekday)
	}
	return s.months[date.Month()] && day && weekday
}

// first returns when a clock first shows a time, or the end of the gap if it skips that.
func first(date time.Time, hour, minute int, zone *time.Location) time.Time {
	wall := time.Date(date.Year(), date.Month(), date.Day(), hour, minute, 0, 0, time.UTC)
	at := time.Date(date.Year(), date.Month(), date.Day(), hour, minute, 0, 0, zone)
	// The offset just before a change is the one that a time has when it is shown first, or would have had.
	_, before := at.Add(-24 * time.Hour).Zone()
	early := wall.Add(-time.Duration(before) * time.Second).In(zone)
	if early.Hour() == hour && early.Minute() == minute {
		return early
	}
	if at.Hour() == hour && at.Minute() == minute {
		return at
	}
	gap, _ := early.ZoneBounds()
	return gap
}
