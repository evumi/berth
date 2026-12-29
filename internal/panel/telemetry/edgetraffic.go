package telemetry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
)

const (
	daySec  = int64(86400)
	hourSec = int64(3600)
)

const edgeTrafficCols = `requests,pages,errors,bytes,
	status_2xx,status_3xx,status_4xx,status_5xx,
	api_requests,bot_requests,monitor_requests,prefetch_requests,
	asset_requests,asset_bytes,probe_requests,
	visitor_hll,
	top_pages_json,top_pages_other,
	broken_links_json,broken_links_other,
	top_referrers_json,top_referrers_other,
	status_codes_json,status_codes_other,
	top_probes_json,top_probes_other,
	top_assets_json,top_assets_other_requests,top_assets_other_bytes,
	ingress_nodes_json`

func utcDayStart(t time.Time) int64 {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).Unix()
}

func utcHourStart(t time.Time) int64 {
	return t.UTC().Truncate(time.Hour).Unix()
}

func mustJSONArray(v any) string {
	switch s := v.(type) {
	case []core.EdgeTrafficCount:
		if len(s) == 0 {
			return "[]"
		}
	case []core.EdgeTrafficAsset:
		if len(s) == 0 {
			return "[]"
		}
	case []string:
		if len(s) == 0 {
			return "[]"
		}
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return "[]"
	}
	return string(b)
}

