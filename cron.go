package ghemu

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cronSpec is a five-field cron schedule (minute hour day-of-month month
// day-of-week), in UTC as GitHub runs them: numbers, *, ranges, lists and
// steps.
type cronSpec struct {
	src                        string
	min, hour, dom, month, dow []bool
	domStar, dowStar           bool
}

func parseCron(s string) (*cronSpec, error) {
	f := strings.Fields(s)
	if len(f) != 5 {
		return nil, fmt.Errorf("cron %q: want 5 fields", s)
	}
	c := &cronSpec{src: s, domStar: f[2] == "*", dowStar: f[4] == "*"}
	var err error
	for i, x := range []struct {
		dst    *[]bool
		lo, hi int
	}{{&c.min, 0, 59}, {&c.hour, 0, 23}, {&c.dom, 1, 31}, {&c.month, 1, 12}, {&c.dow, 0, 7}} {
		if *x.dst, err = cronField(f[i], x.lo, x.hi); err != nil {
			return nil, fmt.Errorf("cron %q: %w", s, err)
		}
	}
	if c.dow[7] {
		c.dow[0] = true
	}
	return c, nil
}

func cronField(s string, lo, hi int) ([]bool, error) {
	set := make([]bool, hi+1)
	for _, part := range strings.Split(s, ",") {
		rng, stepS, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepS)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("bad step %q", part)
			}
			step = n
		}
		a, b := lo, hi
		if rng != "*" {
			as, bs, isRange := strings.Cut(rng, "-")
			var err error
			if a, err = strconv.Atoi(as); err != nil {
				return nil, fmt.Errorf("bad field %q", part)
			}
			b = a
			if isRange {
				if b, err = strconv.Atoi(bs); err != nil {
					return nil, fmt.Errorf("bad field %q", part)
				}
			} else if hasStep {
				b = hi
			}
		}
		if a < lo || b > hi || a > b {
			return nil, fmt.Errorf("field %q out of range", part)
		}
		for i := a; i <= b; i += step {
			set[i] = true
		}
	}
	return set, nil
}

// next returns the first minute after t that the schedule matches.
func (c *cronSpec) next(t time.Time) time.Time {
	t = t.UTC().Truncate(time.Minute).Add(time.Minute)
	for limit := t.AddDate(5, 0, 0); t.Before(limit); {
		if !c.month[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		dom, dow := c.dom[t.Day()], c.dow[int(t.Weekday())]
		dayOK := dom && dow
		if !c.domStar && !c.dowStar {
			dayOK = dom || dow
		}
		if !dayOK {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !c.hour[t.Hour()] {
			t = t.Truncate(time.Hour).Add(time.Hour)
			continue
		}
		if !c.min[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}
