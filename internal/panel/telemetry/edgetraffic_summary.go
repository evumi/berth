package telemetry

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/evumi/berth/internal/core"
)

// EdgeSummary keeps per-UTC-day sketches private so an unflushed heartbeat
// can still be deduplicated against previously persisted visitors.
type EdgeSummary struct {
	Requests  int64    `json:"requests"`
	Visitors  int64    `json:"visitors"`
	Bytes     int64    `json:"bytes"`
	Status2xx int64    `json:"status_2xx"`
	Status4xx int64    `json:"status_4xx"`
	Status5xx int64    `json:"status_5xx"`
	Sparkline [7]int64 `json:"sparkline"`

	daily   map[int64][]byte
	covered map[int64]uint32
}

const allEdgeHours uint32 = 1<<24 - 1

// Covers is for deduplicating legacy rows only. Pending deltas must always
// be added, including those for a previously stored hour.
func (s EdgeSummary) Covers(hour time.Time) bool {
	return s.covered[utcDayStart(hour)]&(1<<hour.UTC().Hour()) != 0
}

// Add folds one legacy or pending bucket into a summary. The trend starts at
// UTC midnight six days ago and can extend before the selected report window.
func (s EdgeSummary) Add(b core.EdgeTrafficBucket, from, to, trendFrom time.Time) EdgeSummary {
	if !b.Hour.Before(to) || b.Hour.IsZero() {
		return s
	}
	d := edgeSummaryDay{trend: b.Requests}
	if !b.Hour.Before(from) {
		d.requests, d.bytes = b.Requests, b.Bytes
		d.status2xx, d.status4xx, d.status5xx = b.Status2xx, b.Status4xx, b.Status5xx
		if len(b.VisitorHLL) != 0 {
			// MergeHLL mutates its first argument. Preserve both inputs.
			d.hll = slices.Clone(b.VisitorHLL)
			s.daily = maps.Clone(s.daily)
		}
	}
	s.addDay(utcDayStart(b.Hour), utcDayStart(trendFrom), d)
	return s
}

type edgeDayKey struct {
	service string
	day     int64
}

type edgeSummaryDay struct {
	requests, bytes, status2xx, status4xx, status5xx int64
	trend                                            int64
	hours                                            uint32
	hll                                              []byte
}

func (s *EdgeSummary) addDay(day, trendFrom int64, d edgeSummaryDay) {
	if d.hours != 0 {
		if s.covered == nil {
			s.covered = make(map[int64]uint32)
		}
		s.covered[day] = d.hours
	}
	if i := (day - trendFrom) / daySec; i >= 0 && i < int64(len(s.Sparkline)) {
		s.Sparkline[i] = core.SatAddInt64(s.Sparkline[i], d.trend)
	}
	s.Requests = core.SatAddInt64(s.Requests, d.requests)
	s.Bytes = core.SatAddInt64(s.Bytes, d.bytes)
	s.Status2xx = core.SatAddInt64(s.Status2xx, d.status2xx)
	s.Status4xx = core.SatAddInt64(s.Status4xx, d.status4xx)
	s.Status5xx = core.SatAddInt64(s.Status5xx, d.status5xx)
	if len(d.hll) != 0 {
		if s.daily == nil {
			s.daily = make(map[int64][]byte)
		}
		prev := s.daily[day]
		merged := core.MergeHLL(d.hll, prev)
		s.Visitors = core.SatAddInt64(s.Visitors, core.EstimateHLL(merged)-core.EstimateHLL(prev))
		s.daily[day] = merged
	}
}

// One indexed query per file, regardless of the number of permitted pairs.
// A JSON object avoids SQLite's parameter limit. The daily groups bound each
// concatenation to 24 fixed-size sketches. Keep binary zeroes in the BLOB.
// Isolate outlier hours above MaxInt64/24 so SQLite SUM cannot overflow
// before the saturating additions in Go.
const edgeSummaryHotSQL = `
SELECT e.service_id, (hour_unix/86400)*86400 AS day,
       SUM(requests), SUM(1 << ((hour_unix/3600)%24)),
       SUM(CASE WHEN hour_unix>=?4 THEN requests ELSE 0 END),
       SUM(CASE WHEN hour_unix>=?4 THEN bytes ELSE 0 END),
       SUM(CASE WHEN hour_unix>=?4 THEN status_2xx ELSE 0 END),
       SUM(CASE WHEN hour_unix>=?4 THEN status_4xx ELSE 0 END),
       SUM(CASE WHEN hour_unix>=?4 THEN status_5xx ELSE 0 END),
       CAST(group_concat(CASE WHEN hour_unix>=?4 AND length(visitor_hll)=?5 THEN visitor_hll END,'') AS BLOB),
       COALESCE((SELECT watermark_ts FROM rollup_watermarks WHERE dataset='edge_daily_pruned_before'),0)
FROM json_each(?1) AS target CROSS JOIN edge_traffic_hourly AS e
WHERE e.service_id=target.key AND e.environment_id=target.value
  AND hour_unix>=?2 AND hour_unix<?3
GROUP BY e.service_id,day,
         CASE WHEN max(requests,bytes,status_2xx,status_4xx,status_5xx)>?6 THEN hour_unix END`