func unmarshalNonEmptyJSON(raw string, dst any) {
	if raw == "" || raw == "[]" || raw == "null" {
		return
	}
	_ = json.Unmarshal([]byte(raw), dst)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanEdgeTrafficRow(sc rowScanner, orgID, serviceID, envID string) (core.EdgeTrafficBucket, error) {
	var b core.EdgeTrafficBucket
	var tsSec int64
	var pagesJSON, brokenJSON, refsJSON, codesJSON, probesJSON, assetsJSON, nodesJSON string
	err := sc.Scan(
		&tsSec, &b.Requests, &b.Pages, &b.Errors, &b.Bytes,
		&b.Status2xx, &b.Status3xx, &b.Status4xx, &b.Status5xx,
		&b.APIRequests, &b.BotRequests, &b.MonitorRequests, &b.PrefetchRequests,
		&b.AssetRequests, &b.AssetBytes, &b.ProbeRequests,
		&b.VisitorHLL,
		&pagesJSON, &b.TopPagesOther,
		&brokenJSON, &b.BrokenLinksOther,
		&refsJSON, &b.TopReferrersOther,
		&codesJSON, &b.StatusCodesOther,
		&probesJSON, &b.TopProbesOther,
		&assetsJSON, &b.TopAssetsOtherRequests, &b.TopAssetsOtherBytes,
		&nodesJSON,
	)
	if err != nil {
		return core.EdgeTrafficBucket{}, err
	}
	b.OrgID = orgID
	b.ServiceID = serviceID
	b.EnvironmentID = envID
	b.Hour = time.Unix(tsSec, 0).UTC()
	unmarshalNonEmptyJSON(pagesJSON, &b.TopPages)
	unmarshalNonEmptyJSON(brokenJSON, &b.BrokenLinks)
	unmarshalNonEmptyJSON(refsJSON, &b.TopReferrers)
	unmarshalNonEmptyJSON(codesJSON, &b.StatusCodes)
	unmarshalNonEmptyJSON(probesJSON, &b.TopProbes)
	unmarshalNonEmptyJSON(assetsJSON, &b.TopAssets)
	unmarshalNonEmptyJSON(nodesJSON, &b.IngressNodes)
	return b, nil
}

func edgeTrafficUpsertSQL(table, tsCol string) string {
	return `INSERT INTO ` + table + `(
		service_id,environment_id,` + tsCol + `,
		` + edgeTrafficCols + `
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(service_id,environment_id,` + tsCol + `) DO UPDATE SET
		requests=excluded.requests,
		pages=excluded.pages,
		errors=excluded.errors,
		bytes=excluded.bytes,
		status_2xx=excluded.status_2xx,
		status_3xx=excluded.status_3xx,
		status_4xx=excluded.status_4xx,
		status_5xx=excluded.status_5xx,
		api_requests=excluded.api_requests,
		bot_requests=excluded.bot_requests,
		monitor_requests=excluded.monitor_requests,
		prefetch_requests=excluded.prefetch_requests,
		asset_requests=excluded.asset_requests,
		asset_bytes=excluded.asset_bytes,
		probe_requests=excluded.probe_requests,
		visitor_hll=excluded.visitor_hll,
		top_pages_json=excluded.top_pages_json,
		top_pages_other=excluded.top_pages_other,
		broken_links_json=excluded.broken_links_json,
		broken_links_other=excluded.broken_links_other,
		top_referrers_json=excluded.top_referrers_json,
		top_referrers_other=excluded.top_referrers_other,
		status_codes_json=excluded.status_codes_json,
		status_codes_other=excluded.status_codes_other,
		top_probes_json=excluded.top_probes_json,
		top_probes_other=excluded.top_probes_other,
		top_assets_json=excluded.top_assets_json,
		top_assets_other_requests=excluded.top_assets_other_requests,
		top_assets_other_bytes=excluded.top_assets_other_bytes,
		ingress_nodes_json=excluded.ingress_nodes_json`
}

func execEdgeTrafficUpsertStmt(ctx context.Context, exec func(context.Context, ...any) (sql.Result, error), b core.EdgeTrafficBucket, tsSec int64) error {
	hll := b.VisitorHLL
	if hll == nil {
		hll = []byte{}
	}
	_, err := exec(ctx,
		b.ServiceID, b.EnvironmentID, tsSec,
		b.Requests, b.Pages, b.Errors, b.Bytes,
		b.Status2xx, b.Status3xx, b.Status4xx, b.Status5xx,
		b.APIRequests, b.BotRequests, b.MonitorRequests, b.PrefetchRequests,
		b.AssetRequests, b.AssetBytes, b.ProbeRequests,
		hll,
		mustJSONArray(b.TopPages), b.TopPagesOther,
		mustJSONArray(b.BrokenLinks), b.BrokenLinksOther,
		mustJSONArray(b.TopReferrers), b.TopReferrersOther,
		mustJSONArray(b.StatusCodes), b.StatusCodesOther,
		mustJSONArray(b.TopProbes), b.TopProbesOther,
		mustJSONArray(b.TopAssets), b.TopAssetsOtherRequests, b.TopAssetsOtherBytes,
		mustJSONArray(b.IngressNodes),
	)
	return err
}

func execEdgeTrafficUpsert(ctx context.Context, tx *sql.Tx, table, tsCol string, b core.EdgeTrafficBucket, tsSec int64) error {
	q := edgeTrafficUpsertSQL(table, tsCol)
	return execEdgeTrafficUpsertStmt(ctx, func(ctx context.Context, args ...any) (sql.Result, error) {
		return tx.ExecContext(ctx, q, args...)
	}, b, tsSec)
}

func mergeEdgeTrafficTx(ctx context.Context, tx *sql.Tx, orgID string, buckets []core.EdgeTrafficBucket, todaySec, prunedBefore int64) error {
	selStmt, err := tx.PrepareContext(ctx, `SELECT hour_unix,`+edgeTrafficCols+`
		FROM edge_traffic_hourly WHERE service_id = ? AND environment_id = ? AND hour_unix = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = selStmt.Close() }()

	upsertStmt, err := tx.PrepareContext(ctx, edgeTrafficUpsertSQL("edge_traffic_hourly", "hour_unix"))
	if err != nil {
		return err
	}
	defer func() { _ = upsertStmt.Close() }()

	dirtyDays := map[int64]bool{}
	for _, delta := range buckets {
		if delta.ServiceID == "" || delta.EnvironmentID == "" || delta.Hour.IsZero() {
			return core.ErrInvalid
		}
		hourUnix := delta.Hour.UTC().Truncate(time.Hour).Unix()
		row := selStmt.QueryRowContext(ctx, delta.ServiceID, delta.EnvironmentID, hourUnix)
		existing, err := scanEdgeTrafficRow(row, orgID, delta.ServiceID, delta.EnvironmentID)
		var merged core.EdgeTrafficBucket
		switch {
		case err == nil:
			merged = core.MergeEdgeTrafficBucket(existing, delta)
		case errors.Is(err, sql.ErrNoRows):
			merged = core.MergeEdgeTrafficBucket(core.EdgeTrafficBucket{
				OrgID:         orgID,
				ServiceID:     delta.ServiceID,
				EnvironmentID: delta.EnvironmentID,
				Hour:          time.Unix(hourUnix, 0).UTC(),
			}, delta)
		default:
			return err
		}
		if err := execEdgeTrafficUpsertStmt(ctx, upsertStmt.ExecContext, merged, hourUnix); err != nil {
			return err
		}
		if day := (hourUnix / daySec) * daySec; day < todaySec && day >= prunedBefore {
			dirtyDays[day] = true
		}
	}
	for d := range dirtyDays {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('edge_daily', ?)`, d); err != nil {
			return err
		}
	}
	return nil
}

