package otelstore

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	pruneChunkSize     = 2000
	red1mRetentionDays = 7
)

// DiskUsageBytes returns the hot on-disk footprint (traces.db + metrics.db + WAL files)
// for one organization using only os.Stat (zero SQL queries, zero directory/handle creation).
//
// Callers MUST pass canonical store-resolved (orgID, orgSlug) pairs; empty orgID is rejected
// with core.ErrInvalid and pooled handles cross-check orgID ownership.
func (s *Store) DiskUsageBytes(orgID, orgSlug string) (int64, error) {
	if strings.TrimSpace(orgID) == "" {
		return 0, core.ErrInvalid
	}
	if err := ValidateOrgSlug(orgSlug); err != nil {
		return 0, err
	}
	s.mu.Lock()
	h := s.bySlug[orgSlug]
	var hOrgID, tracesPath, metricsPath string
	if h != nil {
		hOrgID = h.orgID
		tracesPath = h.tracesPath
		metricsPath = h.metricsPath
	}
	s.mu.Unlock()
	if h != nil {
		if hOrgID != "" && orgID != "" && hOrgID != orgID {
			return 0, ErrOrgMismatch
		}
		return dbDiskBytes(tracesPath) + dbDiskBytes(metricsPath), nil
	}
	dir := s.orgDir(orgSlug)
	return dbDiskBytes(filepath.Join(dir, "traces.db")) + dbDiskBytes(filepath.Join(dir, "metrics.db")), nil
}

// OrgUsage reports disk footprint, trace count, and oldest trace timestamp for
// one organization without creating any directory or database file.
func (s *Store) OrgUsage(ctx context.Context, orgID, orgSlug string, maxBytes int64, retentionDays int) (core.OTelOrgStorageUsage, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytesPerOrg
	}
	if retentionDays <= 0 {
		retentionDays = DefaultRetentionDays
	}
	usage := core.OTelOrgStorageUsage{
		OrgID:         orgID,
		OrgSlug:       orgSlug,
		MaxBytes:      maxBytes,
		RetentionDays: retentionDays,
	}

	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil {
		return usage, err
	}
	if h == nil {
		return usage, nil
	}
	defer release()

	usage.TracesBytes = dbDiskBytes(h.tracesPath)
	usage.MetricsBytes = dbDiskBytes(h.metricsPath)
	usage.WarmBytes = warmDirDiskBytes(h.dir)
	usage.TotalBytes = usage.TracesBytes + usage.MetricsBytes

	tdb, err := h.getTracesReadDB(ctx, s.now())
	if err != nil {
		return usage, err
	}
	if tdb != nil {
		var count int64
		if err := tdb.QueryRowContext(ctx, `SELECT COALESCE(SUM(trace_count), 0) FROM trace_usage`).Scan(&count); err != nil {
			return usage, err
		}
		usage.TraceCount = count
		if count > 0 {
			var minNS sql.NullInt64
			if err := tdb.QueryRowContext(ctx, `SELECT MIN(started_at_ns) FROM trace_summaries`).Scan(&minNS); err != nil {
				return usage, err
			}
			if minNS.Valid && minNS.Int64 > 0 {
				t := time.Unix(0, minNS.Int64).UTC()
				usage.OldestTraceAt = &t
			}
		}
	}
	return usage, nil
}

// AllOrgUsage collects storage usage for all organizations in orgs (map[orgID]orgSlug)
// that currently have on-disk OTel storage, sorted by TotalBytes descending.
func (s *Store) AllOrgUsage(ctx context.Context, orgs map[string]string, maxBytes int64, retentionDays int) ([]core.OTelOrgStorageUsage, error) {
	out := []core.OTelOrgStorageUsage{}
	for orgID, orgSlug := range orgs {
		if err := ValidateOrgSlug(orgSlug); err != nil {
			continue
		}
		dir := s.orgDir(orgSlug)
		warmYears, _ := telemetry.ListShardYears(dir)
		if !fileExists(filepath.Join(dir, "traces.db")) && !fileExists(filepath.Join(dir, "metrics.db")) && len(warmYears) == 0 {
			continue
		}
		u, err := s.OrgUsage(ctx, orgID, orgSlug, maxBytes, retentionDays)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalBytes != out[j].TotalBytes {
			return out[i].TotalBytes > out[j].TotalBytes
		}
		return out[i].OrgSlug < out[j].OrgSlug
	})
	return out, nil
}

