package backups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	// The panel image has no zoneinfo; without it every zone but UTC would be refused.
	_ "time/tzdata"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/cronexpr"
	"github.com/evumi/berth/internal/panel/store"
)

// Schedule frequencies (docs/API.md "Backups").
const (
	FreqHourly  = "hourly"
	FreqDaily   = "daily"
	FreqWeekly  = "weekly"
	FreqMonthly = "monthly"
	FreqCron    = "cron"
)

// LastDay as Schedule.MonthDay runs on the last day of every month.
const LastDay = -1

// Retention units.
const (
	UnitDays   = "days"
	UnitWeeks  = "weeks"
	UnitMonths = "months"
)

// DefaultScheduleHour is the hour of a schedule that was never set (legacy default).
const DefaultScheduleHour = 3

// hourSteps divide a day evenly, so "every N hours" never drifts across midnight.
var hourSteps = []int{1, 2, 3, 4, 6, 8, 12}

// Schedule is a database service's backup schedule: the stored spec and the API shape. Only
// the fields of the chosen frequency are kept (Normalize clears the others).
type Schedule struct {
	Enabled    bool   `json:"enabled"`
	Frequency  string `json:"frequency"`
	EveryHours int    `json:"every_hours,omitempty"` // hourly: 1, 2, 3, 4, 6, 8 or 12
	Hour       int    `json:"hour"`                  // daily, weekly, monthly
	Minute     int    `json:"minute"`                // all but cron
	Weekdays   []int  `json:"weekdays,omitempty"`    // weekly: 0 (Sunday) - 6
	MonthDay   int    `json:"month_day,omitempty"`   // monthly: 1-28 or -1 (last day)
	Cron       string `json:"cron,omitempty"`        // cron: 5 fields, at most once an hour
	Timezone   string `json:"timezone"`              // IANA zone the times are in
	// Retention, when set, replaces the backup target's retention_days for this database.
	Retention Retention `json:"retention"`
}

// Retention keeps the newest KeepLast backups, or backups younger than KeepFor Units. Zero
// values mean the backup target's retention_days.
type Retention struct {
	KeepLast int    `json:"keep_last,omitempty"`
	KeepFor  int    `json:"keep_for,omitempty"`
	Unit     string `json:"unit,omitempty"`
}

// Legacy is the schedule of a row stored before schedules had a spec: daily at hour:00 UTC,
// hour -1 disabled.
func Legacy(hour int) Schedule {
	s := Schedule{Enabled: hour >= 0, Frequency: FreqDaily, Hour: hour, Timezone: "UTC"}
	if hour < 0 || hour > 23 {
		s.Hour = DefaultScheduleHour
	}
	return s
}

// Decode reads a stored schedule row. An empty or unreadable spec falls back to the legacy
// daily hour, so every row ever written keeps running. The hour column decides enabled.
// A spec that no longer validates (say a zone dropped from tzdata) is logged, since the
// fallback silently changes when backups run.
func Decode(hour int, spec string) Schedule {
	if strings.TrimSpace(spec) == "" {
		return Legacy(hour)
	}
	var s Schedule
	if err := json.Unmarshal([]byte(spec), &s); err != nil {
		slog.Warn("backup schedule spec unreadable; using legacy daily hour", "hour", hour, "err", err)
		return Legacy(hour)
	}
	s.Enabled = true
	n, err := Normalize(s)
	if err != nil {
		slog.Warn("backup schedule spec invalid; using legacy daily hour",
			"frequency", s.Frequency, "timezone", s.Timezone, "hour", hour, "err", err)
		return Legacy(hour)
	}
	n.Enabled = hour >= 0
	return n
}

// WithLegacyHour applies the legacy {hour} request to a stored schedule without losing its
// zone, retention or frequency: -1 pauses it; 0-23 turns it on at that hour (in the
// schedule's zone; legacy rows are UTC). Hourly and cron schedules have no single hour, so
// they become daily at hour:00.
func WithLegacyHour(cur Schedule, hour int) Schedule {
	if hour < 0 {
		cur.Enabled = false
		return cur
	}
	cur.Enabled = true
	if cur.Frequency == FreqHourly || cur.Frequency == FreqCron || cur.Frequency == "" {
		cur.Frequency, cur.Minute, cur.EveryHours, cur.Cron = FreqDaily, 0, 0, ""
	}
	cur.Hour = hour
	return cur
}

