package backups

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestNormalize(t *testing.T) {
	t.Setenv("TZ", "")
	cases := []struct {
		name  string
		in    Schedule
		want  Schedule
		field string // non-empty: expected error field
	}{
		{"hourly drops unrelated fields",
			Schedule{Enabled: true, Frequency: "Hourly", EveryHours: 6, Minute: 15, Hour: 9, Weekdays: []int{1}, MonthDay: 3, Cron: "x"},
			Schedule{Enabled: true, Frequency: FreqHourly, EveryHours: 6, Minute: 15, Timezone: "UTC"}, ""},
		{"hourly step must divide the day", Schedule{Frequency: FreqHourly, EveryHours: 5}, Schedule{}, "schedule.every_hours"},
		{"hourly step zero", Schedule{Frequency: FreqHourly}, Schedule{}, "schedule.every_hours"},
		{"daily", Schedule{Frequency: FreqDaily, Hour: 23, Minute: 59, Timezone: "Asia/Shanghai"},
			Schedule{Frequency: FreqDaily, Hour: 23, Minute: 59, Timezone: "Asia/Shanghai"}, ""},
		{"daily hour out of range", Schedule{Frequency: FreqDaily, Hour: 24}, Schedule{}, "schedule.hour"},
		{"daily minute out of range", Schedule{Frequency: FreqDaily, Minute: 60}, Schedule{}, "schedule.minute"},
		{"weekly sorts and dedupes", Schedule{Frequency: FreqWeekly, Weekdays: []int{5, 1, 5}, Hour: 3},
			Schedule{Frequency: FreqWeekly, Weekdays: []int{1, 5}, Hour: 3, Timezone: "UTC"}, ""},
		{"weekly needs a day", Schedule{Frequency: FreqWeekly, Hour: 3}, Schedule{}, "schedule.weekdays"},
		{"weekly day 7", Schedule{Frequency: FreqWeekly, Weekdays: []int{7}}, Schedule{}, "schedule.weekdays"},
		{"monthly last day", Schedule{Frequency: FreqMonthly, MonthDay: LastDay, Hour: 2},
			Schedule{Frequency: FreqMonthly, MonthDay: LastDay, Hour: 2, Timezone: "UTC"}, ""},
		{"monthly day 29 refused", Schedule{Frequency: FreqMonthly, MonthDay: 29}, Schedule{}, "schedule.month_day"},
		{"monthly day 0 refused", Schedule{Frequency: FreqMonthly}, Schedule{}, "schedule.month_day"},
		{"cron", Schedule{Frequency: FreqCron, Cron: "  30  2 * * 1-5 ", Hour: 7, Minute: 9},
			Schedule{Frequency: FreqCron, Cron: "30 2 * * 1-5", Timezone: "UTC"}, ""},
		{"cron macro", Schedule{Frequency: FreqCron, Cron: "@weekly"}, Schedule{Frequency: FreqCron, Cron: "@weekly", Timezone: "UTC"}, ""},
		{"cron invalid", Schedule{Frequency: FreqCron, Cron: "61 * * * *"}, Schedule{}, "schedule.cron"},
		{"cron too frequent", Schedule{Frequency: FreqCron, Cron: "*/30 * * * *"}, Schedule{}, "schedule.cron"},
		{"cron every minute of one hour", Schedule{Frequency: FreqCron, Cron: "* 3 * * *"}, Schedule{}, "schedule.cron"},
		{"cron never runs", Schedule{Frequency: FreqCron, Cron: "0 0 31 2 *"}, Schedule{}, "schedule.cron"},
		{"unknown frequency", Schedule{Frequency: "yearly"}, Schedule{}, "schedule.frequency"},
		{"bad timezone", Schedule{Frequency: FreqDaily, Timezone: "Mars/Olympus"}, Schedule{}, "schedule.timezone"},
		{"Local refused", Schedule{Frequency: FreqDaily, Timezone: "Local"}, Schedule{}, "schedule.timezone"},
		{"path-like timezone refused", Schedule{Frequency: FreqDaily, Timezone: "../../etc/passwd"}, Schedule{}, "schedule.timezone"},
		{"keep last", Schedule{Frequency: FreqDaily, Retention: Retention{KeepLast: 7, Unit: UnitDays}},
			Schedule{Frequency: FreqDaily, Timezone: "UTC", Retention: Retention{KeepLast: 7}}, ""},
		{"keep for weeks", Schedule{Frequency: FreqDaily, Retention: Retention{KeepFor: 4, Unit: UnitWeeks}},
			Schedule{Frequency: FreqDaily, Timezone: "UTC", Retention: Retention{KeepFor: 4, Unit: UnitWeeks}}, ""},
		{"keep both", Schedule{Frequency: FreqDaily, Retention: Retention{KeepLast: 1, KeepFor: 1, Unit: UnitDays}}, Schedule{}, "schedule.retention"},
		{"keep for without unit", Schedule{Frequency: FreqDaily, Retention: Retention{KeepFor: 3}}, Schedule{}, "schedule.retention.unit"},
		{"keep for too long", Schedule{Frequency: FreqDaily, Retention: Retention{KeepFor: 121, Unit: UnitMonths}}, Schedule{}, "schedule.retention.keep_for"},
		{"keep last too many", Schedule{Frequency: FreqDaily, Retention: Retention{KeepLast: 1001}}, Schedule{}, "schedule.retention.keep_last"},
	}
	cases = append(cases, struct {
		name  string
		in    Schedule
		want  Schedule
		field string
	}{"empty timezone is the panel's", Schedule{Frequency: FreqDaily}, Schedule{Frequency: FreqDaily, Timezone: "Europe/Paris"}, ""})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.want.Timezone == "Europe/Paris" {
				t.Setenv("TZ", "Europe/Paris")
			}
			got, err := Normalize(c.in)
			if c.field != "" {
				var ie *InputError
				if !errors.As(err, &ie) || ie.Field != c.field {
					t.Fatalf("err = %v, want field %s", err, c.field)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestDecodeLegacy(t *testing.T) {
	cases := []struct {
		name string
		hour int
		spec string
		want Schedule
	}{
		{"legacy hour", 4, "", Schedule{Enabled: true, Frequency: FreqDaily, Hour: 4, Timezone: "UTC"}},
		{"legacy midnight", 0, "", Schedule{Enabled: true, Frequency: FreqDaily, Hour: 0, Timezone: "UTC"}},
		{"legacy disabled", -1, "", Schedule{Frequency: FreqDaily, Hour: DefaultScheduleHour, Timezone: "UTC"}},
		{"garbage spec falls back", 5, "{not json", Schedule{Enabled: true, Frequency: FreqDaily, Hour: 5, Timezone: "UTC"}},
		{"invalid spec falls back", 5, `{"frequency":"weekly"}`, Schedule{Enabled: true, Frequency: FreqDaily, Hour: 5, Timezone: "UTC"}},
		{"spec", 3, `{"enabled":false,"frequency":"weekly","weekdays":[1],"hour":3,"minute":0,"timezone":"Asia/Shanghai","extra":1}`,
			Schedule{Enabled: true, Frequency: FreqWeekly, Weekdays: []int{1}, Hour: 3, Timezone: "Asia/Shanghai"}},
		{"disabled spec keeps its settings", -1, `{"frequency":"monthly","month_day":-1,"hour":2,"timezone":"UTC","retention":{"keep_last":3}}`,
			Schedule{Frequency: FreqMonthly, MonthDay: LastDay, Hour: 2, Timezone: "UTC", Retention: Retention{KeepLast: 3}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Decode(c.hour, c.spec); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	for _, s := range []Schedule{
		{Enabled: true, Frequency: FreqHourly, EveryHours: 2, Minute: 5, Timezone: "UTC"},
		{Enabled: false, Frequency: FreqWeekly, Weekdays: []int{0, 6}, Hour: 22, Timezone: "Europe/Berlin", Retention: Retention{KeepFor: 2, Unit: UnitMonths}},
		{Enabled: true, Frequency: FreqCron, Cron: "0 */6 * * *", Timezone: "America/New_York"},
	} {
		hour, spec := Encode(s)
		if (hour < 0) == s.Enabled || hour > 23 {
			t.Fatalf("hour %d for %+v", hour, s)
		}
		if got := Decode(hour, spec); !reflect.DeepEqual(got, s) {
			t.Fatalf("got %+v\nwant %+v", got, s)
		}
	}
}

func TestNextRuns(t *testing.T) {
	shanghai := mustLoc(t, "Asia/Shanghai")
	ny := mustLoc(t, "America/New_York")
	cases := []struct {
		name string
		s    Schedule
		from time.Time
		want []time.Time
	}{
		{"hourly every 6 at :15", Schedule{Frequency: FreqHourly, EveryHours: 6, Minute: 15, Timezone: "UTC"},
			time.Date(2026, 5, 1, 7, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2026, 5, 1, 12, 15, 0, 0, time.UTC), time.Date(2026, 5, 1, 18, 15, 0, 0, time.UTC), time.Date(2026, 5, 2, 0, 15, 0, 0, time.UTC)}},
		{"daily in Shanghai", Schedule{Frequency: FreqDaily, Hour: 3, Timezone: "Asia/Shanghai"},
			time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC), // 08:00 Shanghai
			[]time.Time{time.Date(2026, 5, 2, 3, 0, 0, 0, shanghai), time.Date(2026, 5, 3, 3, 0, 0, 0, shanghai)}},
		{"weekly Mon and Thu", Schedule{Frequency: FreqWeekly, Weekdays: []int{1, 4}, Hour: 3, Minute: 30, Timezone: "UTC"},
			time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC), // a Friday
			[]time.Time{time.Date(2026, 11, 16, 3, 30, 0, 0, time.UTC), time.Date(2026, 11, 19, 3, 30, 0, 0, time.UTC), time.Date(2026, 11, 23, 3, 30, 0, 0, time.UTC)}},
		{"monthly on the 15th", Schedule{Frequency: FreqMonthly, MonthDay: 15, Hour: 1, Timezone: "UTC"},
			time.Date(2026, 1, 15, 1, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2026, 2, 15, 1, 0, 0, 0, time.UTC), time.Date(2026, 3, 15, 1, 0, 0, 0, time.UTC)}},
		{"last day of month incl. leap February", Schedule{Frequency: FreqMonthly, MonthDay: LastDay, Hour: 23, Minute: 30, Timezone: "UTC"},
			time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2028, 1, 31, 23, 30, 0, 0, time.UTC), time.Date(2028, 2, 29, 23, 30, 0, 0, time.UTC),
				time.Date(2028, 3, 31, 23, 30, 0, 0, time.UTC), time.Date(2028, 4, 30, 23, 30, 0, 0, time.UTC)}},
		{"last day, common February", Schedule{Frequency: FreqMonthly, MonthDay: LastDay, Timezone: "UTC"},
			time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2027, 2, 28, 0, 0, 0, 0, time.UTC), time.Date(2027, 3, 31, 0, 0, 0, 0, time.UTC)}},
		{"last day in a zone ahead of UTC", Schedule{Frequency: FreqMonthly, MonthDay: LastDay, Hour: 3, Timezone: "Asia/Shanghai"},
			time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2026, 4, 30, 3, 0, 0, 0, shanghai)}},
		{"DST spring forward: 02:30 runs when the gap ends", Schedule{Frequency: FreqDaily, Hour: 2, Minute: 30, Timezone: "America/New_York"},
			time.Date(2026, 3, 7, 12, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 3, 8, 3, 0, 0, 0, ny), time.Date(2026, 3, 9, 2, 30, 0, 0, ny)}},
		{"DST fall back: 01:30 runs once", Schedule{Frequency: FreqDaily, Hour: 1, Minute: 30, Timezone: "America/New_York"},
			time.Date(2026, 10, 31, 12, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC), time.Date(2026, 11, 2, 1, 30, 0, 0, ny)}},
		{"DST keeps local time across the change", Schedule{Frequency: FreqWeekly, Weekdays: []int{0}, Hour: 3, Timezone: "America/New_York"},
			time.Date(2026, 10, 30, 0, 0, 0, 0, ny),
			[]time.Time{time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC), time.Date(2026, 11, 8, 8, 0, 0, 0, time.UTC)}},
		{"hourly across fall back runs once per wall hour", Schedule{Frequency: FreqHourly, EveryHours: 1, Timezone: "America/New_York"},
			time.Date(2026, 11, 1, 4, 30, 0, 0, time.UTC), // 00:30 EDT
			[]time.Time{time.Date(2026, 11, 1, 5, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC)}},
		// East of UTC time.Date resolves gap times forward into the new offset; the slot must
		// still run when the gap ends, not at the next transition months later.
		{"Berlin spring forward: daily 02:30 runs at 03:00", Schedule{Frequency: FreqDaily, Hour: 2, Minute: 30, Timezone: "Europe/Berlin"},
			time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC), time.Date(2026, 3, 30, 0, 30, 0, 0, time.UTC)}},
		{"Berlin spring forward: hourly keeps going", Schedule{Frequency: FreqHourly, EveryHours: 1, Timezone: "Europe/Berlin"},
			time.Date(2026, 3, 28, 23, 30, 0, 0, time.UTC), // 00:30 CET on the 29th
			[]time.Time{time.Date(2026, 3, 29, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC), time.Date(2026, 3, 29, 2, 0, 0, 0, time.UTC)}},
		{"Berlin spring forward: cron in the gap", Schedule{Frequency: FreqCron, Cron: "15 2 * * *", Timezone: "Europe/Berlin"},
			time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC), time.Date(2026, 3, 30, 0, 15, 0, 0, time.UTC)}},
		{"Berlin fall back: 02:30 runs once, at the first instant", Schedule{Frequency: FreqDaily, Hour: 2, Minute: 30, Timezone: "Europe/Berlin"},
			time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC), time.Date(2026, 10, 26, 1, 30, 0, 0, time.UTC)}},
		{"Berlin fall back: hourly once per wall hour", Schedule{Frequency: FreqHourly, EveryHours: 1, Timezone: "Europe/Berlin"},
			time.Date(2026, 10, 24, 23, 30, 0, 0, time.UTC), // 01:30 CEST
			[]time.Time{time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 25, 2, 0, 0, 0, time.UTC)}},
		{"Sydney spring forward (October): daily 02:30 runs at 03:00", Schedule{Frequency: FreqDaily, Hour: 2, Minute: 30, Timezone: "Australia/Sydney"},
			time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2026, 10, 3, 16, 0, 0, 0, time.UTC), time.Date(2026, 10, 4, 15, 30, 0, 0, time.UTC)}},
		{"Sydney spring forward: hourly keeps going", Schedule{Frequency: FreqHourly, EveryHours: 1, Timezone: "Australia/Sydney"},
			time.Date(2026, 10, 3, 14, 30, 0, 0, time.UTC), // 00:30 AEST on the 4th
			[]time.Time{time.Date(2026, 10, 3, 15, 0, 0, 0, time.UTC), time.Date(2026, 10, 3, 16, 0, 0, 0, time.UTC), time.Date(2026, 10, 3, 17, 0, 0, 0, time.UTC)}},
		{"Sydney spring forward: cron in the gap", Schedule{Frequency: FreqCron, Cron: "45 2 * * 0", Timezone: "Australia/Sydney"},
			time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2026, 10, 3, 16, 0, 0, 0, time.UTC), time.Date(2026, 10, 10, 15, 45, 0, 0, time.UTC)}},
		{"Sydney fall back (April): 02:30 runs once, at the first instant", Schedule{Frequency: FreqDaily, Hour: 2, Minute: 30, Timezone: "Australia/Sydney"},
			time.Date(2026, 4, 4, 0, 0, 0, 0, time.UTC),
			[]time.Time{time.Date(2026, 4, 4, 15, 30, 0, 0, time.UTC), time.Date(2026, 4, 5, 16, 30, 0, 0, time.UTC)}},
		{"custom cron in a zone", Schedule{Frequency: FreqCron, Cron: "0 9 * * 1-5", Timezone: "Asia/Shanghai"},
			time.Date(2026, 11, 13, 2, 0, 0, 0, time.UTC), // Fri 10:00 Shanghai
			[]time.Time{time.Date(2026, 11, 16, 1, 0, 0, 0, time.UTC)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := Normalize(c.s)
			if err != nil {
				t.Fatal(err)
			}
			p, err := Compile(s)
			if err != nil {
				t.Fatal(err)
			}
			got := p.NextN(c.from, len(c.want))
			if len(got) != len(c.want) {
				t.Fatalf("got %v", got)
			}
			for i := range got {
				if !got[i].Equal(c.want[i]) {
					t.Fatalf("run %d = %v, want %v (all %v)", i, got[i].UTC(), c.want[i].UTC(), got)
				}
			}
		})
	}
}

