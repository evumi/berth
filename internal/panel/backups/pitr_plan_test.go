package backups

import (
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

var t0 = time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)

func hours(h float64) time.Time { return t0.Add(time.Duration(h * float64(time.Hour))) }

func base(id string, start, finish float64) store.PitrBase {
	return store.PitrBase{ID: id, Status: store.PitrBaseSucceeded, StartedAt: hours(start), FinishedAt: hours(finish), Timeline: 1, ObjectKey: id + "/base.tar.gz"}
}

func gap(from, to float64) store.PitrGap { return store.PitrGap{From: hours(from), To: hours(to)} }

func TestRanges(t *testing.T) {
	end := hours(100)
	for _, tc := range []struct {
		name  string
		bases []store.PitrBase
		gaps  []store.PitrGap
		end   time.Time
		want  []Range
	}{
		{name: "no base backup, nothing to restore", end: end},
		{name: "no archive end yet", bases: []store.PitrBase{base("a", 0, 1)}},
		{name: "one base", bases: []store.PitrBase{base("a", 0, 1)}, end: end, want: []Range{{hours(1), end}}},
		{name: "daily bases merge into one range", bases: []store.PitrBase{base("a", 0, 1), base("b", 24, 25), base("c", 48, 49)}, end: end, want: []Range{{hours(1), end}}},
		{name: "failed and running bases do not count", bases: []store.PitrBase{
			{ID: "f", Status: store.PitrBaseFailed, StartedAt: hours(0), FinishedAt: hours(1)}, {ID: "r", Status: store.PitrBaseRunning, StartedAt: hours(2)}}, end: end},
		{name: "a gap splits the range; the base after it starts the next", bases: []store.PitrBase{base("a", 0, 1), base("b", 52, 53)},
			gaps: []store.PitrGap{gap(50, 51)}, end: end, want: []Range{{hours(1), hours(50)}, {hours(53), end}}},
		{name: "a base taken inside the gap is unusable", bases: []store.PitrBase{base("a", 0, 1), base("b", 50.2, 50.5)},
			gaps: []store.PitrGap{gap(50, 51)}, end: end, want: []Range{{hours(1), hours(50)}}},
		{name: "a gap before a base does not limit it", bases: []store.PitrBase{base("a", 0, 1), base("b", 60, 61)},
			gaps: []store.PitrGap{gap(10, 11)}, end: end, want: []Range{{hours(1), hours(10)}, {hours(61), end}}},
		{name: "a restore may not cross a gap even from a later base started before the gap ended", bases: []store.PitrBase{base("a", 0, 1), base("b", 20, 21)},
			gaps: []store.PitrGap{gap(30, 31)}, end: end, want: []Range{{hours(1), hours(30)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Ranges(tc.bases, tc.gaps, tc.end)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("Ranges = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPickBase(t *testing.T) {
	bases := []store.PitrBase{base("a", 0, 1), base("b", 24, 25), base("c", 48, 49)}
	end := hours(60)
	pick := func(t time.Time, gaps ...store.PitrGap) string {
		b, ok := PickBase(bases, gaps, end, t)
		if !ok {
			return ""
		}
		return b.ID
	}
	for _, tc := range []struct {
		at   time.Time
		gaps []store.PitrGap
		want string
	}{
		{hours(0.5), nil, ""},                          // before the first base finished
		{hours(1), nil, "a"},                           // exactly at its end
		{hours(24.5), nil, "a"},                        // b has not finished
		{hours(25), nil, "b"},                          // the newest that is not after the target
		{hours(55), nil, "c"},                          // least WAL to replay
		{hours(60), nil, "c"},                          // the archive's end
		{hours(61), nil, ""},                           // past the end
		{hours(55), []store.PitrGap{gap(30, 31)}, "c"}, // c started after the gap
		{hours(40), []store.PitrGap{gap(30, 31)}, ""},  // no base reaches across the gap
		{hours(29), []store.PitrGap{gap(30, 31)}, "b"}, // before it
	} {
		if got := pick(tc.at, tc.gaps...); got != tc.want {
			t.Errorf("PickBase(%v, %v) = %q, want %q", tc.at.Sub(t0), tc.gaps, got, tc.want)
		}
	}
}

func TestSelectWAL(t *testing.T) {
	const wp = "o/s/e/pitr/wal/"
	b := base("a", 24, 25)
	b.Timeline = 2
	at := func(key string, h float64) Object { return Object{Key: wp + key, LastModified: hours(h)} }
	objs := []Object{
		at("00000001/000000010000000000000009.gz", 30), // an earlier timeline: not needed
		at("00000001/00000001.history", 30),
		at("00000002/000000020000000000000007.gz", 10),   // finished before the base started
		at("00000002/000000020000000000000008.gz", 23.9), // inside the margin: kept
		at("00000002/000000020000000000000009.gz", 30),
		at("00000002/00000002000000000000000A.partial.gz", 40), // the unfinished tail
		at("00000002/00000002.history", 24),
		at("00000003/00000003000000000000000B.gz", 50), // a later timeline
		{Key: "o/s/e/pitr/base/x/base.tar.gz", LastModified: hours(30)},
		{Key: "other/prefix/00000002/000000020000000000000099.gz", LastModified: hours(30)},
		at("00000002/nested/000000020000000000000099.gz", 30),
		at("00000002/notes.txt", 30),
	}
	want := []string{
		wp + "00000002/00000002.history",
		wp + "00000002/000000020000000000000008.gz",
		wp + "00000002/000000020000000000000009.gz",
		wp + "00000002/00000002000000000000000A.partial.gz",
		wp + "00000003/00000003000000000000000B.gz",
	}
	got := SelectWAL(objs, wp, b)
	if !slices.Equal(got, want) {
		t.Fatalf("SelectWAL = %v\nwant %v", got, want)
	}
}

func TestRetention(t *testing.T) {
	const wp = "o/s/e/pitr/wal/"
	bases := []store.PitrBase{base("old", 0, 1), base("b1", 24, 25), base("b2", 48, 49), base("b3", 72, 73),
		{ID: "failed", Status: store.PitrBaseFailed, StartedAt: hours(10)}}
	now := hours(80)
	window := 2 * 24 * time.Hour
	pivot, ok := Pivot(bases, now.Add(-window)) // window opens at hour 32
	if !ok || pivot.ID != "b1" {
		t.Fatalf("pivot = %v %v, want b1 (the newest base that started before the window)", pivot.ID, ok)
	}
	objs := []Object{
		{Key: wp + "00000001/000000010000000000000001.gz", LastModified: hours(5)},
		{Key: wp + "00000001/000000010000000000000002.gz", LastModified: hours(23.9)}, // inside the margin of b1's start: kept
		{Key: wp + "00000001/000000010000000000000003.gz", LastModified: hours(30)},
		{Key: wp + "00000001/00000001.history", LastModified: hours(1)},
	}
	oldBases, walKeys := Expendable(bases, objs, wp, pivot)
	if len(oldBases) != 1 || oldBases[0].ID != "old" {
		t.Fatalf("expendable bases = %v", oldBases)
	}
	if !slices.Equal(walKeys, []string{wp + "00000001/000000010000000000000001.gz"}) {
		t.Fatalf("expendable WAL = %v", walKeys)
	}
	// Every restore the window promises stays possible: the pivot reaches back to its start.
	if r := Ranges(bases, nil, now); r[0].From.After(hours(25)) {
		t.Fatalf("ranges = %v", r)
	}
	// With every base newer than the window, the oldest stays and nothing older than it goes.
	young := []store.PitrBase{base("y1", 70, 71), base("y2", 75, 76)}
	if p, ok := Pivot(young, now.Add(-window)); !ok || p.ID != "y1" {
		t.Fatalf("pivot of young bases = %v", p.ID)
	}
	// A base that started before the window opens but finished after it cannot restore the
	// window's first moments: the one before it stays.
	slow := []store.PitrBase{base("b1", 24, 25), base("slow", 30, 35)}
	if p, ok := Pivot(slow, now.Add(-window)); !ok || p.ID != "b1" { // window opens at hour 32
		t.Fatalf("pivot with a base finishing inside the window start = %v", p.ID)
	}
	if old, _ := Expendable(slow, nil, wp, slow[0]); len(old) != 0 {
		t.Fatalf("expendable = %v", old)
	}
	if _, ok := Pivot(nil, now); ok {
		t.Fatal("a pivot without bases")
	}
}

func TestFormatTarget(t *testing.T) {
	got := FormatTarget(time.Date(2026, 11, 24, 12, 34, 56, 123456789, time.FixedZone("JST", 9*3600)))
	if got != "2026-11-24 03:34:56.123456+00" {
		t.Fatalf("FormatTarget = %q", got)
	}
}

func TestBaseKeys(t *testing.T) {
	obj, meta := baseKeys("o/s/e/pitr/", time.Date(2026, 11, 24, 12, 34, 56, 0, time.UTC))
	if obj != "o/s/e/pitr/base/20261124T123456Z/base.tar.gz" || meta != "o/s/e/pitr/base/20261124T123456Z/meta.json" {
		t.Fatalf("keys = %q %q", obj, meta)
	}
}