// PruneOrg enforces hot dual-trigger FIFO retention (age limit AND per-org byte cap)
// without writing warm yearly shards. Call PruneOrgWithWarm to roll up completed days
// into stats-<YYYY>.db before pruning hot rows.
func (s *Store) PruneOrg(ctx context.Context, orgID, orgSlug string, retentionDays int, maxBytes int64, now time.Time) (int64, error) {
	return s.PruneOrgWithWarm(ctx, orgID, orgSlug, retentionDays, 0, maxBytes, now)
}

// PruneOrgWithWarm optionally rolls up completed UTC days into yearly warm shards
// stats-<YYYY>.db BEFORE pruning hot traces/1h metrics (when warmRetentionDays > 0),
// seals completed prior years, enforces hot retention + disk cap, and expires warm
// yearly shards older than warmRetentionDays.
func (s *Store) PruneOrgWithWarm(ctx context.Context, orgID, orgSlug string, retentionDays, warmRetentionDays int, maxBytes int64, now time.Time) (int64, error) {
	if retentionDays <= 0 {
		retentionDays = DefaultRetentionDays
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytesPerOrg
	}
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}

	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil {
		return 0, err
	}
	if h == nil {
		return 0, nil
	}
	defer release()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	// Rollup-Before-Prune: persist completed UTC days into yearly warm shards before any hot deletion.
	if warmRetentionDays > 0 {
		if err := h.rollupWarmLocked(ctx, now, s.sealGrace); err != nil {
			return 0, err
		}
	}
	knownDirty := h.loadWarmState()

	tdb, err := h.getTracesDB(ctx, false, now)
	if err != nil {
		return 0, err
	}
	mdb, err := h.getMetricsDB(ctx, false, now)
	if err != nil {
		return 0, err
	}

	var deletedTraces int64
	hasErrSchema := false

	// 1. Time-based retention.
	traceCutoffNS := now.Add(-time.Duration(retentionDays) * 24 * time.Hour).UnixNano()
	coldWMSec, coldPause := s.coldTraceGuard(ctx, orgSlug)
	if coldPause {
		// Compliance pause_prune mode: never prune traces beyond the verified cold archive watermark.
		if coldWMSec <= 0 {
			traceCutoffNS = 0
		} else if wmNS := coldWMSec * 1e9; wmNS < traceCutoffNS {
			traceCutoffNS = wmNS
		}
	}
	errorCutoffMS := now.Add(-time.Duration(retentionDays) * 24 * time.Hour).UnixMilli()
	error1mCutoffMS := now.Add(-time.Duration(min(retentionDays, errorEvents1mRetainDays)) * 24 * time.Hour).UnixMilli()
	if tdb != nil {
		if traceCutoffNS > 0 {
			for {
				n, err := deleteTracesBefore(ctx, tdb, traceCutoffNS, pruneChunkSize)
				deletedTraces += n
				if err != nil {
					return deletedTraces, err
				}
				if n < pruneChunkSize {
					break
				}
				if err := yieldWriteMu(ctx, &h.writeMu); err != nil {
					return deletedTraces, err
				}
			}
			_, _ = tdb.ExecContext(ctx, `DELETE FROM service_map_1h WHERE bucket_ts < ?`, (traceCutoffNS/1e9/3600)*3600)
		}
		if ok, err := h.hasErrorSchema(ctx, tdb); err != nil {
			return deletedTraces, err
		} else if ok {
			hasErrSchema = true
			// Recorded before deleting, so a sweep cut short never leaves part of a day to be
			// rolled up again.
			if sec := errorCutoffMS / 1000; warmRetentionDays > 0 && sec > h.loadWarmState().ErrorHotPrunedBefore {
				if err := h.updateWarmState(func(st *otelWarmState) { st.ErrorHotPrunedBefore = sec }); err != nil {
					return deletedTraces, err
				}
			}
			if err := pruneExpiredErrors(ctx, &h.writeMu, tdb, h.orgID, errorCutoffMS, error1mCutoffMS); err != nil {
				return deletedTraces, err
			}
		}
		_, _ = tdb.ExecContext(ctx, `DELETE FROM acked_batches WHERE acked_at < ?`, now.Add(-ackRetention).Unix())
		pruneExpiredSourceMaps(ctx, tdb, errorCutoffMS)
	}

	var deletedMetrics int64
	if mdb != nil {
		red1mCutoff := now.Add(-time.Duration(min(retentionDays, red1mRetentionDays)) * 24 * time.Hour).Unix()
		red1hCutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour).Unix()
		n1m, err := deleteMetricBucketsBefore(ctx, &h.writeMu, mdb, "service_red_1m", red1mCutoff, pruneChunkSize)
		deletedMetrics += n1m
		if err != nil {
			if deletedMetrics > 0 {
				_ = refreshMetricUsage(ctx, mdb)
			}
			return deletedTraces, err
		}
		if warmRetentionDays > 0 && red1hCutoff > h.loadWarmState().REDHotPrunedBefore {
			if err := h.updateWarmState(func(st *otelWarmState) { st.REDHotPrunedBefore = red1hCutoff }); err != nil {
				return deletedTraces, err
			}
		}
		n1h, err := deleteMetricBucketsBefore(ctx, &h.writeMu, mdb, "service_red_1h", red1hCutoff, pruneChunkSize)
		deletedMetrics += n1h
		if err != nil {
			if deletedMetrics > 0 {
				_ = refreshMetricUsage(ctx, mdb)
			}
			return deletedTraces, err
		}
		if deletedMetrics > 0 {
			if err := refreshMetricUsage(ctx, mdb); err != nil {
				return deletedTraces, err
			}
			deletedMetrics = 0
		}
		_, _ = mdb.ExecContext(ctx, `DELETE FROM acked_batches WHERE acked_at < ?`, now.Add(-ackRetention).Unix())
	}

	// Reclaim space freed by time-based deletes before evaluating disk budget.
	reclaimDB(ctx, tdb)
	reclaimDB(ctx, mdb)

	// 2. Size-based FIFO eviction when disk footprint exceeds maxBytes.
	watermark := (maxBytes * 85) / 100
	metricsMax := (maxBytes * 20) / 100
	metricsWatermark := (metricsMax * 85) / 100

	metricsBytes := reclaimedBytes(ctx, mdb, h.metricsPath)

	// 2a. Trim metrics.db first whenever it exceeds its 20% share of maxBytes (oldest
	// 1m buckets first, then oldest 1h buckets), deleting chunks while tracking live
	// SQLite page count and running reclaimDB once per pass rather than every 2,000 rows.
	if mdb != nil && metricsBytes > metricsMax {
		for _, table := range []string{"service_red_1m", "service_red_1h"} {
			var beforeSec int64
			rolledUp := table == "service_red_1h" && warmRetentionDays > 0
			if rolledUp && h.loadWarmState().REDWatermark <= 0 {
				continue // never evict unrolled 1h buckets before daily rollup runs
			}
			for metricsBytes > metricsWatermark {
				passDeleted := int64(0)
				for predictedDBBytes(ctx, mdb, metricsBytes) > metricsWatermark {
					var recordPruned func(int64) error
					if rolledUp {
						st := h.loadWarmState()
						beforeSec = evictableBefore(st.REDWatermark, st.REDDirtyDays, knownDirty.REDDirtyDays)
						recordPruned = func(maxTS int64) error {
							if maxTS < st.REDHotPrunedBefore {
								return nil
							}
							st.REDHotPrunedBefore = maxTS + 1
							return h.saveWarmState(st)
						}
					}
					n, err := deleteOldestMetricBuckets(ctx, mdb, table, beforeSec, pruneChunkSize, recordPruned)
					deletedMetrics += n
					passDeleted += n
					if err != nil {
						if deletedMetrics > 0 {
							_ = refreshMetricUsage(ctx, mdb)
						}
						return deletedTraces, err
					}
					if n == 0 {
						break
					}
					if n < pruneChunkSize {
						break
					}
					if err := yieldWriteMu(ctx, &h.writeMu); err != nil {
						if deletedMetrics > 0 {
							_ = refreshMetricUsage(ctx, mdb)
						}
						return deletedTraces, err
					}
				}
				if passDeleted == 0 {
					break
				}
				reclaimDB(ctx, mdb)
				newMetricsBytes := reclaimedBytes(ctx, mdb, h.metricsPath)
				if newMetricsBytes >= metricsBytes {
					var rem int64
					q := `SELECT COUNT(*) FROM ` + table
					var qargs []any
					if beforeSec > 0 {
						q += ` WHERE bucket_ts < ?`
						qargs = append(qargs, beforeSec)
					}
					if err := mdb.QueryRowContext(ctx, q, qargs...).Scan(&rem); err != nil || rem == 0 {
						break
					}
				}
				metricsBytes = newMetricsBytes
			}
			if metricsBytes <= metricsWatermark {
				break
			}
		}
		if deletedMetrics > 0 {
			if err := refreshMetricUsage(ctx, mdb); err != nil {
				return deletedTraces, err
			}
			reclaimDB(ctx, mdb)
		}
	}

	tracesBytes := reclaimedBytes(ctx, tdb, h.tracesPath)
	metricsBytes = reclaimedBytes(ctx, mdb, h.metricsPath)
	totalBytes := tracesBytes + metricsBytes

	// 2b. Evict oldest traces until predicted post-reclaim size <= 85% watermark, releasing
	// writeMu between chunks and running reclaimDB once when the target is reached.
	if tdb != nil && totalBytes > maxBytes {
		canEvictTraces := !coldPause || coldWMSec > 0
		var maxTraceNS int64
		if coldPause && coldWMSec > 0 {
			maxTraceNS = coldWMSec * 1e9
		}
		for canEvictTraces && totalBytes > watermark {
			passDeleted := int64(0)
			for {
				predTraces := predictedDBBytes(ctx, tdb, tracesBytes)
				if predTraces+metricsBytes <= watermark {
					break
				}
				excess := predTraces + metricsBytes - watermark
				n, err := deleteOldestTracesForBytes(ctx, tdb, predTraces, excess, maxTraceNS, pruneChunkSize)
				deletedTraces += n
				passDeleted += n
				if err != nil {
					return deletedTraces, err
				}
				if n == 0 {
					break
				}
				if n < pruneChunkSize {
					// Short chunk means we either hit our byte estimate or exhausted traces;
					// check predicted size or reclaim once.
					if predictedDBBytes(ctx, tdb, tracesBytes)+metricsBytes <= watermark {
						break
					}
				}
				if err := yieldWriteMu(ctx, &h.writeMu); err != nil {
					return deletedTraces, err
				}
			}
			if passDeleted == 0 {
				break
			}
			reclaimDB(ctx, tdb)
			newTracesBytes := reclaimedBytes(ctx, tdb, h.tracesPath)
			metricsBytes = reclaimedBytes(ctx, mdb, h.metricsPath)
			newTotal := newTracesBytes + metricsBytes
			if newTotal >= totalBytes {
				var rem int64
				q := `SELECT COUNT(*) FROM trace_summaries`
				var qargs []any
				if maxTraceNS > 0 {
					q += ` WHERE started_at_ns < ?`
					qargs = append(qargs, maxTraceNS)
				}
				if err := tdb.QueryRowContext(ctx, q, qargs...).Scan(&rem); err != nil || rem == 0 {
					break
				}
			}
			tracesBytes = newTracesBytes
			totalBytes = newTotal
		}

		// 2c. If traces.db still exceeds the org storage cap, evict stale resolved/ignored error
		// issues first (oldest last_seen_at first), then oldest remaining error issues (bounded by
		// ErrorWatermark when warm rollups are enabled so unrolled error counts aren't lost).
		const errorPruneChunkSize = 200
		if hasErrSchema && totalBytes > watermark {
			var maxIssueMS int64
			if warmRetentionDays == 0 || h.loadWarmState().ErrorWatermark > 0 {
				for _, onlyStale := range []bool{true, false} {
					for totalBytes > watermark {
						passDeleted := int64(0)
						for predictedDBBytes(ctx, tdb, tracesBytes)+metricsBytes > watermark {
							var recordPruned func(int64) error
							if warmRetentionDays > 0 {
								st := h.loadWarmState()
								maxIssueMS = evictableBefore(st.ErrorWatermark, st.ErrorDirtyDays, knownDirty.ErrorDirtyDays) * 1000
								recordPruned = func(maxMS int64) error {
									next := maxMS/1000 + 1
									if next <= st.ErrorHotPrunedBefore {
										return nil
									}
									st.ErrorHotPrunedBefore = next
									return h.saveWarmState(st)
								}
							}
							n, err := deleteOldestErrorIssues(ctx, tdb, onlyStale, maxIssueMS, errorPruneChunkSize, recordPruned)
							if err != nil {
								return deletedTraces, err
							}
							passDeleted += n
							if n == 0 {
								break
							}
							if n < errorPruneChunkSize {
								break
							}
							if err := yieldWriteMu(ctx, &h.writeMu); err != nil {
								return deletedTraces, err
							}
						}
						if passDeleted == 0 {
							break
						}
						reclaimDB(ctx, tdb)
						newTracesBytes := reclaimedBytes(ctx, tdb, h.tracesPath)
						metricsBytes = reclaimedBytes(ctx, mdb, h.metricsPath)
						newTotal := newTracesBytes + metricsBytes
						if newTotal >= totalBytes {
							var rem int64
							q := `SELECT COUNT(*) FROM error_issues WHERE 1=1`
							var qargs []any
							if onlyStale {
								q += ` AND status IN ('resolved', 'ignored')`
							}
							if maxIssueMS > 0 {
								q += ` AND last_seen_at < ?`
								qargs = append(qargs, maxIssueMS)
							}
							if err := tdb.QueryRowContext(ctx, q, qargs...).Scan(&rem); err != nil || rem == 0 {
								break
							}
						}
						tracesBytes = newTracesBytes
						totalBytes = newTotal
					}
					if totalBytes <= watermark {
						break
					}
				}
			}
		}

		// 2d. If traces.db still exceeds the org storage cap, evict oldest uploaded Source Maps
		// (FIFO) so large source maps can never permanently starve trace/error ingestion.
		const sourceMapPruneChunkSize = 10
		if totalBytes > watermark && hasSourceMapSchema(ctx, tdb) {
			for totalBytes > watermark {
				passDeleted := int64(0)
				for predictedDBBytes(ctx, tdb, tracesBytes)+metricsBytes > watermark {
					n, err := deleteOldestSourceMaps(ctx, tdb, sourceMapPruneChunkSize)
					if err != nil {
						return deletedTraces, err
					}
					passDeleted += n
					if n == 0 {
						break
					}
					if n < sourceMapPruneChunkSize {
						break
					}
					if err := yieldWriteMu(ctx, &h.writeMu); err != nil {
						return deletedTraces, err
					}
				}
				if passDeleted == 0 {
					break
				}
				reclaimDB(ctx, tdb)
				newTracesBytes := reclaimedBytes(ctx, tdb, h.tracesPath)
				metricsBytes = reclaimedBytes(ctx, mdb, h.metricsPath)
				newTotal := newTracesBytes + metricsBytes
				if newTotal >= totalBytes {
					var rem int64
					if err := tdb.QueryRowContext(ctx, `SELECT COUNT(*) FROM error_sourcemaps`).Scan(&rem); err != nil || rem == 0 {
						break
					}
				}
				tracesBytes = newTracesBytes
				totalBytes = newTotal
			}
		}
	}

	// 3. Final incremental vacuum + WAL truncate checkpoint.
	reclaimDB(ctx, tdb)
	reclaimDB(ctx, mdb)

	// 4. Expire yearly warm shards older than warmRetentionDays (up to 3 years).
	if warmRetentionDays > 0 {
		if _, err := h.expireWarmYearsLocked(warmRetentionDays, now); err != nil {
			return deletedTraces, err
		}
	}

	return deletedTraces, nil
}