func TestDue(t *testing.T) {
	shanghai := mustLoc(t, "Asia/Shanghai")
	cases := []struct {
		name string
		s    Schedule
		now  time.Time
		want time.Time // zero: nothing due today
	}{
		{"daily before the hour", Schedule{Frequency: FreqDaily, Hour: 4}, time.Date(2026, 10, 26, 3, 30, 0, 0, time.UTC), time.Time{}},
		{"daily after the hour", Schedule{Frequency: FreqDaily, Hour: 4}, time.Date(2026, 10, 26, 4, 30, 0, 0, time.UTC), time.Date(2026, 10, 26, 4, 0, 0, 0, time.UTC)},
		{"hourly picks the latest slot", Schedule{Frequency: FreqHourly, EveryHours: 4, Minute: 10}, time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC), time.Date(2026, 10, 26, 8, 10, 0, 0, time.UTC)},
		{"weekly not today", Schedule{Frequency: FreqWeekly, Weekdays: []int{1}, Hour: 3}, time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC), time.Time{}},
		{"day boundary is the schedule's zone", Schedule{Frequency: FreqDaily, Hour: 23, Timezone: "Asia/Shanghai"},
			time.Date(2026, 10, 26, 16, 30, 0, 0, time.UTC), // 00:30 on the 27th in Shanghai
			time.Time{}},
		{"Berlin hourly on the spring-forward day keeps advancing", Schedule{Frequency: FreqHourly, EveryHours: 1, Timezone: "Europe/Berlin"},
			time.Date(2026, 3, 29, 10, 5, 0, 0, time.UTC), // 12:05 CEST
			time.Date(2026, 3, 29, 10, 0, 0, 0, time.UTC)},
		{"shanghai slot due", Schedule{Frequency: FreqDaily, Hour: 3, Timezone: "Asia/Shanghai"},
			time.Date(2026, 10, 26, 20, 0, 0, 0, time.UTC), // 04:00 on the 27th
			time.Date(2026, 10, 27, 3, 0, 0, 0, shanghai)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := Normalize(c.s)
			if err != nil {
				t.Fatal(err)
			}
			p, _ := Compile(s)
			if got := p.Due(c.now); !got.Equal(c.want) {
				t.Fatalf("due = %v, want %v", got, c.want)
			}
		})
	}
}