// MergeEdgeTraffic merges hourly edge traffic deltas into <org>/hot.db.
func (s *Store) MergeEdgeTraffic(ctx context.Context, orgID, orgSlug string, buckets []core.EdgeTrafficBucket) error {
	if len(buckets) == 0 {
		return nil
	}
	now := s.now()
	todaySec := utcDayStart(now)
	return s.WithOrgHot(ctx, orgID, orgSlug, true, func(db *sql.DB) error {
		prunedBefore := loadWatermark(ctx, db, "edge_daily_pruned_before")
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		if err := mergeEdgeTrafficTx(ctx, tx, orgID, buckets, todaySec, prunedBefore); err != nil {
			return err
		}
		return tx.Commit()
	})
}

const edgeBackfillDoneKey = "edge_backfill_done_v1"

// BackfillOrgEdgeTraffic atomically merges an organization's legacy hourly edge-traffic buckets
// at most once, guarding against double-counting if a backfill run fails partway and retries.
func (s *Store) BackfillOrgEdgeTraffic(ctx context.Context, orgID, orgSlug string, buckets []core.EdgeTrafficBucket, now time.Time) error {
	if len(buckets) == 0 {
		return nil
	}
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	todaySec := utcDayStart(now)
	return s.WithOrgHot(ctx, orgID, orgSlug, true, func(db *sql.DB) error {
		if loadWatermark(ctx, db, edgeBackfillDoneKey) > 0 {
			return nil
		}
		prunedBefore := loadWatermark(ctx, db, "edge_daily_pruned_before")
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		if err := mergeEdgeTrafficTx(ctx, tx, orgID, buckets, todaySec, prunedBefore); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO rollup_watermarks(dataset, watermark_ts, updated_at)
			VALUES (?, ?, ?) ON CONFLICT(dataset) DO UPDATE SET watermark_ts = excluded.watermark_ts, updated_at = excluded.updated_at`,
			edgeBackfillDoneKey, now.Unix(), now.Unix()); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// EdgeTrafficHourly queries persisted hourly buckets from <org>/hot.db.
func (s *Store) EdgeTrafficHourly(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time) ([]core.EdgeTrafficBucket, error) {
	var out []core.EdgeTrafficBucket
	err := s.WithOrgHot(ctx, orgID, orgSlug, false, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT hour_unix,`+edgeTrafficCols+`
			FROM edge_traffic_hourly
			WHERE service_id = ? AND environment_id = ? AND hour_unix >= ? AND hour_unix < ?
			ORDER BY hour_unix ASC`, serviceID, envID, from.UTC().Unix(), to.UTC().Unix())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			b, err := scanEdgeTrafficRow(rows, orgID, serviceID, envID)
			if err != nil {
				return err
			}
			out = append(out, b)
		}
		return rows.Err()
	})
	return out, err
}

