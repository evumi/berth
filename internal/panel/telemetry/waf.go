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

// AddWAFEvents persists raw redacted WAF events into <org>/hot.db.
func (s *Store) AddWAFEvents(ctx context.Context, orgID, orgSlug string, events []core.WAFEvent) error {
	if len(events) == 0 {
		return nil
	}
	if len(events) > 700 {
		return core.ErrInvalid
	}
	todaySec := utcDayStart(s.now())
	return s.WithOrgHot(ctx, orgID, orgSlug, true, func(db *sql.DB) error {
		prunedBefore := loadWatermark(ctx, db, "waf_daily_pruned_before")
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		insStmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO waf_events(
			id, project_id, environment_id, service_id, at, action, request_id, event)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = insStmt.Close() }()

		dirty := map[int64]bool{}
		for _, e := range events {
			if e.OrgID != "" && e.OrgID != orgID {
				return core.ErrNotFound
			}
			b, err := json.Marshal(e)
			if err != nil {
				return err
			}
			if len(b) > 8192 {
				return core.ErrInvalid
			}
			if _, err := insStmt.ExecContext(ctx,
				e.ID, e.ProjectID, e.EnvironmentID, e.ServiceID, e.At.UTC().UnixNano(), e.Action, e.RequestID, b); err != nil {
				return err
			}
			if d := utcDayStart(e.At); d < todaySec && d >= prunedBefore {
				dirty[d] = true
			}
		}
		for d := range dirty {
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('waf_daily', ?)`, d)
		}
		return tx.Commit()
	})
}

// WAFEvents lists filtered hot WAF events from <org>/hot.db (matching OrgStore.WAFEvents).
func (s *Store) WAFEvents(ctx context.Context, orgID, orgSlug string, f core.WAFEventFilter) ([]core.WAFEvent, error) {
	out := []core.WAFEvent{}
	err := s.WithOrgHot(ctx, orgID, orgSlug, false, func(db *sql.DB) error {
		var q strings.Builder
		q.WriteString(`SELECT event FROM waf_events WHERE project_id = ?`)
		args := []any{f.ProjectID}
		for _, v := range []struct{ col, val string }{
			{"environment_id", f.EnvironmentID},
			{"service_id", f.ServiceID},
			{"action", f.Action},
			{"request_id", f.RequestID},
		} {
			if v.val != "" {
				q.WriteString(" AND " + v.col + " = ?")
				args = append(args, v.val)
			}
		}
		if f.Before != "" {
			q.WriteString(" AND id < ?")
			args = append(args, f.Before)
		}
		if f.RuleID > 0 {
			q.WriteString(` AND EXISTS (SELECT 1 FROM json_each(event, '$.matches') WHERE json_extract(value, '$.rule_id') = ?)`)
			args = append(args, f.RuleID)
		}
		q.WriteString(" ORDER BY id DESC LIMIT ?")
		args = append(args, min(max(f.Limit, 1), 200))

		rows, err := db.QueryContext(ctx, q.String(), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b []byte
			if err := rows.Scan(&b); err != nil {
				return err
			}
			var e core.WAFEvent
			if err := json.Unmarshal(b, &e); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	return out, err
}

// WAFStats returns total/blocked/logged hot counts for a project, of events and of the requests
// they merged.
func (s *Store) WAFStats(ctx context.Context, orgID, orgSlug, projectID string) (core.WAFStats, error) {
	var v core.WAFStats
	err := s.WithOrgHot(ctx, orgID, orgSlug, false, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*),
			coalesce(sum(CASE WHEN action='block' THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN action='log' THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN action='block' THEN max(coalesce(json_extract(CAST(event AS TEXT), '$.count'), 1), 1) ELSE 0 END), 0),
			coalesce(sum(CASE WHEN action='log' THEN max(coalesce(json_extract(CAST(event AS TEXT), '$.count'), 1), 1) ELSE 0 END), 0)
			FROM waf_events WHERE project_id = ?`, projectID).Scan(&v.Total, &v.Blocked, &v.Logged, &v.BlockedRequests, &v.LoggedRequests)
	})
	return v, err
}

