package clock

import (
	"testing"
	"time"
)

var noon = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

func TestAgeWhenTheClockIsChanged(t *testing.T) {
	for _, change := range []time.Duration{0, -24 * time.Hour, -time.Hour, -time.Minute, time.Minute, 24 * time.Hour} {
		now, running := noon, time.Minute
		c := Clock(func() (time.Time, time.Duration) { return now, running })
		before, recent := c.Notice(noon.Add(-time.Hour)), c.Notice(noon)
		now = now.Add(change)
		// The age has to be right at any time after the change, not only soon or late.
		for passed := time.Duration(0); passed < 48*time.Hour; passed += 10 * time.Minute {
			if age := c.Age(recent); age != passed {
				t.Fatalf("changed by %v: the age is %v, want %v", change, age, passed)
			}
			for moment, want := range map[Moment]time.Duration{recent: passed, before: passed + time.Hour} {
				if age := now.Sub(c.Time(moment)); age != want {
					t.Fatalf("changed by %v: the time says %v ago, want %v", change, age, want)
				}
			}
			now, running = now.Add(10*time.Minute), running+10*time.Minute
		}
	}
}

func TestFutureIsNow(t *testing.T) {
	now, running := noon, time.Minute
	c := Clock(func() (time.Time, time.Duration) { return now, running })
	future := c.Notice(noon.Add(24 * time.Hour))
	now, running = now.Add(time.Hour), running+time.Hour
	if age := c.Age(future); age != time.Hour || !c.Time(future).Equal(noon) {
		t.Errorf("got %v and %v", age, c.Time(future))
	}
}

func TestTinyStepsAndNever(t *testing.T) {
	now, running := noon, time.Minute
	c := Clock(func() (time.Time, time.Duration) { return now, running })
	moment := c.Notice(noon)
	now, running = now.Add(time.Hour+300*time.Millisecond), running+time.Hour
	if at := c.Time(moment); !at.Equal(noon) {
		t.Errorf("the time moved to %v", at)
	}
	if at := c.Time(Moment{}); !at.IsZero() {
		t.Errorf("never is %v", at)
	}
}

func TestSettle(t *testing.T) {
	for name, test := range map[string]struct {
		written, corrected time.Duration
		want               time.Duration
	}{
		"clock is corrected":              {24 * time.Hour, 72 * time.Hour, 49 * time.Hour},
		"still in the future":             {24 * time.Hour, 2 * time.Hour, time.Hour},
		"clock gets there by itself":      {30 * time.Minute, 0, time.Hour},
		"not in the future, clock ahead":  {-time.Hour, 24 * time.Hour, 2 * time.Hour},
		"not in the future, clock behind": {-time.Hour, -24 * time.Hour, 2 * time.Hour},
	} {
		now, running := noon, time.Minute
		c := Clock(func() (time.Time, time.Duration) { return now, running })
		moment := c.Notice(noon.Add(test.written))
		now, running = now.Add(time.Hour+test.corrected), running+time.Hour
		moment = c.Settle(moment)
		if age := c.Age(moment); age != test.want {
			t.Errorf("%s: the age is %v, want %v", name, age, test.want)
		}
	}
}

func TestSameTime(t *testing.T) {
	running := time.Minute
	c := Clock(func() (time.Time, time.Duration) { running += 100; return noon, running })
	first, second, later := c.Notice(noon.Add(-time.Hour)), c.Notice(noon.Add(-time.Hour)), c.Notice(noon.Add(-time.Hour+time.Second))
	if first.After(second) || second.After(first) {
		t.Error("two moments in the same second differ")
	}
	if !later.After(second) || second.After(later) {
		t.Error("a second makes no difference")
	}
}