// Encode is the stored form: the hour column (-1 disabled) and the spec.
func Encode(s Schedule) (int, string) {
	b, _ := json.Marshal(s)
	if !s.Enabled {
		return -1, string(b)
	}
	return s.Hour, string(b)
}

var timezoneRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+){0,2}$`)

// LoadTimezone validates an IANA zone name ("" is UTC).
func LoadTimezone(tz string) (*time.Location, error) {
	if tz == "" || tz == "UTC" {
		return time.UTC, nil
	}
	if len(tz) > 64 || tz == "Local" || !timezoneRE.MatchString(tz) {
		return nil, fmt.Errorf("unknown timezone %q", tz)
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("unknown timezone %q", tz)
	}
	return loc, nil
}

// DefaultTimezone is the panel host's zone ($TZ when it names a valid zone), else UTC. New
// schedules start in it and the UI shows it.
func DefaultTimezone() string {
	if tz := os.Getenv("TZ"); tz != "" {
		if _, err := LoadTimezone(tz); err == nil {
			return tz
		}
	}
	return "UTC"
}

func bad(field, msg string) error { return &InputError{Field: "schedule." + field, Msg: msg} }

// Normalize validates a schedule and drops the fields its frequency does not use. Errors
// are *InputError with the offending field.
func Normalize(in Schedule) (Schedule, error) {
	out := Schedule{Enabled: in.Enabled, Frequency: strings.ToLower(strings.TrimSpace(in.Frequency)), Timezone: strings.TrimSpace(in.Timezone)}
	if out.Timezone == "" {
		out.Timezone = DefaultTimezone()
	}
	if _, err := LoadTimezone(out.Timezone); err != nil {
		return Schedule{}, bad("timezone", "timezone must be an IANA zone such as UTC or Asia/Shanghai")
	}
	minute := func() error {
		if in.Minute < 0 || in.Minute > 59 {
			return bad("minute", "minute must be 0-59")
		}
		out.Minute = in.Minute
		return nil
	}
	hour := func() error {
		if in.Hour < 0 || in.Hour > 23 {
			return bad("hour", "hour must be 0-23")
		}
		out.Hour = in.Hour
		return minute()
	}
	switch out.Frequency {
	case FreqHourly:
		if !slices.Contains(hourSteps, in.EveryHours) {
			return Schedule{}, bad("every_hours", "every_hours must be 1, 2, 3, 4, 6, 8 or 12")
		}
		out.EveryHours = in.EveryHours
		if err := minute(); err != nil {
			return Schedule{}, err
		}
	case FreqDaily:
		if err := hour(); err != nil {
			return Schedule{}, err
		}
	case FreqWeekly:
		if len(in.Weekdays) == 0 || len(in.Weekdays) > 7 {
			return Schedule{}, bad("weekdays", "pick at least one day of the week")
		}
		for _, d := range in.Weekdays {
			if d < 0 || d > 6 {
				return Schedule{}, bad("weekdays", "days of the week are 0 (Sunday) to 6 (Saturday)")
			}
			if !slices.Contains(out.Weekdays, d) {
				out.Weekdays = append(out.Weekdays, d)
			}
		}
		slices.Sort(out.Weekdays)
		if err := hour(); err != nil {
			return Schedule{}, err
		}
	case FreqMonthly:
		if in.MonthDay != LastDay && (in.MonthDay < 1 || in.MonthDay > 28) {
			return Schedule{}, bad("month_day", "month_day must be 1-28, or -1 for the last day of the month")
		}
		out.MonthDay = in.MonthDay
		if err := hour(); err != nil {
			return Schedule{}, err
		}
	case FreqCron:
		out.Cron = strings.Join(strings.Fields(in.Cron), " ")
		expr, err := cronexpr.Parse(out.Cron)
		if err != nil {
			return Schedule{}, bad("cron", err.Error())
		}
		if !hourlyAtMost(expr) {
			return Schedule{}, bad("cron", "a custom schedule may run at most once an hour")
		}
	default:
		return Schedule{}, bad("frequency", "frequency must be hourly, daily, weekly, monthly or cron")
	}
	r := in.Retention
	switch {
	case r.KeepLast != 0 && r.KeepFor != 0:
		return Schedule{}, bad("retention", "set keep_last or keep_for, not both")
	case r.KeepLast < 0 || r.KeepLast > 1000:
		return Schedule{}, bad("retention.keep_last", "keep_last must be 1-1000")
	case r.KeepLast > 0:
		out.Retention = Retention{KeepLast: r.KeepLast}
	case r.KeepFor != 0:
		limit := map[string]int{UnitDays: 3650, UnitWeeks: 520, UnitMonths: 120}[r.Unit]
		if limit == 0 {
			return Schedule{}, bad("retention.unit", "unit must be days, weeks or months")
		}
		if r.KeepFor < 1 || r.KeepFor > limit {
			return Schedule{}, bad("retention.keep_for", fmt.Sprintf("keep_for must be 1-%d %s", limit, r.Unit))
		}
		out.Retention = Retention{KeepFor: r.KeepFor, Unit: r.Unit}
	}
	return out, nil
}

// hourlyAtMost reports whether consecutive runs over the next weeks are an hour or more
// apart: a backup takes minutes and only one runs per database at a time.
func hourlyAtMost(e cronexpr.Schedule) bool {
	t := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	prev := e.Next(t)
	for range 24 * 35 {
		next := e.Next(prev)
		if next.IsZero() {
			return true
		}
		if next.Sub(prev) < time.Hour {
			return false
		}
		prev = next
	}
	return true
}

// Plan is a compiled schedule.
type Plan struct {
	expr    cronexpr.Schedule
	lastDay bool
	loc     *time.Location
}

// Compile turns a normalized schedule into a plan. Every frequency is a cron expression over
// the zone's wall clock; "last day of the month" is days 28-31 filtered to the last one.
func Compile(s Schedule) (*Plan, error) {
	loc, err := LoadTimezone(s.Timezone)
	if err != nil {
		return nil, err
	}
	var expr string
	lastDay := false
	switch s.Frequency {
	case FreqHourly:
		h := "*"
		if s.EveryHours > 1 {
			h = "*/" + strconv.Itoa(s.EveryHours)
		}
		expr = fmt.Sprintf("%d %s * * *", s.Minute, h)
	case FreqDaily:
		expr = fmt.Sprintf("%d %d * * *", s.Minute, s.Hour)
	case FreqWeekly:
		days := make([]string, len(s.Weekdays))
		for i, d := range s.Weekdays {
			days[i] = strconv.Itoa(d)
		}
		expr = fmt.Sprintf("%d %d * * %s", s.Minute, s.Hour, strings.Join(days, ","))
	case FreqMonthly:
		day := strconv.Itoa(s.MonthDay)
		if s.MonthDay == LastDay {
			day, lastDay = "28-31", true
		}
		expr = fmt.Sprintf("%d %d %s * *", s.Minute, s.Hour, day)
	case FreqCron:
		expr = s.Cron
	default:
		return nil, fmt.Errorf("frequency %q", s.Frequency)
	}
	e, err := cronexpr.Parse(expr)
	if err != nil {
		return nil, err
	}
	return &Plan{expr: e, lastDay: lastDay, loc: loc}, nil
}

// wall is t's wall clock in the plan's zone, labeled UTC (cronexpr works on UTC fields).
func (p *Plan) wall(t time.Time) time.Time {
	l := t.In(p.loc)
	return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), l.Nanosecond(), time.UTC)
}

// instant maps a wall-clock slot back to real time. A slot in a DST gap (02:30 on a
// spring-forward night) runs when the gap ends; an ambiguous one (fall back) runs at the
// first of the two instants. time.Date leaves both cases unspecified (it resolves them
// differently east and west of UTC), so the offsets around the slot are tried explicitly.
func (p *Plan) instant(w time.Time) time.Time {
	guess := time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), 0, 0, time.UTC)
	// Offsets in force well before and well after the slot; zones never change twice in 3 days.
	_, before := guess.Add(-36 * time.Hour).In(p.loc).Zone()
	_, after := guess.Add(36 * time.Hour).In(p.loc).Zone()
	var best time.Time
	for _, off := range []int{before, after} {
		at := guess.Add(-time.Duration(off) * time.Second)
		if p.wall(at).Equal(guess) && (best.IsZero() || at.Before(best)) {
			best = at
		}
	}
	if !best.IsZero() {
		return best.In(p.loc)
	}
	// A gap: with the old offset the slot lands just past the change, whose start is the
	// gap's end.
	at := guess.Add(-time.Duration(before) * time.Second)
	if start, _ := at.In(p.loc).ZoneBounds(); !start.IsZero() && start.After(at.Add(-36*time.Hour)) {
		return start.In(p.loc)
	}
	return at.In(p.loc)
}

// Next is the first run strictly after t, or the zero time when there is none.
func (p *Plan) Next(t time.Time) time.Time {
	w := p.wall(t)
	for range 10000 {
		w = p.expr.Next(w)
		if w.IsZero() {
			return time.Time{}
		}
		if p.lastDay && w.AddDate(0, 0, 1).Month() == w.Month() {
			continue
		}
		if at := p.instant(w); at.After(t) {
			return at
		}
	}
	return time.Time{}
}

// NextN returns up to n runs after t.
func (p *Plan) NextN(t time.Time, n int) []time.Time {
	out := make([]time.Time, 0, n)
	for len(out) < n {
		t = p.Next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out
}

// Due is the latest run at or before now since the start of now's day in the plan's zone
// (zero when none). A run missed while the panel was down is caught up later that day, as
// daily schedules always were.
func (p *Plan) Due(now time.Time) time.Time {
	l := now.In(p.loc)
	day := time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, p.loc)
	var last time.Time
	for t := p.Next(day.Add(-time.Second)); !t.IsZero() && !t.After(now); t = p.Next(t) {
		last = t
	}
	return last
}

// Cutoff is the age limit of the retention at now (zero for keep_last or unset).
func (r Retention) Cutoff(now time.Time) time.Time {
	switch {
	case r.KeepFor <= 0:
		return time.Time{}
	case r.Unit == UnitWeeks:
		return now.AddDate(0, 0, -7*r.KeepFor)
	case r.Unit == UnitMonths:
		// Clamped, so a month before March 31 is February 28, not March 3.
		first := time.Date(now.Year(), now.Month()-time.Month(r.KeepFor), 1, now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
		last := first.AddDate(0, 1, -1).Day()
		return first.AddDate(0, 0, min(now.Day(), last)-1)
	}
	return now.AddDate(0, 0, -r.KeepFor)
}

// PreviewRuns is how many next runs a ScheduleView lists.
const PreviewRuns = 5

// ScheduleView is the API shape of a schedule: the schedule, its next runs (RFC 3339 with the
// zone's offset) and the panel's default timezone the UI preselects.
type ScheduleView struct {
	Schedule
	NextRuns        []time.Time `json:"next_runs"`
	DefaultTimezone string      `json:"default_timezone"`
}

// ViewSchedule renders s at now. A disabled schedule has no next runs.
func ViewSchedule(s Schedule, now time.Time) ScheduleView {
	v := ScheduleView{Schedule: s, NextRuns: []time.Time{}, DefaultTimezone: DefaultTimezone()}
	if v.Weekdays == nil && s.Frequency == FreqWeekly {
		v.Weekdays = []int{}
	}
	if !s.Enabled {
		return v
	}
	if p, err := Compile(s); err == nil {
		loc, _ := LoadTimezone(s.Timezone)
		for _, t := range p.NextN(now, PreviewRuns) {
			v.NextRuns = append(v.NextRuns, t.In(loc))
		}
	}
	return v
}

// ScheduleStore is the slice of store.OrgStore schedules use.
type ScheduleStore interface {
	BackupScheduleOf(ctx context.Context, serviceID string) (*store.BackupSchedule, error)
	PutBackupSchedule(ctx context.Context, serviceID string, hour int, spec string) error
}

// LoadSchedule returns a service's schedule; a service without a row is off (daily 03:00 UTC
// when turned on, as before).
func LoadSchedule(ctx context.Context, os ScheduleStore, serviceID string) (Schedule, error) {
	sc, err := os.BackupScheduleOf(ctx, serviceID)
	if errors.Is(err, core.ErrNotFound) {
		return Legacy(-1), nil
	}
	if err != nil {
		return Schedule{}, err
	}
	return Decode(sc.Hour, sc.Spec), nil
}

// SaveSchedule validates and stores a schedule and returns the normalized one.
func SaveSchedule(ctx context.Context, os ScheduleStore, serviceID string, in Schedule) (Schedule, error) {
	s, err := Normalize(in)
	if err != nil {
		return Schedule{}, err
	}
	hour, spec := Encode(s)
	if err := os.PutBackupSchedule(ctx, serviceID, hour, spec); err != nil {
		return Schedule{}, err
	}
	return s, nil
}