// WAFDailyTrend returns up to 3 years of daily WAF counts from warm stats-<YYYY>.db shards
// merged with live unrolled days from hot.db waf_events.
func (s *Store) WAFDailyTrend(ctx context.Context, orgID, orgSlug, projectID, serviceID, envID string, from, to time.Time) ([]core.WAFDailyStat, error) {
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return []core.WAFDailyStat{}, err
	}
	defer release()
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	now := s.now()
	fromDay := max(int64(0), utcDayStart(from))
	toDay := max(fromDay, utcDayStart(to)+daySec)

	type key struct {
		day     int64
		proj    string
		svc     string
		env     string
		action  string
		ruleID  int
	}
	counts := map[key]int64{}
	coveredDays := map[int64]bool{}

	for _, y := range YearRange(from, to) {
		ydb, err := h.getYearDB(ctx, y, false, now)
		if err != nil {
			return nil, err
		}
		if ydb == nil {
			continue
		}
		var q strings.Builder
		q.WriteString(`SELECT day_utc, project_id, service_id, environment_id, action, rule_id, count
			FROM waf_daily_stats WHERE project_id = ? AND day_utc >= ? AND day_utc < ?`)
		args := []any{projectID, fromDay, toDay}
		if serviceID != "" {
			q.WriteString(` AND service_id = ?`)
			args = append(args, serviceID)
		}
		if envID != "" {
			q.WriteString(` AND environment_id = ?`)
			args = append(args, envID)
		}
		rows, err := ydb.QueryContext(ctx, q.String(), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k key
			var c int64
			if err := rows.Scan(&k.day, &k.proj, &k.svc, &k.env, &k.action, &k.ruleID, &c); err != nil {
				_ = rows.Close()
				return nil, err
			}
			counts[k] = c
			coveredDays[k.day] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	// Fold live/unrolled/dirty hot WAF events.
	hdb, err := h.getHotReadDB(ctx, now)
	if err != nil {
		return nil, err
	}
	if hdb != nil {
		wm := loadWatermark(ctx, hdb, "waf_daily")
		dirty := loadDirtyDays(ctx, hdb, "waf_daily")
		for k := range counts {
			if dirty[k.day] {
				delete(counts, k)
			}
		}
		for d := range dirty {
			delete(coveredDays, d)
		}

		// Push watermark and dirty-day filters into SQL so 3-year queries never scan
		// already-rolled-up hot WAF event blobs.
		type timeRange struct{ lo, hi int64 }
		var ranges []timeRange
		hotStart := max(fromDay, wm)
		if hotStart < toDay {
			ranges = append(ranges, timeRange{lo: hotStart, hi: toDay})
		}
		for d := range dirty {
			if d >= fromDay && d < toDay && d < hotStart {
				ranges = append(ranges, timeRange{lo: d, hi: min(d+daySec, toDay)})
			}
		}

		if len(ranges) > 0 {
			var q strings.Builder
			q.WriteString(`SELECT project_id, service_id, environment_id, at, action, event
				FROM waf_events WHERE project_id = ? AND (`)
			args := []any{projectID}
			for i, rg := range ranges {
				if i > 0 {
					q.WriteString(` OR `)
				}
				q.WriteString(`(at >= ? AND at < ?)`)
				args = append(args, rg.lo*1e9, rg.hi*1e9)
			}
			q.WriteString(`)`)
			if serviceID != "" {
				q.WriteString(` AND service_id = ?`)
				args = append(args, serviceID)
			}
			if envID != "" {
				q.WriteString(` AND environment_id = ?`)
				args = append(args, envID)
			}
			rows, err := hdb.QueryContext(ctx, q.String(), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var proj, svc, env, action string
				var atNS int64
				var raw []byte
				if err := rows.Scan(&proj, &svc, &env, &atNS, &action, &raw); err != nil {
					_ = rows.Close()
					return nil, err
				}
				day := (atNS / 1e9 / daySec) * daySec
				if coveredDays[day] && day < wm && !dirty[day] {
					continue
				}
				counts[key{day: day, proj: proj, svc: svc, env: env, action: action, ruleID: 0}]++
				var ev core.WAFEvent
				if json.Unmarshal(raw, &ev) == nil {
					seenRules := map[int]bool{}
					for _, m := range ev.Matches {
						if m.RuleID > 0 && !seenRules[m.RuleID] {
							seenRules[m.RuleID] = true
							counts[key{day: day, proj: proj, svc: svc, env: env, action: action, ruleID: m.RuleID}]++
						}
					}
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, err
			}
			_ = rows.Close()
		}
	}

	out := make([]core.WAFDailyStat, 0, len(counts))
	for k, c := range counts {
		out = append(out, core.WAFDailyStat{
			Day:           time.Unix(k.day, 0).UTC(),
			ProjectID:     k.proj,
			ServiceID:     k.svc,
			EnvironmentID: k.env,
			Action:        k.action,
			RuleID:        k.ruleID,
			Count:         c,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Day.Equal(out[j].Day) {
			return out[i].Day.Before(out[j].Day)
		}
		if out[i].ServiceID != out[j].ServiceID {
			return out[i].ServiceID < out[j].ServiceID
		}
		if out[i].Action != out[j].Action {
			return out[i].Action < out[j].Action
		}
		return out[i].RuleID < out[j].RuleID
	})
	return out, nil
}

// RollupWAFDaily rolls completed UTC days of hot waf_events into yearly stats-<YYYY>.db waf_daily_stats.
func (s *Store) RollupWAFDaily(ctx context.Context, orgID, orgSlug string, now time.Time) error {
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
	return h.rollupWAFDailyLocked(ctx, now)
}

func (h *orgHandle) rollupWAFDailyLocked(ctx context.Context, now time.Time) error {
	hdb, err := h.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}
	todaySec := utcDayStart(now)
	wm := loadWatermark(ctx, hdb, "waf_daily")
	prunedBefore := loadWatermark(ctx, hdb, "waf_daily_pruned_before")
	daysSet := map[int64]bool{}

	rows, err := hdb.QueryContext(ctx, `SELECT DISTINCT (at / 86400000000000) * 86400
		FROM waf_events WHERE at >= ? AND at < ?`, max(wm, prunedBefore)*1e9, todaySec*1e9)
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

	for d := range loadDirtyDays(ctx, hdb, "waf_daily") {
		if d < prunedBefore {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'waf_daily' AND day_utc = ?`, d)
			continue
		}
		if d < todaySec {
			daysSet[d] = true
		}
	}
	if len(daysSet) == 0 {
		if wm < todaySec {
			return saveWatermark(ctx, hdb, "waf_daily", todaySec, now)
		}
		return nil
	}

	days := make([]int64, 0, len(daysSet))
	for d := range daysSet {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })

	type key struct {
		proj, svc, env, action string
		ruleID                 int
	}
	for _, day := range days {
		year := time.Unix(day, 0).UTC().Year()
		ydb, err := h.getYearDB(ctx, year, true, now)
		if errors.Is(err, ErrShardSealed) {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'waf_daily' AND day_utc = ?`, day)
			continue
		}
		if err != nil {
			return err
		}

		r, err := hdb.QueryContext(ctx, `SELECT project_id, service_id, environment_id, action, event
			FROM waf_events WHERE at >= ? AND at < ?`, day*1e9, (day+daySec)*1e9)
		if err != nil {
			return err
		}
		counts := map[key]int64{}
		for r.Next() {
			var proj, svc, env, action string
			var raw []byte
			if err := r.Scan(&proj, &svc, &env, &action, &raw); err != nil {
				_ = r.Close()
				return err
			}
			counts[key{proj: proj, svc: svc, env: env, action: action, ruleID: 0}]++
			var ev core.WAFEvent
			if json.Unmarshal(raw, &ev) == nil {
				seen := map[int]bool{}
				for _, m := range ev.Matches {
					if m.RuleID > 0 && !seen[m.RuleID] {
						seen[m.RuleID] = true
						counts[key{proj: proj, svc: svc, env: env, action: action, ruleID: m.RuleID}]++
					}
				}
			}
		}
		if err := r.Err(); err != nil {
			_ = r.Close()
			return err
		}
		_ = r.Close()

		if len(counts) > 0 {
			tx, err := ydb.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM waf_daily_stats WHERE day_utc = ?`, day); err != nil {
				_ = tx.Rollback()
				return err
			}
			insStmt, err := tx.PrepareContext(ctx, `INSERT INTO waf_daily_stats(
				project_id, service_id, environment_id, day_utc, action, rule_id, count)
				VALUES (?, ?, ?, ?, ?, ?, ?)`)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			for k, c := range counts {
				if _, err := insStmt.ExecContext(ctx,
					k.proj, k.svc, k.env, day, k.action, k.ruleID, c); err != nil {
					_ = insStmt.Close()
					_ = tx.Rollback()
					return err
				}
			}
			_ = insStmt.Close()
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'waf_daily' AND day_utc = ?`, day)
	}
	return saveWatermark(ctx, hdb, "waf_daily", todaySec, now)
}

// PruneWAFEvents rolls up daily WAF stats first, then deletes hot WAF events older than `before`
// (and enforces the 100k per-org hot row cap). When pausePrune is true, neither time-based nor
// row-cap deletion may drop rows at or after coldWatermarkSec (or any rows when coldWatermarkSec <= 0),
// preserving the Archive-Before-Prune compliance invariant.
func (s *Store) PruneWAFEvents(ctx context.Context, orgID, orgSlug string, before time.Time, coldWatermarkSec int64, pausePrune bool, now time.Time) error {
	return s.pruneWAFEvents(ctx, orgID, orgSlug, before, coldWatermarkSec, pausePrune, now, true)
}

func (s *Store) pruneWAFEvents(ctx context.Context, orgID, orgSlug string, before time.Time, coldWatermarkSec int64, pausePrune bool, now time.Time, reclaim bool) error {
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

	if err := h.rollupWAFDailyLocked(ctx, now); err != nil {
		return err
	}
	hdb, err := h.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}
	wm := loadWatermark(ctx, hdb, "waf_daily")
	if wm <= 0 {
		return nil
	}
	cutoffSec := before.UTC().Unix()
	if cutoffSec > wm {
		cutoffSec = wm
	}
	var capBoundSec int64
	if pausePrune {
		if coldWatermarkSec <= 0 {
			return nil
		}
		capBoundSec = min(wm, coldWatermarkSec)
		if cutoffSec > capBoundSec {
			cutoffSec = capBoundSec
		}
	} else {
		if coldWatermarkSec > 0 && cutoffSec > coldWatermarkSec {
			cutoffSec = coldWatermarkSec
		}
		// Bound the 100k row cap to already-rolled days (< wm) so unrolled current-day events
		// are never dropped before rollupWAFDailyLocked summarizes them.
		capBoundSec = wm
	}

	// The 100k row cap may reach past the age cutoff.
	var capCutoffID string
	err = hdb.QueryRowContext(ctx, `SELECT id FROM waf_events ORDER BY id DESC LIMIT 1 OFFSET 100000`).Scan(&capCutoffID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var maxDeletedNS int64
	if err := hdb.QueryRowContext(ctx, `SELECT COALESCE(MAX(at), 0) FROM waf_events WHERE at < ?`, cutoffSec*1e9).Scan(&maxDeletedNS); err != nil {
		return err
	}
	if capCutoffID != "" {
		var capMaxNS int64
		if err := hdb.QueryRowContext(ctx, `SELECT COALESCE(MAX(at), 0) FROM waf_events WHERE id <= ? AND at < ?`, capCutoffID, capBoundSec*1e9).Scan(&capMaxNS); err != nil {
			return err
		}
		maxDeletedNS = max(maxDeletedNS, capMaxNS)
	}
	prunedSec := cutoffSec
	if maxDeletedNS > 0 && maxDeletedNS/1e9+1 > prunedSec {
		prunedSec = min(maxDeletedNS/1e9+1, wm)
	}
	if err := advanceWatermark(ctx, hdb, "waf_daily_pruned_before", prunedSec, now); err != nil {
		return err
	}
	if _, err := deleteInChunksYielding(ctx, &h.writeMu, hdb,
		`DELETE FROM waf_events WHERE id IN (SELECT id FROM waf_events WHERE at < ? LIMIT ?)`,
		cutoffSec*1e9, telemetryPruneChunk); err != nil {
		return err
	}
	if capCutoffID != "" {
		if _, err := deleteInChunksYielding(ctx, &h.writeMu, hdb,
			`DELETE FROM waf_events WHERE id IN (SELECT id FROM waf_events WHERE id <= ? AND at < ? LIMIT ?)`,
			capCutoffID, capBoundSec*1e9, telemetryPruneChunk); err != nil {
			return err
		}
	}
	if reclaim {
		ReclaimDB(ctx, hdb)
	}
	return nil
}

// ExportWAFEventsInRange streams raw WAF events in [fromSec, toSec) for Phase 4 cold Parquet
// archival. Reads run in 256-row chunks from the reader pool and release writeMu.RLock() before
// invoking fn so Parquet/Zstd/encryption I/O never blocks concurrent org writes.
func (s *Store) ExportWAFEventsInRange(ctx context.Context, orgID, orgSlug string, fromSec, toSec int64, fn func(core.WAFEvent) error) error {
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return err
	}
	defer release()

	const batchSize = 256
	fromNS := fromSec * 1e9
	toNS := toSec * 1e9
	var (
		hasCursor bool
		lastAt    int64
		lastID    string
	)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		batch, err := func() ([]core.WAFEvent, error) {
			h.writeMu.RLock()
			defer h.writeMu.RUnlock()
			rdb, err := h.getHotReadDB(ctx, s.now())
			if err != nil || rdb == nil {
				return nil, err
			}
			var rows *sql.Rows
			if !hasCursor {
				rows, err = rdb.QueryContext(ctx, `SELECT at, id, event FROM waf_events
					WHERE at >= ? AND at < ?
					ORDER BY at ASC, id ASC LIMIT ?`, fromNS, toNS, batchSize)
			} else {
				rows, err = rdb.QueryContext(ctx, `SELECT at, id, event FROM waf_events
					WHERE at >= ? AND at < ? AND (at > ? OR (at = ? AND id > ?))
					ORDER BY at ASC, id ASC LIMIT ?`, lastAt, toNS, lastAt, lastAt, lastID, batchSize)
			}
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			out := make([]core.WAFEvent, 0, batchSize)
			for rows.Next() {
				var atNS int64
				var id string
				var raw []byte
				if err := rows.Scan(&atNS, &id, &raw); err != nil {
					return nil, err
				}
				var e core.WAFEvent
				if err := json.Unmarshal(raw, &e); err != nil {
					return nil, err
				}
				lastAt = atNS
				lastID = id
				hasCursor = true
				out = append(out, e)
			}
			return out, rows.Err()
		}()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, ev := range batch {
			if err := fn(ev); err != nil {
				return err
			}
		}
		if len(batch) < batchSize {
			return nil
		}
	}
}

// WAFEventDaysBefore returns sorted distinct UTC day timestamps (< beforeDaySec) currently present in hot waf_events.
func (s *Store) WAFEventDaysBefore(ctx context.Context, orgID, orgSlug string, minDaySec, beforeDaySec int64) ([]int64, error) {
	var days []int64
	err := s.WithOrgHot(ctx, orgID, orgSlug, false, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT DISTINCT (at / 86400000000000) * 86400
			FROM waf_events WHERE at >= ? AND at < ? ORDER BY 1 ASC`, minDaySec*1e9, beforeDaySec*1e9)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d int64
			if err := rows.Scan(&d); err != nil {
				return err
			}
			days = append(days, d)
		}
		return rows.Err()
	})
	return days, err
}