// EdgeTrafficDaily queries warm daily rollups across stats-<YYYY>.db (up to 3 years) and
// folds any live/unrolled/dirty hourly buckets from hot.db so multi-year reports stay current.
func (s *Store) EdgeTrafficDaily(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time) ([]core.EdgeTrafficBucket, error) {
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return nil, err
	}
	defer release()
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	now := s.now()
	fromDay := utcDayStart(from)
	toDay := utcDayStart(to)
	if to.UTC().Unix() > toDay {
		toDay += daySec
	}

	byDay := map[int64]core.EdgeTrafficBucket{}
	var missingYears []int
	for _, y := range YearRange(from, to) {
		ydb, err := h.getYearDB(ctx, y, false, now)
		if err != nil {
			return nil, err
		}
		if ydb == nil {
			missingYears = append(missingYears, y)
			continue
		}
		rows, err := ydb.QueryContext(ctx, `SELECT day_utc,`+edgeTrafficCols+`
			FROM edge_traffic_daily
			WHERE service_id = ? AND environment_id = ? AND day_utc >= ? AND day_utc < ?
			ORDER BY day_utc ASC`, serviceID, envID, fromDay, toDay)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			b, err := scanEdgeTrafficRow(rows, orgID, serviceID, envID)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			byDay[b.Hour.UTC().Unix()] = b
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	// Track days covered by warm yearly shards separately from byDay so unbacked past days
	// (e.g. evicted shards or sealed late arrivals) fold ALL 24 hours from hot.db instead of
	// stopping after hour 1.
	warmCovered := make(map[int64]bool, len(byDay))
	for d := range byDay {
		warmCovered[d] = true
	}

	// Fold unrolled / dirty / current-day hours from hot.db, pushing watermark + dirty-day
	// + missing-shard bounds into SQL so multi-month queries skip already-rolled-up hot rows.
	hdb, err := h.getHotReadDB(ctx, now)
	if err != nil {
		return nil, err
	}
	if hdb != nil {
		watermark := loadWatermark(ctx, hdb, "edge_daily")
		dirty := loadDirtyDays(ctx, hdb, "edge_daily")
		for d := range dirty {
			delete(byDay, d)
			delete(warmCovered, d)
		}
		ranges := hotScanRanges(fromDay, toDay, watermark, dirty, missingYears)
		if len(ranges) > 0 {
			var q strings.Builder
			q.WriteString(`SELECT hour_unix,` + edgeTrafficCols + `
				FROM edge_traffic_hourly
				WHERE service_id = ? AND environment_id = ? AND (`)
			args := []any{serviceID, envID}
			args = appendSecRangeClause(&q, "hour_unix", ranges, args)
			q.WriteString(`) ORDER BY hour_unix ASC`)
			rows, err := hdb.QueryContext(ctx, q.String(), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				hb, err := scanEdgeTrafficRow(rows, orgID, serviceID, envID)
				if err != nil {
					_ = rows.Close()
					return nil, err
				}
				day := (hb.Hour.UTC().Unix() / daySec) * daySec
				if warmCovered[day] && day < watermark && !dirty[day] {
					continue
				}
				hb.Hour = time.Unix(day, 0).UTC()
				if cur, exists := byDay[day]; exists {
					byDay[day] = core.MergeEdgeTrafficBucket(cur, hb)
				} else {
					byDay[day] = hb
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, err
			}
			_ = rows.Close()
		}
	}

	keys := make([]int64, 0, len(byDay))
	for d := range byDay {
		keys = append(keys, d)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	out := make([]core.EdgeTrafficBucket, 0, len(keys))
	for _, d := range keys {
		out = append(out, byDay[d])
	}
	return out, nil
}

type secRange struct{ lo, hi int64 }

// hotScanRanges computes coalesced [lo, hi) UTC-second intervals within [fromDay, toDay) that
// must be scanned from hot tables: unrolled days >= watermark, dirty days < watermark, and any
// queried year missing a warm yearly shard.
func hotScanRanges(fromDay, toDay, watermark int64, dirty map[int64]bool, missingYears []int) []secRange {
	if fromDay >= toDay {
		return nil
	}
	var ranges []secRange
	hotStart := max(fromDay, watermark)
	if hotStart < toDay {
		ranges = append(ranges, secRange{lo: hotStart, hi: toDay})
	}
	for d := range dirty {
		if d >= fromDay && d < hotStart && d < toDay {
			ranges = append(ranges, secRange{lo: d, hi: min(d+daySec, toDay)})
		}
	}
	for _, y := range missingYears {
		yStart := time.Date(y, time.January, 1, 0, 0, 0, 0, time.UTC).Unix()
		yEnd := time.Date(y+1, time.January, 1, 0, 0, 0, 0, time.UTC).Unix()
		lo := max(fromDay, yStart)
		hi := min(hotStart, min(toDay, yEnd))
		if lo < hi {
			ranges = append(ranges, secRange{lo: lo, hi: hi})
		}
	}
	if len(ranges) <= 1 {
		return ranges
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].lo != ranges[j].lo {
			return ranges[i].lo < ranges[j].lo
		}
		return ranges[i].hi < ranges[j].hi
	})
	merged := ranges[:1]
	for _, r := range ranges[1:] {
		last := &merged[len(merged)-1]
		if r.lo <= last.hi {
			if r.hi > last.hi {
				last.hi = r.hi
			}
		} else {
			merged = append(merged, r)
		}
	}
	return merged
}