type traceRowMeta struct {
	id        int64
	serviceID string
	envID     string
	sizeBytes int64
}

func deleteTracesBefore(ctx context.Context, db *sql.DB, cutoffNS int64, limit int) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT id, service_id, environment_id, size_bytes
		FROM trace_summaries
		WHERE started_at_ns < ?
		ORDER BY started_at_ns ASC, id ASC
		LIMIT ?`, cutoffNS, limit)
	if err != nil {
		return 0, err
	}
	var victims []traceRowMeta
	for rows.Next() {
		var m traceRowMeta
		if err := rows.Scan(&m.id, &m.serviceID, &m.envID, &m.sizeBytes); err != nil {
			_ = rows.Close()
			return 0, err
		}
		victims = append(victims, m)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(victims) == 0 {
		return 0, nil
	}
	if err := deleteTraceVictims(ctx, tx, victims); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(victims)), nil
}

func deleteOldestTracesForBytes(ctx context.Context, db *sql.DB, currentDBBytes, excessBytes, maxStartedAtNS int64, maxRows int) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var totalCount int64
	if maxStartedAtNS > 0 {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM trace_summaries WHERE started_at_ns < ?`, maxStartedAtNS).Scan(&totalCount); err != nil {
			return 0, err
		}
	} else {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM trace_summaries`).Scan(&totalCount); err != nil {
			return 0, err
		}
	}
	if totalCount == 0 {
		return 0, nil
	}

	// Estimate rows to evict using current on-disk average bytes per trace.
	// Because currentDBBytes includes fixed schema pages, avgBytesPerTrace > marginal
	// row size, so excessBytes / avgBytesPerTrace converges smoothly toward the 85%
	// watermark without overshooting and wiping newest traces.
	avgBytesPerTrace := max(currentDBBytes/totalCount, int64(summaryOverhead))
	toDelete := int(min(max(excessBytes/avgBytesPerTrace, int64(1)), int64(maxRows)))

	var rows *sql.Rows
	if maxStartedAtNS > 0 {
		rows, err = tx.QueryContext(ctx, `SELECT id, service_id, environment_id, size_bytes
			FROM trace_summaries
			WHERE started_at_ns < ?
			ORDER BY started_at_ns ASC, id ASC
			LIMIT ?`, maxStartedAtNS, toDelete)
	} else {
		rows, err = tx.QueryContext(ctx, `SELECT id, service_id, environment_id, size_bytes
			FROM trace_summaries
			ORDER BY started_at_ns ASC, id ASC
			LIMIT ?`, toDelete)
	}
	if err != nil {
		return 0, err
	}
	var victims []traceRowMeta
	for rows.Next() {
		var m traceRowMeta
		if err := rows.Scan(&m.id, &m.serviceID, &m.envID, &m.sizeBytes); err != nil {
			_ = rows.Close()
			return 0, err
		}
		victims = append(victims, m)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(victims) == 0 {
		return 0, nil
	}
	if err := deleteTraceVictims(ctx, tx, victims); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(victims)), nil
}

func deleteTraceVictims(ctx context.Context, tx *sql.Tx, victims []traceRowMeta) error {
	// Delete in batches of <= 500 to stay comfortably under SQLite's bind parameter limit.
	const batchMax = 500
	for start := 0; start < len(victims); start += batchMax {
		end := min(start+batchMax, len(victims))
		chunk := victims[start:end]
		args := make([]any, len(chunk))
		for i, m := range chunk {
			args[i] = m.id
		}
		ph := placeholders(len(chunk))
		// Explicit span delete in addition to ON DELETE CASCADE guarantees cleanup even if FK is bypassed.
		if _, err := tx.ExecContext(ctx, `DELETE FROM trace_spans WHERE trace_row_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM trace_summaries WHERE id IN (`+ph+`)`, args...); err != nil {
			return err
		}
	}

	type delta struct {
		bytes int64
		count int64
	}
	byKey := map[[2]string]*delta{}
	for _, m := range victims {
		k := [2]string{m.serviceID, m.envID}
		d := byKey[k]
		if d == nil {
			d = &delta{}
			byKey[k] = d
		}
		d.bytes += m.sizeBytes
		d.count++
	}
	for k, d := range byKey {
		if err := addTraceUsage(ctx, tx, k[0], k[1], -d.bytes, -d.count); err != nil {
			return err
		}
	}
	return nil
}

func yieldWriteMu(ctx context.Context, mu *sync.RWMutex) error {
	mu.Unlock()
	select {
	case <-ctx.Done():
		mu.Lock()
		return ctx.Err()
	default:
		runtime.Gosched()
	}
	mu.Lock()
	return nil
}

// predictedDBBytes estimates the post-incremental_vacuum on-disk size of db using SQLite's
// header page counters ((page_count - freelist_count) * page_size) in O(1) without running
// incremental_vacuum or WAL checkpointing on every chunk.
func predictedDBBytes(ctx context.Context, db *sql.DB, fallback int64) int64 {
	var pageCount, freeCount, pageSize int64
	if err := db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount); err != nil {
		return fallback
	}
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freeCount); err != nil {
		return fallback
	}
	if err := db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil || pageSize <= 0 {
		return fallback
	}
	return max((pageCount-freeCount)*pageSize, 0)
}

func deleteMetricBucketsBefore(ctx context.Context, mu *sync.RWMutex, db *sql.DB, table string, cutoffSec int64, chunk int) (int64, error) {
	var total int64
	for {
		res, err := db.ExecContext(ctx, `DELETE FROM `+table+`
			WHERE rowid IN (SELECT rowid FROM `+table+` WHERE bucket_ts < ? ORDER BY bucket_ts ASC LIMIT ?)`,
			cutoffSec, chunk)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < int64(chunk) {
			return total, nil
		}
		if err := yieldWriteMu(ctx, mu); err != nil {
			return total, err
		}
	}
}

// deleteOldestMetricBuckets hands the newest bucket it is about to delete to beforeCommit, which
// must have recorded it by the time the rows are gone.
func deleteOldestMetricBuckets(ctx context.Context, db *sql.DB, table string, beforeSec int64, chunk int, beforeCommit func(maxTS int64) error) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	q := `SELECT rowid, bucket_ts FROM ` + table
	var args []any
	if beforeSec > 0 {
		q += ` WHERE bucket_ts < ?`
		args = append(args, beforeSec)
	}
	q += ` ORDER BY bucket_ts ASC LIMIT ?`
	args = append(args, chunk)

	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	var rowIDs []any
	var maxTS int64
	for rows.Next() {
		var rid, ts int64
		if err := rows.Scan(&rid, &ts); err != nil {
			_ = rows.Close()
			return 0, err
		}
		rowIDs = append(rowIDs, rid)
		if ts > maxTS {
			maxTS = ts
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	if len(rowIDs) == 0 {
		return 0, nil
	}
	const batchMax = 500
	for start := 0; start < len(rowIDs); start += batchMax {
		end := min(start+batchMax, len(rowIDs))
		chunkIDs := rowIDs[start:end]
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE rowid IN (`+placeholders(len(chunkIDs))+`)`, chunkIDs...); err != nil {
			return 0, err
		}
	}
	if beforeCommit != nil {
		if err := beforeCommit(maxTS); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(rowIDs)), nil
}

