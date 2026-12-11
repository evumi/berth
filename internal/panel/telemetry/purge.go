package telemetry

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

func dedupNonEmpty(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// DeleteServiceData purges all hot and warm telemetry rows (including sealed past-year
// stats-<YYYY>.db shards) belonging to serviceID within orgSlug.
func (s *Store) DeleteServiceData(ctx context.Context, orgID, orgSlug, serviceID string) error {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID == "" {
		return nil
	}
	return s.deleteScopeData(ctx, orgID, orgSlug, "", []string{serviceID})
}

// DeleteProjectData purges all hot and warm telemetry rows (including sealed past-year
// stats-<YYYY>.db shards) belonging to projectID and its serviceIDs within orgSlug.
func (s *Store) DeleteProjectData(ctx context.Context, orgID, orgSlug, projectID string, serviceIDs []string) error {
	projectID = strings.TrimSpace(projectID)
	svcs := dedupNonEmpty(serviceIDs)
	if projectID == "" && len(svcs) == 0 {
		return nil
	}
	return s.deleteScopeData(ctx, orgID, orgSlug, projectID, svcs)
}

func (s *Store) deleteScopeData(ctx context.Context, orgID, orgSlug, projectID string, serviceIDs []string) error {
	if err := ValidateOrgSlug(orgSlug); err != nil {
		return err
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return err
	}
	defer release()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	var firstErr error
	recordErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}

	// 1. Purge hot.db if present.
	if fileExists(h.hotPath) {
		if hdb, err := h.getHotDB(ctx, false, s.now()); err != nil {
			recordErr(err)
		} else if hdb != nil {
			if err := purgeOrgHotDB(ctx, hdb, projectID, serviceIDs); err != nil {
				recordErr(err)
			} else {
				ReclaimDB(ctx, hdb)
			}
		}
	}

	// 2. Purge every yearly warm shard (both active and sealed 0400 shards).
	years, err := ListShardYears(h.dir)
	if err != nil {
		recordErr(err)
		return firstErr
	}
	for _, y := range years {
		path := filepath.Join(h.dir, YearFileName(y))
		meta, err := ReadShardMeta(ctx, path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				recordErr(err)
			}
			continue
		}
		expected := ShardMeta{
			Scope:     ScopeOrg,
			OrgID:     orgID,
			ShardKind: ShardKindStatsYear,
			ShardYear: y,
		}
		if err := matchShardMeta(meta, expected); err != nil {
			recordErr(err)
			continue
		}
		if meta.Sealed {
			h.dbMu.Lock()
			_ = h.closeYearLocked(y)
			h.dbMu.Unlock()
			err := PurgeSealedShard(
				ctx,
				path,
				expected,
				func(ctx context.Context, ro *sql.DB) (bool, error) {
					return orgYearHasScopeRows(ctx, ro, projectID, serviceIDs)
				},
				func(ctx context.Context, tx *sql.Tx) error {
					return purgeOrgYearTx(ctx, tx, projectID, serviceIDs)
				},
			)
			recordErr(err)
			continue
		}

		ydb, err := h.getYearDB(ctx, y, true, s.now())
		if err != nil {
			recordErr(err)
			continue
		}
		if ydb == nil {
			continue
		}
		tx, err := ydb.BeginTx(ctx, nil)
		if err != nil {
			recordErr(err)
			continue
		}
		if err := purgeOrgYearTx(ctx, tx, projectID, serviceIDs); err != nil {
			_ = tx.Rollback()
			recordErr(err)
			continue
		}
		if err := tx.Commit(); err != nil {
			recordErr(err)
			continue
		}
		ReclaimDB(ctx, ydb)
	}
	return firstErr
}

const purgeChunkSize = 500

func forEachPurgeChunk(ids []string, fn func(chunk []string) error) error {
	for start := 0; start < len(ids); start += purgeChunkSize {
		end := min(start+purgeChunkSize, len(ids))
		if err := fn(ids[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func purgeOrgHotDB(ctx context.Context, db *sql.DB, projectID string, serviceIDs []string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(serviceIDs) > 0 {
		if err := forEachPurgeChunk(serviceIDs, func(chunk []string) error {
			ph := sqlPlaceholders(len(chunk))
			args := toAnySlice(chunk)
			for _, tbl := range []string{
				"metrics_1m",
				"service_metrics_1h",
				"http_metrics_1m",
				"http_metrics_1h",
				"edge_traffic_hourly",
				"waf_events",
			} {
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+tbl+` WHERE service_id IN (`+ph+`)`, args...); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if projectID != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM waf_events WHERE project_id = ?`, projectID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func orgYearHasScopeRows(ctx context.Context, db *sql.DB, projectID string, serviceIDs []string) (bool, error) {
	if len(serviceIDs) > 0 {
		found := false
		if err := forEachPurgeChunk(serviceIDs, func(chunk []string) error {
			if found {
				return nil
			}
			ph := sqlPlaceholders(len(chunk))
			args := toAnySlice(chunk)
			for _, tbl := range []string{
				"edge_traffic_daily",
				"service_metrics_1d",
				"http_metrics_1d",
				"waf_daily_stats",
			} {
				var one int
				err := db.QueryRowContext(ctx, `SELECT 1 FROM `+tbl+` WHERE service_id IN (`+ph+`) LIMIT 1`, args...).Scan(&one)
				if err == nil {
					found = true
					return nil
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			return nil
		}); err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
	}
	if projectID != "" {
		var one int
		err := db.QueryRowContext(ctx, `SELECT 1 FROM waf_daily_stats WHERE project_id = ? LIMIT 1`, projectID).Scan(&one)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	return false, nil
}

func purgeOrgYearTx(ctx context.Context, tx *sql.Tx, projectID string, serviceIDs []string) error {
	if len(serviceIDs) > 0 {
		if err := forEachPurgeChunk(serviceIDs, func(chunk []string) error {
			ph := sqlPlaceholders(len(chunk))
			args := toAnySlice(chunk)
			for _, tbl := range []string{
				"edge_traffic_daily",
				"service_metrics_1d",
				"http_metrics_1d",
				"waf_daily_stats",
			} {
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+tbl+` WHERE service_id IN (`+ph+`)`, args...); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if projectID != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM waf_daily_stats WHERE project_id = ?`, projectID); err != nil {
			return err
		}
	}
	return nil
}