const edgeSummaryWarmSQL = `
SELECT e.service_id, day_utc, SUM(requests), SUM(bytes), SUM(status_2xx), SUM(status_4xx), SUM(status_5xx), MAX(visitor_hll)
FROM json_each(?1) AS target CROSS JOIN edge_traffic_daily AS e
WHERE e.service_id=target.key AND e.environment_id=target.value
  AND day_utc>=?2 AND day_utc<?3
GROUP BY e.service_id,day_utc`

func readEdgeSummaryHot(ctx context.Context, db *sql.DB, targets string, lower, upper, from int64, days map[edgeDayKey]edgeSummaryDay) (int64, error) {
	rows, err := db.QueryContext(ctx, edgeSummaryHotSQL, targets, lower, upper, from, core.EdgeTrafficHLLRegisters, int64(math.MaxInt64/24))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var prunedBefore int64
	for rows.Next() {
		var k edgeDayKey
		var d edgeSummaryDay
		var sketches []byte
		if err := rows.Scan(&k.service, &k.day, &d.trend, &d.hours, &d.requests, &d.bytes, &d.status2xx, &d.status4xx, &d.status5xx, &sketches, &prunedBefore); err != nil {
			return 0, err
		}
		if prev, ok := days[k]; ok {
			d.hours |= prev.hours
			d.trend = core.SatAddInt64(d.trend, prev.trend)
			d.requests = core.SatAddInt64(d.requests, prev.requests)
			d.bytes = core.SatAddInt64(d.bytes, prev.bytes)
			d.status2xx = core.SatAddInt64(d.status2xx, prev.status2xx)
			d.status4xx = core.SatAddInt64(d.status4xx, prev.status4xx)
			d.status5xx = core.SatAddInt64(d.status5xx, prev.status5xx)
			d.hll = prev.hll
		}
		for sketch := range slices.Chunk(sketches, core.EdgeTrafficHLLRegisters) {
			d.hll = core.MergeHLL(d.hll, sketch)
		}
		days[k] = d
	}
	return prunedBefore, rows.Err()
}

func readEdgeSummaryWarm(ctx context.Context, db *sql.DB, targets string, lower, upper, from, prunedBefore int64, days map[edgeDayKey]edgeSummaryDay) error {
	rows, err := db.QueryContext(ctx, edgeSummaryWarmSQL, targets, lower, upper)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k edgeDayKey
		var d edgeSummaryDay
		if err := rows.Scan(&k.service, &k.day, &d.requests, &d.bytes, &d.status2xx, &d.status4xx, &d.status5xx, &d.hll); err != nil {
			return err
		}
		hot, ok := days[k]
		// Unpruned hours include late arrivals even while the warm day is
		// dirty. A day cut in half by pruning must use the complete rollup.
		if ok && k.day >= prunedBefore || k.day+daySec > upper {
			d = hot
		} else {
			// A partial total cannot be derived from a full daily rollup,
			// but the trend still needs the complete day.
			trend := d.requests
			if k.day < from {
				d = hot
			}
			d.trend = trend
		}
		d.hours = allEdgeHours
		days[k] = d
	}
	return rows.Err()
}

// EdgeTrafficSummaries reads the production service/environment pairs supplied
// by the org-scoped caller. No top lists, hostnames or request paths are read.
func (s *Store) EdgeTrafficSummaries(ctx context.Context, orgID, orgSlug string, targets map[string]string, from, to, trendFrom time.Time) (map[string]EdgeSummary, error) {
	out := make(map[string]EdgeSummary, len(targets))
	if len(targets) == 0 || !from.Before(to) {
		return out, nil
	}
	selected := make(map[string]string, len(targets))
	for svc, env := range targets {
		if svc != "" && env != "" {
			selected[svc] = env
			out[svc] = EdgeSummary{}
		}
	}
	if len(selected) == 0 {
		return out, nil
	}
	pairs, err := json.Marshal(selected)
	if err != nil {
		return nil, err
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return out, err
	}
	defer release()
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	now := s.now()
	start := from
	if trendFrom.Before(start) {
		start = trendFrom
	}
	days := make(map[edgeDayKey]edgeSummaryDay)
	hot, err := h.getHotDB(ctx, false, now)
	if err != nil {
		return nil, err
	}
	var prunedBefore int64
	if hot != nil {
		prunedBefore, err = readEdgeSummaryHot(ctx, hot, string(pairs), start.Unix(), to.Unix(), from.Unix(), days)
		if err != nil {
			return nil, err
		}
	}
	for _, year := range YearRange(start, to.Add(-time.Nanosecond)) {
		warm, err := h.getYearDB(ctx, year, false, now)
		if err != nil {
			return nil, err
		}
		if warm != nil {
			if err := readEdgeSummaryWarm(ctx, warm, string(pairs), start.Unix(), to.Unix(), from.Unix(), prunedBefore, days); err != nil {
				return nil, err
			}
		}
	}
	trendDay := utcDayStart(trendFrom)
	for k, d := range days {
		sum := out[k.service]
		sum.addDay(k.day, trendDay, d)
		out[k.service] = sum
	}
	return out, nil
}