func pruneExpiredErrors(ctx context.Context, mu *sync.RWMutex, db *sql.DB, orgID string, errorCutoffMS, error1mCutoffMS int64) error {
	// Include org_id = ? in all 3 predicates so SQLite drives directly off
	// idx_error_buckets_org_ts, idx_error_events_1m_org_ts, and idx_error_issue_buckets_1m_org_ts.
	deleteErrChunks := func(q string, args ...any) error {
		for {
			res, err := db.ExecContext(ctx, q, args...)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n < pruneChunkSize {
				return nil
			}
			if err := yieldWriteMu(ctx, mu); err != nil {
				return err
			}
		}
	}
	if err := deleteErrChunks(`DELETE FROM error_buckets_1h WHERE (issue_id, bucket_ts) IN
		(SELECT issue_id, bucket_ts FROM error_buckets_1h WHERE org_id = ? AND bucket_ts < ? LIMIT ?)`,
		orgID, errorCutoffMS, pruneChunkSize); err != nil {
		return err
	}
	if err := deleteErrChunks(`DELETE FROM error_events_1m WHERE (org_id, service_id, environment_id, bucket_ts) IN
		(SELECT org_id, service_id, environment_id, bucket_ts FROM error_events_1m WHERE org_id = ? AND bucket_ts < ? LIMIT ?)`,
		orgID, error1mCutoffMS, pruneChunkSize); err != nil {
		return err
	}
	if err := deleteErrChunks(`DELETE FROM error_issue_buckets_1m WHERE (issue_id, bucket_ts) IN
		(SELECT issue_id, bucket_ts FROM error_issue_buckets_1m WHERE org_id = ? AND bucket_ts < ? LIMIT ?)`,
		orgID, error1mCutoffMS, pruneChunkSize); err != nil {
		return err
	}
	for {
		n, err := deleteErrorIssuesBefore(ctx, db, errorCutoffMS, 500)
		if err != nil {
			return err
		}
		if n < 500 {
			break
		}
		if err := yieldWriteMu(ctx, mu); err != nil {
			return err
		}
	}
	return nil
}

