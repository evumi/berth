// Package cronexpr parses 5-field cron schedules (minute hour day-of-month month day-of-week)
// and computes their next times in UTC. It is shared by the panel (scheduler, API validation)
// and the agent (early berth.json validation), so it has no dependencies.
//
// Syntax: `*`, lists `a,b`, ranges `a-b`, steps `*/n`, `a-b/n` and `a/n`; month names JAN-DEC
// and day names SUN-SAT (case-insensitive); day-of-week 0-7 with 0 and 7 both Sunday; and the
// macros @yearly (@annually), @monthly, @weekly, @daily (@midnight) and @hourly. As in Vixie
// cron, when both day-of-month and day-of-week are restricted a day matching either runs.
// There are no seconds: the smallest interval is one minute.
package cronexpr

import (
	"errors"
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed expression. The zero value never runs.
type Schedule struct {
	minute, hour, dom, month, dow uint64
	domStar, dowStar              bool
}

type field struct {
	name     string
	min, max int
	names    map[string]int
}

var (
	fMinute = field{name: "minute", min: 0, max: 59}
	fHour   = field{name: "hour", min: 0, max: 23}
	fDom    = field{name: "day of month", min: 1, max: 31}
	fMonth  = field{name: "month", min: 1, max: 12, names: map[string]int{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}}
	fDow = field{name: "day of week", min: 0, max: 7, names: map[string]int{
		"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}}
)

var macros = map[string]string{
	"@yearly":   "0 0 1 1 *",
	"@annually": "0 0 1 1 *",
	"@monthly":  "0 0 1 * *",
	"@weekly":   "0 0 * * 0",
	"@daily":    "0 0 * * *",
	"@midnight": "0 0 * * *",
	"@hourly":   "0 * * * *",
}

// MaxLen bounds an expression (it is stored and shown).
const MaxLen = 200

// Parse parses expr. Errors are safe to show to users.
func Parse(expr string) (Schedule, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return Schedule{}, errors.New("the schedule is empty")
	}
	if len(expr) > MaxLen {
		return Schedule{}, fmt.Errorf("the schedule is longer than %d characters", MaxLen)
	}
	if strings.HasPrefix(expr, "@") {
		m, ok := macros[strings.ToLower(expr)]
		if !ok {
			return Schedule{}, fmt.Errorf("unknown schedule %q (use 5 fields, or @hourly, @daily, @weekly, @monthly, @yearly)", expr)
		}
		expr = m
	}
	f := strings.Fields(expr)
	if len(f) != 5 {
		return Schedule{}, fmt.Errorf("a schedule has 5 fields (minute hour day-of-month month day-of-week), not %d", len(f))
	}
	var s Schedule
	var err error
	if s.minute, err = parseField(f[0], fMinute); err != nil {
		return Schedule{}, err
	}
	if s.hour, err = parseField(f[1], fHour); err != nil {
		return Schedule{}, err
	}
	if s.dom, err = parseField(f[2], fDom); err != nil {
		return Schedule{}, err
	}
	if s.month, err = parseField(f[3], fMonth); err != nil {
		return Schedule{}, err
	}
	if s.dow, err = parseField(f[4], fDow); err != nil {
		return Schedule{}, err
	}
	if s.dow&(1<<7) != 0 { // 7 is Sunday too
		s.dow |= 1
		s.dow &^= 1 << 7
	}
	s.domStar = isStar(f[2])
	s.dowStar = isStar(f[4])
	if s.Next(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
		return Schedule{}, errors.New("the schedule never runs (no such date)")
	}
	return s, nil
}

func isStar(f string) bool { return f == "*" || f == "?" }

func parseField(s string, f field) (uint64, error) {
	var bitsSet uint64
	for _, part := range strings.Split(s, ",") {
		if part == "" {
			return 0, fmt.Errorf("%s: empty list item in %q", f.name, s)
		}
		rng, stepStr, hasStep := strings.Cut(part, "/")
		lo, hi := f.min, f.max
		if f.name == fDow.name {
			hi = 6 // "*" means every day once; 7 is only an alias
		}
		switch {
		case rng == "*" || rng == "?":
		default:
			a, b, isRange := strings.Cut(rng, "-")
			var err error
			if lo, err = value(a, f); err != nil {
				return 0, err
			}
			hi = lo
			if isRange {
				if hi, err = value(b, f); err != nil {
					return 0, err
				}
				if hi < lo {
					return 0, fmt.Errorf("%s: range %q goes backwards", f.name, rng)
				}
			} else if hasStep {
				hi = f.max // a/n: from a to the end
				if f.name == fDow.name {
					hi = 6
				}
			}
		}
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n <= 0 || n > f.max+1 {
				return 0, fmt.Errorf("%s: invalid step %q", f.name, stepStr)
			}
			step = n
		}
		for v := lo; v <= hi; v += step {
			bitsSet |= 1 << uint(v)
		}
	}
	return bitsSet, nil
}

func value(s string, f field) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("%s: missing value", f.name)
	}
	if f.names != nil {
		if v, ok := f.names[strings.ToLower(s)]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a number", f.name, s)
	}
	if v < f.min || v > f.max {
		return 0, fmt.Errorf("%s: %d is outside %d-%d", f.name, v, f.min, f.max)
	}
	return v, nil
}

func has(set uint64, v int) bool { return set&(1<<uint(v)) != 0 }

func (s Schedule) dayMatches(t time.Time) bool {
	d, w := has(s.dom, t.Day()), has(s.dow, int(t.Weekday()))
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return w
	case s.dowStar:
		return d
	}
	return d || w
}

// horizon bounds the search; a valid schedule always runs within it (Feb 29 recurs within 8
// years, a weekday-and-date combination within 28).
const horizon = 30

// Next returns the first time strictly after t (truncated to the minute, UTC) the schedule
// runs, or the zero time when it never does.
func (s Schedule) Next(t time.Time) time.Time {
	if s.minute == 0 || s.hour == 0 || s.month == 0 || (s.dom == 0 && s.dow == 0) {
		return time.Time{}
	}
	t = t.UTC().Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(horizon, 0, 0)
	for t.Before(limit) {
		if !has(s.month, int(t.Month())) {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !s.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !has(s.hour, t.Hour()) {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, time.UTC)
			continue
		}
		if !has(s.minute, t.Minute()) {
			// jump straight to the next matching minute in this hour, if any
			rest := s.minute >> uint(t.Minute())
			if rest == 0 {
				t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, time.UTC)
				continue
			}
			t = t.Add(time.Duration(bits.TrailingZeros64(rest)) * time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

// NextN returns up to n next times after t.
func (s Schedule) NextN(t time.Time, n int) []time.Time {
	out := make([]time.Time, 0, n)
	for len(out) < n {
		t = s.Next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out
}

// Prev returns the latest time at or before t (truncated to the minute) the schedule ran
// within the last `within`, or the zero time. The scheduler uses it to find a slot missed
// while the panel was down.
func (s Schedule) Prev(t time.Time, within time.Duration) time.Time {
	t = t.UTC().Truncate(time.Minute)
	from := t.Add(-within)
	var last time.Time
	for x := s.Next(from.Add(-time.Minute)); !x.IsZero() && !x.After(t); x = s.Next(x) {
		last = x
	}
	return last
}