func appendSecRangeClause(q *strings.Builder, col string, ranges []secRange, args []any) []any {
	for i, rg := range ranges {
		if i > 0 {
			q.WriteString(` OR `)
		}
		q.WriteString(`(`)
		q.WriteString(col)
		q.WriteString(` >= ? AND `)
		q.WriteString(col)
		q.WriteString(` < ?)`)
		args = append(args, rg.lo, rg.hi)
	}
	return args
}

// RollupEdgeTrafficDaily rolls all completed UTC days from hot.db edge_traffic_hourly into
// yearly warm stats-<YYYY>.db edge_traffic_daily shards.
func (s *Store) RollupEdgeTrafficDaily(ctx context.Context, orgID, orgSlug string, now time.Time) error {
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return err
	}
	defer release()
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	return h.rollupEdgeTrafficDailyLocked(ctx, now)
}

func (h *orgHandle) rollupEdgeTrafficDailyLocked(ctx context.Context, now time.Time) error {
	hdb, err := h.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}
	todaySec := utcDayStart(now)
	watermark := loadWatermark(ctx, hdb, "edge_daily")
	prunedBefore := loadWatermark(ctx, hdb, "edge_daily_pruned_before")
	daysSet := map[int64]bool{}

	rows, err := hdb.QueryContext(ctx, `SELECT DISTINCT (hour_unix / 86400) * 86400
		FROM edge_traffic_hourly WHERE hour_unix >= ? AND hour_unix < ?`, max(watermark, prunedBefore), todaySec)
	if err != nil {
		return err
	}
	for rows.Next() {
		var d int64
		if err := rows.Scan(&d); err != nil {
			_ = rows.Close()
			return err
		}
		daysSet[d] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	existingDirty := loadDirtyDays(ctx, hdb, "edge_daily")
	for d := range existingDirty {
		if d < prunedBefore {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'edge_daily' AND day_utc = ?`, d)
			delete(existingDirty, d)
			continue
		}
		if d < todaySec {
			daysSet[d] = true
		}
	}

	if len(daysSet) == 0 {
		if watermark < todaySec {
			return saveWatermark(ctx, hdb, "edge_daily", todaySec, now)
		}
		return nil
	}

	days := make([]int64, 0, len(daysSet))
	for d := range daysSet {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })

	type svcEnv struct{ svc, env string }
	for _, day := range days {
		year := time.Unix(day, 0).UTC().Year()
		ydb, err := h.getYearDB(ctx, year, true, now)
		if errors.Is(err, ErrShardSealed) {
			// Preserve the dirty marker while day remains inside hot retention so EdgeTrafficDaily
			// folds late-arriving sealed-year hours from hot.db until hot pruning passes day.
			if !existingDirty[day] {
				_, _ = hdb.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('edge_daily', ?)`, day)
			}
			continue
		}
		if err != nil {
			return err
		}

		r, err := hdb.QueryContext(ctx, `SELECT service_id, environment_id, hour_unix,`+edgeTrafficCols+`
			FROM edge_traffic_hourly WHERE hour_unix >= ? AND hour_unix < ? ORDER BY hour_unix ASC`, day, day+daySec)
		if err != nil {
			return err
		}
		merged := map[svcEnv]core.EdgeTrafficBucket{}
		for r.Next() {
			var svcID, envID string
			var tsSec int64
			var b core.EdgeTrafficBucket
			var pagesJSON, brokenJSON, refsJSON, codesJSON, probesJSON, assetsJSON, nodesJSON string
			if err := r.Scan(
				&svcID, &envID, &tsSec,
				&b.Requests, &b.Pages, &b.Errors, &b.Bytes,
				&b.Status2xx, &b.Status3xx, &b.Status4xx, &b.Status5xx,
				&b.APIRequests, &b.BotRequests, &b.MonitorRequests, &b.PrefetchRequests,
				&b.AssetRequests, &b.AssetBytes, &b.ProbeRequests,
				&b.VisitorHLL,
				&pagesJSON, &b.TopPagesOther,
				&brokenJSON, &b.BrokenLinksOther,
				&refsJSON, &b.TopReferrersOther,
				&codesJSON, &b.StatusCodesOther,
				&probesJSON, &b.TopProbesOther,
				&assetsJSON, &b.TopAssetsOtherRequests, &b.TopAssetsOtherBytes,
				&nodesJSON,
			); err != nil {
				_ = r.Close()
				return err
			}
			b.OrgID, b.ServiceID, b.EnvironmentID = h.orgID, svcID, envID
			b.Hour = time.Unix(day, 0).UTC()
			_ = json.Unmarshal([]byte(pagesJSON), &b.TopPages)
			_ = json.Unmarshal([]byte(brokenJSON), &b.BrokenLinks)
			_ = json.Unmarshal([]byte(refsJSON), &b.TopReferrers)
			_ = json.Unmarshal([]byte(codesJSON), &b.StatusCodes)
			_ = json.Unmarshal([]byte(probesJSON), &b.TopProbes)
			_ = json.Unmarshal([]byte(assetsJSON), &b.TopAssets)
			_ = json.Unmarshal([]byte(nodesJSON), &b.IngressNodes)

			k := svcEnv{svc: svcID, env: envID}
			if cur, exists := merged[k]; exists {
				merged[k] = core.MergeEdgeTrafficBucket(cur, b)
			} else {
				merged[k] = b
			}
		}
		if err := r.Err(); err != nil {
			_ = r.Close()
			return err
		}
		_ = r.Close()

		if len(merged) == 0 {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'edge_daily' AND day_utc = ?`, day)
			continue
		}

		tx, err := ydb.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM edge_traffic_daily WHERE day_utc = ?`, day); err != nil {
			_ = tx.Rollback()
			return err
		}
		upsertStmt, err := tx.PrepareContext(ctx, edgeTrafficUpsertSQL("edge_traffic_daily", "day_utc"))
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		for _, b := range merged {
			if err := execEdgeTrafficUpsertStmt(ctx, upsertStmt.ExecContext, b, day); err != nil {
				_ = upsertStmt.Close()
				_ = tx.Rollback()
				return err
			}
		}
		_ = upsertStmt.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'edge_daily' AND day_utc = ?`, day)
	}

	return saveWatermark(ctx, hdb, "edge_daily", todaySec, now)
}

// PruneEdgeTraffic deletes hot hourly edge traffic rows older than hotRetentionDays, strictly
// never deleting rows past the edge_daily rollup watermark (Rollup-Before-Prune).
func (s *Store) PruneEdgeTraffic(ctx context.Context, orgID, orgSlug string, hotRetentionDays int, now time.Time) error {
	return s.pruneEdgeTraffic(ctx, orgID, orgSlug, hotRetentionDays, now, true)
}

func (s *Store) pruneEdgeTraffic(ctx context.Context, orgID, orgSlug string, hotRetentionDays int, now time.Time, reclaim bool) error {
	if hotRetentionDays <= 0 {
		hotRetentionDays = core.TelemetryDefaultEdgeHotDays
	}
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return err
	}
	defer release()
	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	if err := h.rollupEdgeTrafficDailyLocked(ctx, now); err != nil {
		return err
	}
	hdb, err := h.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}
	watermark := loadWatermark(ctx, hdb, "edge_daily")
	cutoff := now.Add(-time.Duration(hotRetentionDays) * 24 * time.Hour).Unix()
	if watermark > 0 && cutoff > watermark {
		cutoff = watermark
	}
	if watermark == 0 {
		return nil
	}
	if err := advanceWatermark(ctx, hdb, "edge_daily_pruned_before", cutoff, now); err != nil {
		return err
	}
	if _, err := deleteInChunksYielding(ctx, &h.writeMu, hdb,
		`DELETE FROM edge_traffic_hourly WHERE rowid IN (SELECT rowid FROM edge_traffic_hourly WHERE hour_unix < ? LIMIT ?)`,
		cutoff, telemetryPruneChunk); err != nil {
		return err
	}
	_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'edge_daily' AND day_utc < ?`, cutoff)
	if reclaim {
		ReclaimDB(ctx, hdb)
	}
	return nil
}

