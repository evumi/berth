package otelstore

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/evumi/berth/internal/panel/telemetry"
)

const purgeChunkSize = 500

func forEachChunk(ids []string, fn func(chunk []string) error) error {
	for start := 0; start < len(ids); start += purgeChunkSize {
		end := min(start+purgeChunkSize, len(ids))
		if err := fn(ids[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func dedupIDs(ids []string) []string {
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

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// DeleteServiceData purges all hot (traces.db, metrics.db) and warm (stats-<YYYY>.db, including
// sealed 0400 shards) OTel traces, spans, RED rollups, and error tracking data for serviceID.
func (s *Store) DeleteServiceData(ctx context.Context, orgID, orgSlug, serviceID string) error {
	serviceID = strings.TrimSpace(serviceID)
	if serviceID == "" {
		return nil
	}
	return s.deleteScopeData(ctx, orgID, orgSlug, "", []string{serviceID})
}

// DeleteProjectData purges all hot and warm OTel traces, spans, RED rollups, and error tracking
// data belonging to projectID and its serviceIDs.
func (s *Store) DeleteProjectData(ctx context.Context, orgID, orgSlug, projectID string, serviceIDs []string) error {
	projectID = strings.TrimSpace(projectID)
	svcs := dedupIDs(serviceIDs)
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

	// 1. Purge traces.db (trace_summaries, trace_spans, trace_usage, and error tracking tables),
	// collecting any project-scoped error issue IDs first so warm error_buckets_1d deletes them too.
	var projectIssueIDs []string
	if fileExists(h.tracesPath) {
		if tdb, err := h.getTracesDB(ctx, false, s.now()); err != nil {
			recordErr(err)
		} else if tdb != nil {
			hasErr, herr := h.hasErrorSchema(ctx, tdb)
			if herr != nil {
				recordErr(herr)
			} else {
				if hasErr && projectID != "" {
					ids, ierr := collectProjectIssueIDs(ctx, tdb, projectID)
					if ierr != nil {
						recordErr(ierr)
					} else {
						projectIssueIDs = ids
					}
				}
				if err := purgeOTelTracesDB(ctx, tdb, hasErr, projectID, serviceIDs); err != nil {
					recordErr(err)
				} else {
					reclaimDB(ctx, tdb)
				}
			}
		}
	}

	// 2. Purge metrics.db (service_red_1m, service_red_1h) and refresh metric_usage.
	if fileExists(h.metricsPath) {
		if mdb, err := h.getMetricsDB(ctx, false, s.now()); err != nil {
			recordErr(err)
		} else if mdb != nil {
			if err := purgeOTelMetricsDB(ctx, mdb, serviceIDs); err != nil {
				recordErr(err)
			} else {
				_ = refreshMetricUsage(ctx, mdb)
				reclaimDB(ctx, mdb)
			}
		}
	}

	// 3. Purge warm yearly shards (otel/<slug>/stats-<YYYY>.db), both active and sealed 0400.
	if len(serviceIDs) == 0 && len(projectIssueIDs) == 0 {
		return firstErr
	}
	years, err := telemetry.ListShardYears(h.dir)
	if err != nil {
		recordErr(err)
		return firstErr
	}
	for _, y := range years {
		path := filepath.Join(h.dir, telemetry.YearFileName(y))
		meta, err := telemetry.ReadShardMeta(ctx, path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				recordErr(err)
			}
			continue
		}
		expected := telemetry.ShardMeta{
			Scope:     telemetry.ScopeOrg,
			OrgID:     orgID,
			ShardKind: telemetry.ShardKindOTelStatsYear,
			ShardYear: y,
		}
		if meta.Sealed {
			h.dbMu.Lock()
			_ = h.closeYearLocked(y)
			h.dbMu.Unlock()
			err := telemetry.PurgeSealedShard(
				ctx,
				path,
				expected,
				func(ctx context.Context, ro *sql.DB) (bool, error) {
					return otelYearHasScopeRows(ctx, ro, serviceIDs, projectIssueIDs)
				},
				func(ctx context.Context, tx *sql.Tx) error {
					return purgeOTelYearTx(ctx, tx, serviceIDs, projectIssueIDs)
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
		if err := purgeOTelYearTx(ctx, tx, serviceIDs, projectIssueIDs); err != nil {
			_ = tx.Rollback()
			recordErr(err)
			continue
		}
		if err := tx.Commit(); err != nil {
			recordErr(err)
			continue
		}
		reclaimDB(ctx, ydb)
	}
	return firstErr
}

func purgeOTelTracesDB(ctx context.Context, db *sql.DB, hasErrSchema bool, projectID string, serviceIDs []string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(serviceIDs) > 0 {
		if err := forEachChunk(serviceIDs, func(chunk []string) error {
			ph := placeholders(len(chunk))
			args := toAny(chunk)
			// Track surviving parent traces that had child spans belonging to the deleted
			// service(s) — and whether any removed child span had status='error' — so we can
			// recompute span counts and clear promoted error fields without leaking deleted
			// service error text even when another surviving span also errored.
			rows, err := tx.QueryContext(ctx,
				`SELECT ts.trace_row_id, MAX(CASE WHEN ts.status = 'error' THEN 1 ELSE 0 END)
				 FROM trace_spans ts
				 JOIN trace_summaries s ON s.id = ts.trace_row_id
				 WHERE ts.service_id IN (`+ph+`) AND s.service_id NOT IN (`+ph+`)
				 GROUP BY ts.trace_row_id`,
				append(args, args...)...)
			if err != nil {
				return err
			}
			var affectedTraceRows []int64
			var affectedErrTraceRows []int64
			for rows.Next() {
				var rowID int64
				var hadRemovedErr int
				if err := rows.Scan(&rowID, &hadRemovedErr); err != nil {
					_ = rows.Close()
					return err
				}
				affectedTraceRows = append(affectedTraceRows, rowID)
				if hadRemovedErr != 0 {
					affectedErrTraceRows = append(affectedErrTraceRows, rowID)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			_ = rows.Close()

			// Remove spans owned by the deleted service(s) as well as any child spans attached to
			// traces rooted in the deleted service(s), then remove summaries and usage counters.
			if _, err := tx.ExecContext(ctx, `DELETE FROM trace_spans WHERE service_id IN (`+ph+`)`, args...); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM trace_spans WHERE trace_row_id IN (SELECT id FROM trace_summaries WHERE service_id IN (`+ph+`))`, args...); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM trace_summaries WHERE service_id IN (`+ph+`)`, args...); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM trace_usage WHERE service_id IN (`+ph+`)`, args...); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM service_map_1h WHERE source_service_id IN (`+ph+`) OR target_service_id IN (`+ph+`)`, append(args, args...)...); err != nil && !strings.Contains(err.Error(), "no such table") {
				return err
			}
			for start := 0; start < len(affectedTraceRows); start += purgeChunkSize {
				end := min(start+purgeChunkSize, len(affectedTraceRows))
				sub := affectedTraceRows[start:end]
				idArgs := make([]any, len(sub))
				for i, id := range sub {
					idArgs[i] = id
				}
				idPH := placeholders(len(sub))
				if _, err := tx.ExecContext(ctx, `
					UPDATE trace_summaries
					SET span_count = (SELECT COUNT(*) FROM trace_spans WHERE trace_row_id = trace_summaries.id),
					    error_span_count = (SELECT COUNT(*) FROM trace_spans WHERE trace_row_id = trace_summaries.id AND status = 'error'),
					    status = CASE
					        WHEN (SELECT COUNT(*) FROM trace_spans WHERE trace_row_id = trace_summaries.id AND status = 'error') = 0 AND status = 'error' THEN 'ok'
					        ELSE status
					    END,
					    error_type = CASE
					        WHEN (SELECT COUNT(*) FROM trace_spans WHERE trace_row_id = trace_summaries.id AND status = 'error') = 0 THEN ''
					        ELSE error_type
					    END,
					    error_message = CASE
					        WHEN (SELECT COUNT(*) FROM trace_spans WHERE trace_row_id = trace_summaries.id AND status = 'error') = 0 THEN ''
					        ELSE error_message
					    END,
					    error_group = CASE
					        WHEN (SELECT COUNT(*) FROM trace_spans WHERE trace_row_id = trace_summaries.id AND status = 'error') = 0 THEN ''
					        ELSE error_group
					    END
					WHERE id IN (`+idPH+`)`, idArgs...); err != nil {
					return err
				}
			}
			for start := 0; start < len(affectedErrTraceRows); start += purgeChunkSize {
				end := min(start+purgeChunkSize, len(affectedErrTraceRows))
				sub := affectedErrTraceRows[start:end]
				idArgs := make([]any, len(sub))
				for i, id := range sub {
					idArgs[i] = id
				}
				idPH := placeholders(len(sub))
				if _, err := tx.ExecContext(ctx, `
					UPDATE trace_summaries
					SET error_type = '', error_message = '', error_group = ''
					WHERE id IN (`+idPH+`)`, idArgs...); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	if hasErrSchema {
		if len(serviceIDs) > 0 {
			if err := forEachChunk(serviceIDs, func(chunk []string) error {
				ph := placeholders(len(chunk))
				args := toAny(chunk)
				if _, err := tx.ExecContext(ctx, `DELETE FROM error_buckets_1h WHERE issue_id IN (SELECT id FROM error_issues WHERE service_id IN (`+ph+`))`, args...); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM error_issue_buckets_1m WHERE issue_id IN (SELECT id FROM error_issues WHERE service_id IN (`+ph+`))`, args...); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM error_issues WHERE service_id IN (`+ph+`)`, args...); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `DELETE FROM error_events_1m WHERE service_id IN (`+ph+`)`, args...); err != nil {
					return err
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if projectID != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM error_buckets_1h WHERE issue_id IN (SELECT id FROM error_issues WHERE project_id = ?)`, projectID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM error_issue_buckets_1m WHERE issue_id IN (SELECT id FROM error_issues WHERE project_id = ?)`, projectID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM error_issues WHERE project_id = ?`, projectID); err != nil {
				return err
			}
		}
	}
	if len(serviceIDs) > 0 && hasSourceMapSchema(ctx, tx) {
		if err := forEachChunk(serviceIDs, func(chunk []string) error {
			ph := placeholders(len(chunk))
			args := toAny(chunk)
			_, err := tx.ExecContext(ctx, `DELETE FROM error_sourcemaps WHERE service_id IN (`+ph+`)`, args...)
			return err
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func purgeOTelMetricsDB(ctx context.Context, db *sql.DB, serviceIDs []string) error {
	if len(serviceIDs) == 0 {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := forEachChunk(serviceIDs, func(chunk []string) error {
		ph := placeholders(len(chunk))
		args := toAny(chunk)
		if _, err := tx.ExecContext(ctx, `DELETE FROM service_red_1m WHERE service_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM service_red_1h WHERE service_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func collectProjectIssueIDs(ctx context.Context, db *sql.DB, projectID string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT id FROM error_issues WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func otelYearHasScopeRows(ctx context.Context, db *sql.DB, serviceIDs, issueIDs []string) (bool, error) {
	found := false
	if len(serviceIDs) > 0 {
		if err := forEachChunk(serviceIDs, func(chunk []string) error {
			if found {
				return nil
			}
			ph := placeholders(len(chunk))
			args := toAny(chunk)
			for _, tbl := range []string{"service_red_1d", "error_buckets_1d"} {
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
	if len(issueIDs) > 0 {
		if err := forEachChunk(issueIDs, func(chunk []string) error {
			if found {
				return nil
			}
			ph := placeholders(len(chunk))
			var one int
			err := db.QueryRowContext(ctx, `SELECT 1 FROM error_buckets_1d WHERE issue_id IN (`+ph+`) LIMIT 1`, toAny(chunk)...).Scan(&one)
			if err == nil {
				found = true
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return nil
		}); err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

func purgeOTelYearTx(ctx context.Context, tx *sql.Tx, serviceIDs, issueIDs []string) error {
	if len(serviceIDs) > 0 {
		if err := forEachChunk(serviceIDs, func(chunk []string) error {
			ph := placeholders(len(chunk))
			args := toAny(chunk)
			if _, err := tx.ExecContext(ctx, `DELETE FROM service_red_1d WHERE service_id IN (`+ph+`)`, args...); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM error_buckets_1d WHERE service_id IN (`+ph+`)`, args...); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if len(issueIDs) > 0 {
		if err := forEachChunk(issueIDs, func(chunk []string) error {
			ph := placeholders(len(chunk))
			if _, err := tx.ExecContext(ctx, `DELETE FROM error_buckets_1d WHERE issue_id IN (`+ph+`)`, toAny(chunk)...); err != nil {
				return err
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
