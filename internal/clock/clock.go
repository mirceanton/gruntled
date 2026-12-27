// Package clock tells how long ago something was, even if the system's clock is changed in between.
//
// There is one rule for all times: when something is noticed, its age is worked out once, and from then on only time that
// really passes adds to it. Something that is dated in the future when it is noticed has just happened. Its age can be worked
// out again once the clock has got there, see Settle.
package clock

import "time"

// Clock returns the time that the system says it is, and how long this process has been running. Only the first can be
// changed by someone.
type Clock func() (now time.Time, running time.Duration)

// System returns the real clock.
func System() Clock {
	started := time.Now()
	return func() (time.Time, time.Duration) {
		now := time.Now()
		return now.Round(0), now.Sub(started)
	}
}

// Moment is when something happened. The zero value means never.
type Moment struct {
	// written is the time that was noted for it.
	written time.Time
	// at is when it was in the time that the process has been running. It is negative if it was before that.
	at    time.Duration
	known bool
	// future is true if it was dated in the future when it was noticed.
	future bool
}

// Written returns the time that was noted, which can be wrong.
func (m Moment) Written() time.Time { return m.written }

// Known is false if it never happened.
func (m Moment) Known() bool { return m.known }

// sameTime is how close two moments must be to count as one. Times are noted in whole seconds, and working out the ages of
// two equal ones gives slightly different results.
const sameTime = time.Second / 2

// After reports whether a moment came after another one, whatever was noted for them. If they are at the same time, neither did.
func (m Moment) After(other Moment) bool {
	return m.known && (!other.known || m.at-other.at > sameTime)
}

// Now returns what the system says.
func (c Clock) Now() time.Time {
	now, _ := c()
	return now
}

// Notice returns the moment for a time that was noted somewhere.
func (c Clock) Notice(written time.Time) Moment {
	now, running := c()
	return Moment{written, running - max(0, now.Sub(written)), true, written.After(now)}
}

// Settle works out the age of a moment again if it was in the future and isn't any more, because the clock may have been
// behind when it was noticed. It is never less than the time that has passed since then.
func (c Clock) Settle(m Moment) Moment {
	now, running := c()
	if m.future && !m.written.After(now) {
		m.at, m.future = min(m.at, running-now.Sub(m.written)), false
	}
	return m
}

// Age returns how long ago a moment was.
func (c Clock) Age(m Moment) time.Duration {
	_, running := c()
	return running - m.at
}

// Time returns a moment as the system's clock would have it now, or no time if it never happened.
func (c Clock) Time(m Moment) time.Time {
	if !m.known {
		return time.Time{}
	}
	now, running := c()
	adjusted := now.Add(m.at - running)
	// Clocks are adjusted by tiny steps all the time, and the time of an event shouldn't move with them.
	if adjusted.Sub(m.written).Abs() < time.Second {
		return m.written
	}
	return adjusted
}