func loadDirtyHours(ctx context.Context, db *sql.DB, dataset string) map[int64]bool {
	out := map[int64]bool{}
	rows, err := db.QueryContext(ctx, `SELECT hour_utc FROM dirty_hours WHERE dataset = ?`, dataset)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var hr int64
		if rows.Scan(&hr) == nil {
			out[hr] = true
		}
	}
	return out
}

func loadWatermark(ctx context.Context, db *sql.DB, dataset string) int64 {
	var ts int64
	if err := db.QueryRowContext(ctx, `SELECT watermark_ts FROM rollup_watermarks WHERE dataset = ?`, dataset).Scan(&ts); err != nil {
		return 0
	}
	return ts
}

// advanceWatermark records that rows before ts are being pruned. It comes before the delete, which
// gives up the write lock between chunks and may be cut short: a day that is only partly deleted
// must never be rolled up again from what is left.
func advanceWatermark(ctx context.Context, db *sql.DB, dataset string, ts int64, now time.Time) error {
	if ts <= loadWatermark(ctx, db, dataset) {
		return nil
	}
	return saveWatermark(ctx, db, dataset, ts, now)
}

func saveWatermark(ctx context.Context, db *sql.DB, dataset string, ts int64, now time.Time) error {
	_, err := db.ExecContext(ctx, `INSERT INTO rollup_watermarks(dataset, watermark_ts, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(dataset) DO UPDATE SET watermark_ts = excluded.watermark_ts, updated_at = excluded.updated_at`,
		dataset, ts, now.Unix())
	return err
}

func loadDirtyDays(ctx context.Context, db *sql.DB, dataset string) map[int64]bool {
	out := map[int64]bool{}
	rows, err := db.QueryContext(ctx, `SELECT day_utc FROM dirty_days WHERE dataset = ?`, dataset)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var d int64
		if rows.Scan(&d) == nil {
			out[d] = true
		}
	}
	return out
}