func TestRetentionCutoff(t *testing.T) {
	now := time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		r    Retention
		want time.Time
	}{
		{Retention{}, time.Time{}},
		{Retention{KeepLast: 5}, time.Time{}},
		{Retention{KeepFor: 10, Unit: UnitDays}, time.Date(2026, 3, 21, 12, 0, 0, 0, time.UTC)},
		{Retention{KeepFor: 2, Unit: UnitWeeks}, time.Date(2026, 3, 17, 12, 0, 0, 0, time.UTC)},
		{Retention{KeepFor: 1, Unit: UnitMonths}, time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC)}, // clamped, not March 3
		{Retention{KeepFor: 13, Unit: UnitMonths}, time.Date(2025, 2, 28, 12, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		if got := c.r.Cutoff(now); !got.Equal(c.want) {
			t.Errorf("%+v: %v, want %v", c.r, got, c.want)
		}
	}
}

func TestWithLegacyHour(t *testing.T) {
	keep := Retention{KeepFor: 12, Unit: "months"}
	weekly := Schedule{Enabled: true, Frequency: FreqWeekly, Weekdays: []int{1}, Hour: 2, Minute: 15, Timezone: "Asia/Shanghai", Retention: keep}
	hourly := Schedule{Enabled: true, Frequency: FreqHourly, EveryHours: 6, Minute: 5, Timezone: "Europe/Berlin", Retention: keep}
	cron := Schedule{Enabled: true, Frequency: FreqCron, Cron: "0 */2 * * *", Timezone: "UTC"}
	cases := []struct {
		name string
		cur  Schedule
		hour int
		want Schedule
	}{
		{"pause keeps everything", weekly, -1, Schedule{Frequency: FreqWeekly, Weekdays: []int{1}, Hour: 2, Minute: 15, Timezone: "Asia/Shanghai", Retention: keep}},
		{"hour moves a weekly schedule", weekly, 4, Schedule{Enabled: true, Frequency: FreqWeekly, Weekdays: []int{1}, Hour: 4, Minute: 15, Timezone: "Asia/Shanghai", Retention: keep}},
		{"hourly becomes daily at hour:00", hourly, 5, Schedule{Enabled: true, Frequency: FreqDaily, Hour: 5, Timezone: "Europe/Berlin", Retention: keep}},
		{"cron becomes daily", cron, 0, Schedule{Enabled: true, Frequency: FreqDaily, Hour: 0, Timezone: "UTC"}},
		{"a missing row is the legacy daily UTC hour", Legacy(-1), 7, Legacy(7)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Normalize(WithLegacyHour(c.cur, c.hour))
			if err != nil {
				t.Fatal(err)
			}
			want, _ := Normalize(c.want)
			want.Enabled = c.want.Enabled
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}