func deleteErrorIssuesBefore(ctx context.Context, db *sql.DB, cutoffMS int64, limit int) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM error_issues WHERE last_seen_at < ? ORDER BY last_seen_at ASC LIMIT ?`, cutoffMS, limit)
	if err != nil {
		return 0, err
	}
	var idsList []any
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		idsList = append(idsList, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(idsList) == 0 {
		return 0, nil
	}
	ph := placeholders(len(idsList))
	if _, err := tx.ExecContext(ctx, `DELETE FROM error_buckets_1h WHERE issue_id IN (`+ph+`)`, idsList...); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM error_issues WHERE id IN (`+ph+`)`, idsList...); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(idsList)), nil
}

// deleteOldestErrorIssues calls beforeCommit like deleteOldestMetricBuckets does.
func deleteOldestErrorIssues(ctx context.Context, db *sql.DB, onlyStale bool, maxLastSeenMS int64, limit int, beforeCommit func(maxLastSeenMS int64) error) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	q := `SELECT id, last_seen_at FROM error_issues WHERE 1=1`
	var args []any
	if onlyStale {
		q += ` AND status IN ('resolved', 'ignored')`
	}
	if maxLastSeenMS > 0 {
		q += ` AND last_seen_at < ?`
		args = append(args, maxLastSeenMS)
	}
	q += ` ORDER BY last_seen_at ASC LIMIT ?`
	args = append(args, limit)

	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	var idsList []any
	var maxDelMS int64
	for rows.Next() {
		var id string
		var lastSeenMS int64
		if err := rows.Scan(&id, &lastSeenMS); err != nil {
			_ = rows.Close()
			return 0, err
		}
		idsList = append(idsList, id)
		if lastSeenMS > maxDelMS {
			maxDelMS = lastSeenMS
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(idsList) == 0 {
		return 0, nil
	}
	ph := placeholders(len(idsList))
	if _, err := tx.ExecContext(ctx, `DELETE FROM error_buckets_1h WHERE issue_id IN (`+ph+`)`, idsList...); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM error_issues WHERE id IN (`+ph+`)`, idsList...); err != nil {
		return 0, err
	}
	if beforeCommit != nil {
		if err := beforeCommit(maxDelMS); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(idsList)), nil
}

// refreshMetricUsage recomputes metric_usage from live rows so it never grows monotonically
// across time-based or size-based deletions.
func refreshMetricUsage(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM metric_usage`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO metric_usage(service_id, environment_id, bytes)
		SELECT service_id, environment_id, SUM(bytes) FROM (
			SELECT service_id, environment_id, SUM(? + LENGTH(CAST(operation_key AS BLOB)) + LENGTH(hist_blob)) AS bytes
			FROM service_red_1m GROUP BY service_id, environment_id
			UNION ALL
			SELECT service_id, environment_id, SUM(? + LENGTH(CAST(operation_key AS BLOB)) + LENGTH(hist_blob)) AS bytes
			FROM service_red_1h GROUP BY service_id, environment_id
		) GROUP BY service_id, environment_id`, redRowOverhead, redRowOverhead); err != nil {
		return err
	}
	return tx.Commit()
}

func reclaimDB(ctx context.Context, db *sql.DB) {
	if db == nil {
		return
	}
	// Drain the freelist fully using 4096-page (~16 MiB) incremental batches so even
	// multi-gigabyte deletions (up to the 100 GB per-org cap) compact completely before
	// step 2 decides whether live rows still need eviction. Strict monotonic decrease of
	// freePages plus ctx cancellation guarantees termination.
	const pagesPerPass = 4096
	var prevFree int64 = -1
	for ctx.Err() == nil {
		var freePages int64
		if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freePages); err != nil || freePages == 0 {
			break
		}
		if prevFree >= 0 && freePages >= prevFree {
			break
		}
		prevFree = freePages
		if _, err := db.ExecContext(ctx, `PRAGMA incremental_vacuum(4096)`); err != nil {
			break
		}
		if freePages <= pagesPerPass {
			break
		}
	}
	telemetry.TruncateWAL(ctx, db)
}

// reclaimedBytes is what db takes on disk once reclaimed. Right after reclaimDB that is the file
// size, except when a reader kept the WAL from being truncated: counting that WAL would evict
// live rows to make up for space that comes back by itself.
func reclaimedBytes(ctx context.Context, db *sql.DB, path string) int64 {
	if db == nil {
		return dbDiskBytes(path)
	}
	return predictedDBBytes(ctx, db, dbDiskBytes(path))
}

func dbDiskBytes(dbPath string) int64 {
	return fileSize(dbPath) + fileSize(dbPath+"-wal")
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return 0
	}
	return st.Size()
}
