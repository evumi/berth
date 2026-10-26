package cronexpr

import (
	"strings"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParseErrors(t *testing.T) {
	for expr, want := range map[string]string{
		"":                       "empty",
		"* * * *":                "5 fields",
		"* * * * * *":            "5 fields",
		"60 * * * *":             "outside 0-59",
		"* 24 * * *":             "outside 0-23",
		"* * 0 * *":              "outside 1-31",
		"* * * 13 *":             "outside 1-12",
		"* * * * 8":              "outside 0-7",
		"5-1 * * * *":            "backwards",
		"*/0 * * * *":            "step",
		"a * * * *":              "not a number",
		"1,,2 * * * *":           "empty list item",
		"@every 5m":              "unknown schedule",
		"0 0 30 2 *":             "never runs",
		"0 0 31 4,6,9 *":         "never runs",
		strings.Repeat("1", 201): "longer than",
	} {
		_, err := Parse(expr)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err %v, want %q", expr, err, want)
		}
	}
}

func TestNext(t *testing.T) {
	for _, c := range []struct{ expr, from, want string }{
		{"*/15 * * * *", "2026-10-26 10:07", "2026-10-26 10:15"},
		{"*/15 * * * *", "2026-10-26 10:45", "2026-10-26 11:00"},
		{"*/15 * * * *", "2026-10-26 10:15", "2026-10-26 10:30"}, // strictly after
		{"0 3 * * *", "2026-10-26 10:07", "2026-10-27 03:00"},
		{"0 3 * * *", "2026-10-26 02:59", "2026-10-26 03:00"},
		{"@hourly", "2026-10-26 10:00", "2026-10-26 11:00"},
		{"@daily", "2026-12-31 23:30", "2027-01-01 00:00"},
		{"@weekly", "2026-10-26 10:00", "2026-11-01 00:00"}, // next Sunday
		{"@monthly", "2026-10-26 10:00", "2026-11-01 00:00"},
		{"@yearly", "2026-10-26 10:00", "2027-01-01 00:00"},
		{"0 0 29 2 *", "2026-03-01 00:00", "2028-02-29 00:00"},
		{"0 9 * * MON-FRI", "2026-10-31 10:00", "2026-11-02 09:00"}, // Saturday -> Monday
		{"0 0 * * 7", "2026-10-26 10:00", "2026-11-01 00:00"},       // 7 = Sunday
		{"0 0 * JAN,jul *", "2026-02-01 00:00", "2026-07-01 00:00"},
		{"30 2 1-5/2 * *", "2026-10-01 03:00", "2026-10-03 02:30"},
		{"10/20 * * * *", "2026-10-26 10:31", "2026-10-26 10:50"},
		// dom and dow both restricted: either matches (Vixie cron)
		{"0 0 13 * 5", "2026-10-26 10:00", "2026-10-30 00:00"}, // Friday 30th before the 13th
		{"0 0 13 * 5", "2026-11-12 10:00", "2026-11-13 00:00"},
		// only one restricted: it alone decides
		{"0 0 * * 5", "2026-10-26 10:00", "2026-10-30 00:00"},
		{"0 0 13 * *", "2026-10-26 10:00", "2026-11-13 00:00"},
	} {
		s, err := Parse(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		if got := s.Next(at(c.from)); !got.Equal(at(c.want)) {
			t.Errorf("%s from %s: got %s, want %s", c.expr, c.from, got.Format("2006-01-02 15:04 Mon"), c.want)
		}
	}
}

func TestNextIgnoresSecondsAndZone(t *testing.T) {
	s, _ := Parse("*/15 * * * *")
	jst := time.FixedZone("JST", 9*3600)
	from := time.Date(2026, 10, 26, 19, 14, 59, 999, jst) // 10:14:59 UTC
	if got := s.Next(from); !got.Equal(at("2026-10-26 10:15")) || got.Location() != time.UTC {
		t.Fatalf("got %s", got)
	}
}

func TestNextN(t *testing.T) {
	s, _ := Parse("0 */6 * * *")
	got := s.NextN(at("2026-10-26 10:00"), 3)
	want := []string{"2026-10-26 12:00", "2026-10-26 18:00", "2026-10-27 00:00"}
	if len(got) != 3 {
		t.Fatalf("%v", got)
	}
	for i := range want {
		if !got[i].Equal(at(want[i])) {
			t.Fatalf("%d: %s", i, got[i])
		}
	}
}

func TestPrev(t *testing.T) {
	s, _ := Parse("0 3 * * *")
	if got := s.Prev(at("2026-10-26 10:07"), 24*time.Hour); !got.Equal(at("2026-10-26 03:00")) {
		t.Fatalf("got %s", got)
	}
	if got := s.Prev(at("2026-10-26 03:00"), time.Hour); !got.Equal(at("2026-10-26 03:00")) { // inclusive
		t.Fatalf("got %s", got)
	}
	if got := s.Prev(at("2026-10-26 10:07"), time.Hour); !got.IsZero() {
		t.Fatalf("got %s", got)
	}
	m, _ := Parse("* * * * *")
	if got := m.Prev(at("2026-10-26 10:07").Add(30*time.Second), time.Hour); !got.Equal(at("2026-10-26 10:07")) {
		t.Fatalf("got %s", got)
	}
}

func TestZeroScheduleNeverRuns(t *testing.T) {
	var s Schedule
	if !s.Next(at("2026-10-26 10:00")).IsZero() {
		t.Fatal("zero schedule ran")
	}
}
