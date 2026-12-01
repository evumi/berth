package backups

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/panel/store"
)

// Planning for PostgreSQL point-in-time recovery (docs/proposals/database-pitr.md 2.4-2.6):
// which times can be restored, from which base backup, which WAL a restore needs, what
// retention may delete. Pure functions of the stored records and the object listing.

// Range is a stretch of time a restore can target.
type Range struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// walMargin absorbs clock differences between the panel and the storage server when objects
// are compared with a base backup's start.
const walMargin = 10 * time.Minute

// usable are the succeeded base backups, oldest first by finish time.
func usable(bases []store.PitrBase) []store.PitrBase {
	var out []store.PitrBase
	for _, b := range bases {
		if b.Status == store.PitrBaseSucceeded && !b.FinishedAt.IsZero() {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b store.PitrBase) int { return a.FinishedAt.Compare(b.FinishedAt) })
	return out
}

// until is the newest time base b can reach: the archive's end, or the start of the first gap
// that lies in the WAL between b's start and that time (a gap that ended before b started
// does not matter).
func untilFor(b store.PitrBase, gaps []store.PitrGap, end time.Time) time.Time {
	u := end
	for _, g := range gaps {
		if g.To.After(b.StartedAt) && g.From.Before(u) {
			u = g.From
		}
	}
	return u
}

// Ranges are the times that can be restored, oldest first and merged: a base backup is the
// earliest time (its own end), the archive's end or a gap the latest. A gap splits the
// range; the base backup taken right after it starts the next one.
func Ranges(bases []store.PitrBase, gaps []store.PitrGap, end time.Time) []Range {
	if end.IsZero() {
		return nil
	}
	var rs []Range
	for _, b := range usable(bases) {
		to := untilFor(b, gaps, end)
		if !to.Before(b.FinishedAt) {
			rs = append(rs, Range{From: b.FinishedAt, To: to})
		}
	}
	slices.SortFunc(rs, func(a, b Range) int { return a.From.Compare(b.From) })
	var out []Range
	for _, r := range rs {
		if n := len(out); n > 0 && !r.From.After(out[n-1].To) {
			if r.To.After(out[n-1].To) {
				out[n-1].To = r.To
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// PickBase is the base backup to restore t from: among those that can reach t without a gap,
// the newest, which is the least WAL to replay.
func PickBase(bases []store.PitrBase, gaps []store.PitrGap, end, t time.Time) (store.PitrBase, bool) {
	var best store.PitrBase
	found := false
	for _, b := range usable(bases) {
		if t.Before(b.FinishedAt) || t.After(untilFor(b, gaps, end)) {
			continue
		}
		if !found || b.FinishedAt.After(best.FinishedAt) {
			best, found = b, true
		}
	}
	return best, found
}

// SelectWAL picks the archived objects a restore from base needs: every segment and partial
// segment on the base's timeline or a later one that was stored after the base started (an
// older one is complete before the base's WAL begins), and every timeline history file from
// the base's timeline on. Objects of other prefixes are ignored. The restore reads WAL up to
// the end of the archive: PostgreSQL stops at the target by itself.
func SelectWAL(objs []Object, walPrefix string, base store.PitrBase) []string {
	var keys []string
	minTLI := fmt.Sprintf("%08X", base.Timeline)
	for _, o := range objs {
		rest, ok := strings.CutPrefix(o.Key, walPrefix)
		if !ok {
			continue
		}
		dir, name, ok := strings.Cut(rest, "/")
		if !ok || strings.Contains(name, "/") || len(dir) != 8 || dir < minTLI {
			continue
		}
		switch {
		case strings.HasSuffix(name, ".history") || strings.HasSuffix(name, ".history.enc"):
			keys = append(keys, o.Key)
		case strings.HasSuffix(name, ".gz") || strings.HasSuffix(name, ".gz.enc"):
			if !o.LastModified.Before(base.StartedAt.Add(-walMargin)) {
				keys = append(keys, o.Key)
			}
		}
	}
	slices.Sort(keys)
	return keys
}

// Pivot is the base backup retention keeps as the start of the window: the newest one that
// finished at or before the window opens (a restore can use a base only from its finish
// time, so one still running when the window opens does not cover its start), else the
// oldest there is (nothing older to keep the window from). Bases older than it, and WAL
// stored before it started, may go.
func Pivot(bases []store.PitrBase, windowStart time.Time) (store.PitrBase, bool) {
	var best store.PitrBase
	found := false
	for _, b := range usable(bases) {
		if !b.FinishedAt.After(windowStart) {
			if !found || b.FinishedAt.After(best.FinishedAt) {
				best, found = b, true
			}
		}
	}
	if found {
		return best, true
	}
	if u := usable(bases); len(u) > 0 {
		return u[0], true
	}
	return store.PitrBase{}, false
}

// Expendable lists what retention may delete given the pivot: older base backups and WAL that
// was stored before the pivot started. History files are never deleted (a few bytes each).
func Expendable(bases []store.PitrBase, objs []Object, walPrefix string, pivot store.PitrBase) (oldBases []store.PitrBase, walKeys []string) {
	for _, b := range bases {
		if b.Status == store.PitrBaseSucceeded && b.FinishedAt.Before(pivot.FinishedAt) {
			oldBases = append(oldBases, b)
		}
	}
	cut := pivot.StartedAt.Add(-walMargin)
	for _, o := range objs {
		rest, ok := strings.CutPrefix(o.Key, walPrefix)
		if !ok || strings.HasSuffix(rest, ".history") || strings.HasSuffix(rest, ".history.enc") ||
			(!strings.HasSuffix(rest, ".gz") && !strings.HasSuffix(rest, ".gz.enc")) {
			continue
		}
		if o.LastModified.Before(cut) {
			walKeys = append(walKeys, o.Key)
		}
	}
	slices.Sort(walKeys)
	return oldBases, walKeys
}

// BaseObjects are the objects of a base backup: its archive and its description.
func BaseObjects(b store.PitrBase) []string {
	var out []string
	if b.ObjectKey != "" {
		out = append(out, b.ObjectKey)
	}
	if b.MetaKey != "" {
		out = append(out, b.MetaKey)
	}
	return out
}

// FormatTarget is a time in the one form the restore accepts: UTC, microseconds.
func FormatTarget(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000") + "+00"
}

// baseKeys are the object keys of an unencrypted base backup started at t.
func baseKeys(prefix string, t time.Time) (object, meta string) {
	return baseKeysFor(prefix, t, false)
}

// baseKeysFor returns the object keys of a base backup started at t, appending .enc when encrypted.
func baseKeysFor(prefix string, t time.Time, encrypted bool) (object, meta string) {
	dir := path.Join(prefix, "base", t.UTC().Format("20060102T150405Z"))
	if encrypted {
		return dir + "/base.tar.gz.enc", dir + "/meta.json"
	}
	return dir + "/base.tar.gz", dir + "/meta.json"
}
