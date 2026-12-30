package telemetry

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// ServiceMetricSample is a 1-minute container metric enriched with service/environment ownership
// so service-level 1h and 1d rollups survive instance replacement over 3 years.
type ServiceMetricSample struct {
	InstanceID    string
	ServiceID     string
	EnvironmentID string
	NodeID        string
	At            time.Time
	CPUMilli      int
	MemoryMB      int
	NetRxBytes    int64
	NetTxBytes    int64
}

// ---------- Service Resource Metrics (1m -> 1h -> 1d) ----------

// PutServiceMetrics persists 1-minute instance metric samples into <org>/hot.db.
func (s *Store) PutServiceMetrics(ctx context.Context, orgID, orgSlug string, samples []ServiceMetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	now := s.now()
	curHour := utcHourStart(now.Add(-2 * time.Minute))
	todaySec := utcDayStart(now)
	return s.WithOrgHot(ctx, orgID, orgSlug, true, func(db *sql.DB) error {
		pruned1m := loadWatermark(ctx, db, "svc_metrics_1m_pruned_before")
		pruned1h := loadWatermark(ctx, db, "svc_metrics_1h_pruned_before")
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		insStmt, err := tx.PrepareContext(ctx, `INSERT INTO metrics_1m(
			instance_id, service_id, environment_id, node_id, at, cpu_milli, memory_mb, net_rx_bytes, net_tx_bytes)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(instance_id, at) DO UPDATE SET
				service_id = CASE WHEN excluded.service_id != '' THEN excluded.service_id ELSE metrics_1m.service_id END,
				environment_id = CASE WHEN excluded.environment_id != '' THEN excluded.environment_id ELSE metrics_1m.environment_id END,
				cpu_milli = excluded.cpu_milli,
				memory_mb = excluded.memory_mb,
				net_rx_bytes = excluded.net_rx_bytes,
				net_tx_bytes = excluded.net_tx_bytes`)
		if err != nil {
			return err
		}
		defer func() { _ = insStmt.Close() }()
		dirtyHours := map[int64]bool{}
		dirty := map[int64]bool{}
		for _, p := range samples {
			if p.InstanceID == "" || p.At.IsZero() {
				continue
			}
			atNS := p.At.UTC().UnixNano()
			if _, err := insStmt.ExecContext(ctx,
				p.InstanceID, p.ServiceID, p.EnvironmentID, p.NodeID, atNS, p.CPUMilli, p.MemoryMB, p.NetRxBytes, p.NetTxBytes); err != nil {
				return err
			}
			if hr := utcHourStart(p.At); hr < curHour && hr >= pruned1m {
				dirtyHours[hr] = true
			}
			if d := utcDayStart(p.At); d < todaySec && d >= pruned1h {
				dirty[d] = true
			}
		}
		for hr := range dirtyHours {
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_hours(dataset, hour_utc) VALUES ('svc_metrics_1h', ?)`, hr)
		}
		for d := range dirty {
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('svc_metrics_1d', ?)`, d)
		}
		return tx.Commit()
	})
}

// ServiceMetrics1m returns per-instance 1-minute metric points (matching OrgStore.Metrics).
func (s *Store) ServiceMetrics1m(ctx context.Context, orgID, orgSlug string, instanceIDs []string, since time.Time) ([]store.MetricPoint, error) {
	if len(instanceIDs) == 0 {
		return nil, nil
	}
	var out []store.MetricPoint
	err := s.WithOrgHot(ctx, orgID, orgSlug, false, func(db *sql.DB) error {
		ph := strings.Repeat("?,", len(instanceIDs))
		ph = ph[:len(ph)-1]
		args := make([]any, 0, len(instanceIDs)+1)
		args = append(args, since.UTC().UnixNano())
		for _, id := range instanceIDs {
			args = append(args, id)
		}
		rows, err := db.QueryContext(ctx, `SELECT instance_id, node_id, at, cpu_milli, memory_mb, net_rx_bytes, net_tx_bytes
			FROM metrics_1m WHERE at >= ? AND instance_id IN (`+ph+`) ORDER BY instance_id, at`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p store.MetricPoint
			var atNS int64
			if err := rows.Scan(&p.InstanceID, &p.NodeID, &atNS, &p.CPUMilli, &p.MemoryMB, &p.NetRxBytes, &p.NetTxBytes); err != nil {
				return err
			}
			p.OrgID = orgID
			p.At = time.Unix(0, atNS).UTC()
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// ServiceMetrics1h returns hourly service-level rollups from service_metrics_1h in hot.db.
func (s *Store) ServiceMetrics1h(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time) ([]core.ServiceMetricRollupPoint, error) {
	var out []core.ServiceMetricRollupPoint
	err := s.WithOrgHot(ctx, orgID, orgSlug, false, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT hour_utc, cpu_milli_avg, cpu_milli_max, memory_mb_avg, memory_mb_max,
			net_rx_bytes, net_tx_bytes, replicas_avg_x10, replicas_max, sample_count
			FROM service_metrics_1h
			WHERE service_id = ? AND environment_id = ? AND hour_utc >= ? AND hour_utc <= ?
			ORDER BY hour_utc ASC`, serviceID, envID, utcHourStart(from), utcHourStart(to))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p core.ServiceMetricRollupPoint
			var hourTS, repX10 int64
			if err := rows.Scan(&hourTS, &p.CPUMilliAvg, &p.CPUMilliMax, &p.MemoryMBAvg, &p.MemoryMBMax,
				&p.NetRxBytes, &p.NetTxBytes, &repX10, &p.ReplicasMax, &p.SampleCount); err != nil {
				return err
			}
			p.At = time.Unix(hourTS, 0).UTC()
			p.ReplicasAvg = float64(repX10) / 10.0
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// ServiceMetrics1d returns daily service-level rollups across stats-<YYYY>.db (up to 3 years)
// plus live unrolled days from service_metrics_1h.
func (s *Store) ServiceMetrics1d(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time) ([]core.ServiceMetricRollupPoint, error) {
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return nil, err
	}
	defer release()
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	now := s.now()
	fromDay := utcDayStart(from)
	toDay := utcDayStart(to) + daySec
	byDay := map[int64]core.ServiceMetricRollupPoint{}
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
		rows, err := ydb.QueryContext(ctx, `SELECT day_utc, cpu_milli_avg, cpu_milli_max, memory_mb_avg, memory_mb_max,
			net_rx_bytes, net_tx_bytes, replicas_avg_x10, replicas_max, sample_count
			FROM service_metrics_1d
			WHERE service_id = ? AND environment_id = ? AND day_utc >= ? AND day_utc < ?
			ORDER BY day_utc ASC`, serviceID, envID, fromDay, toDay)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p core.ServiceMetricRollupPoint
			var d, repX10 int64
			if err := rows.Scan(&d, &p.CPUMilliAvg, &p.CPUMilliMax, &p.MemoryMBAvg, &p.MemoryMBMax,
				&p.NetRxBytes, &p.NetTxBytes, &repX10, &p.ReplicasMax, &p.SampleCount); err != nil {
				_ = rows.Close()
				return nil, err
			}
			p.At = time.Unix(d, 0).UTC()
			p.ReplicasAvg = float64(repX10) / 10.0
			byDay[d] = p
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	// Merge live/unrolled/dirty hours from hot.db service_metrics_1h, pushing watermark bounds into SQL.
	hdb, err := h.getHotReadDB(ctx, now)
	if err != nil {
		return nil, err
	}
	if hdb != nil {
		watermark := loadWatermark(ctx, hdb, "svc_metrics_1d")
		dirty := loadDirtyDays(ctx, hdb, "svc_metrics_1d")
		for d := range dirty {
			delete(byDay, d)
		}
		ranges := hotScanRanges(fromDay, toDay, watermark, dirty, missingYears)
		if len(ranges) > 0 {
			var q strings.Builder
			q.WriteString(`SELECT (hour_utc / 86400) * 86400 AS day_utc,
				SUM(cpu_milli_avg * sample_count), MAX(cpu_milli_max),
				SUM(memory_mb_avg * sample_count), MAX(memory_mb_max),
				SUM(net_rx_bytes), SUM(net_tx_bytes),
				SUM(replicas_avg_x10 * sample_count), MAX(replicas_max),
				SUM(sample_count)
				FROM service_metrics_1h
				WHERE service_id = ? AND environment_id = ? AND (`)
			args := appendSecRangeClause(&q, "hour_utc", ranges, []any{serviceID, envID})
			q.WriteString(`) GROUP BY day_utc`)
			rows, err := hdb.QueryContext(ctx, q.String(), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var d, cpuSum, cpuMax, memSum, memMax, rx, tx, repSum, samples int64
				var repMax int
				if err := rows.Scan(&d, &cpuSum, &cpuMax, &memSum, &memMax, &rx, &tx, &repSum, &repMax, &samples); err != nil {
					_ = rows.Close()
					return nil, err
				}
				if samples <= 0 {
					continue
				}
				if _, exists := byDay[d]; exists && d < watermark && !dirty[d] {
					continue
				}
				byDay[d] = core.ServiceMetricRollupPoint{
					At:          time.Unix(d, 0).UTC(),
					CPUMilliAvg: cpuSum / samples,
					CPUMilliMax: cpuMax,
					MemoryMBAvg: memSum / samples,
					MemoryMBMax: memMax,
					NetRxBytes:  rx,
					NetTxBytes:  tx,
					ReplicasAvg: float64(repSum/samples) / 10.0,
					ReplicasMax: repMax,
					SampleCount: samples,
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
	out := make([]core.ServiceMetricRollupPoint, 0, len(keys))
	for _, d := range keys {
		out = append(out, byDay[d])
	}
	return out, nil
}

// RollupServiceMetrics rolls completed hours (metrics_1m -> service_metrics_1h) and completed
// days (service_metrics_1h -> stats-<YYYY>.db service_metrics_1d).
func (s *Store) RollupServiceMetrics(ctx context.Context, orgID, orgSlug string, now time.Time) error {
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
	return h.rollupServiceMetricsLocked(ctx, now)
}

func (h *orgHandle) rollupServiceMetricsLocked(ctx context.Context, now time.Time) error {
	hdb, err := h.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}

	// Leave a 2-minute grace window after each hour/day boundary so HH:59 samples flushed late
	// land in their hour bucket before hourly and daily watermarks advance past them.
	graceNow := now.Add(-2 * time.Minute)
	curHour := utcHourStart(graceNow)
	todaySec := utcDayStart(graceNow)
	wm1h := loadWatermark(ctx, hdb, "svc_metrics_1h")
	pruned1m := loadWatermark(ctx, hdb, "svc_metrics_1m_pruned_before")
	pruned1h := loadWatermark(ctx, hdb, "svc_metrics_1h_pruned_before")

	// Step A: metrics_1m -> service_metrics_1h for all completed hours >= wm1h plus dirty hours.
	hoursSet := map[int64]bool{}
	hRows, err := hdb.QueryContext(ctx, `SELECT DISTINCT (at / 3600000000000) * 3600
		FROM metrics_1m WHERE service_id != '' AND at >= ? AND at < ? ORDER BY 1 ASC`,
		max(wm1h, pruned1m)*1e9, curHour*1e9)
	if err != nil {
		return err
	}
	for hRows.Next() {
		var hr int64
		if err := hRows.Scan(&hr); err != nil {
			_ = hRows.Close()
			return err
		}
		hoursSet[hr] = true
	}
	if err := hRows.Err(); err != nil {
		_ = hRows.Close()
		return err
	}
	_ = hRows.Close()
	for hr := range loadDirtyHours(ctx, hdb, "svc_metrics_1h") {
		if hr < pruned1m {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_hours WHERE dataset = 'svc_metrics_1h' AND hour_utc = ?`, hr)
			continue
		}
		if hr < curHour {
			hoursSet[hr] = true
		}
	}
	hours := make([]int64, 0, len(hoursSet))
	for hr := range hoursSet {
		hours = append(hours, hr)
	}
	sort.Slice(hours, func(i, j int) bool { return hours[i] < hours[j] })

	type svcEnv struct{ svc, env string }
	type minTotals struct {
		cpu      int64
		mem      int64
		replicas int
	}
	type netPrev struct{ rx, tx int64 }
	type sampleRow struct {
		inst, svc, env          string
		atNS, cpu, mem, rx, tx int64
	}

	// Carry forward the latest net counter baseline per instance across contiguous hours so
	// multi-hour rollups avoid N+1 baseline lookups.
	prev := map[string]netPrev{}
	prevAtNS := map[string]int64{}
	var lastHr int64
	hasLastHr := false
	var baseStmt *sql.Stmt
	if len(hours) > 0 {
		baseStmt, err = hdb.PrepareContext(ctx, `SELECT at, net_rx_bytes, net_tx_bytes
			FROM metrics_1m
			WHERE instance_id = ? AND at < ? AND at >= ?
			ORDER BY at DESC LIMIT 1`)
		if err != nil {
			return err
		}
		defer func() { _ = baseStmt.Close() }()
	}

	for _, hr := range hours {
		if hasLastHr && hr != lastHr+hourSec {
			clear(prev)
			clear(prevAtNS)
		}
		r, err := hdb.QueryContext(ctx, `SELECT instance_id, service_id, environment_id, at, cpu_milli, memory_mb, net_rx_bytes, net_tx_bytes
			FROM metrics_1m
			WHERE service_id != '' AND at >= ? AND at < ?
			ORDER BY instance_id, at ASC`, hr*1e9, (hr+hourSec)*1e9)
		if err != nil {
			return err
		}
		var hourSamples []sampleRow
		seenInst := map[string]bool{}
		for r.Next() {
			var sr sampleRow
			if err := r.Scan(&sr.inst, &sr.svc, &sr.env, &sr.atNS, &sr.cpu, &sr.mem, &sr.rx, &sr.tx); err != nil {
				_ = r.Close()
				return err
			}
			hourSamples = append(hourSamples, sr)
			seenInst[sr.inst] = true
		}
		if err := r.Err(); err != nil {
			_ = r.Close()
			return err
		}
		_ = r.Close()

		// Look back up to 24h for the most recent prior sample per instance as net baseline,
		// reusing carried-forward state when the previous contiguous hour was just processed.
		hrStartNS := hr * 1e9
		lookbackNS := (hr - daySec) * 1e9
		for inst := range seenInst {
			if pAt, ok := prevAtNS[inst]; ok {
				if pAt < lookbackNS {
					delete(prev, inst)
				}
				continue
			}
			var pat, prx, ptx int64
			if err := baseStmt.QueryRowContext(ctx, inst, hrStartNS, lookbackNS).Scan(&pat, &prx, &ptx); err == nil {
				prev[inst] = netPrev{rx: prx, tx: ptx}
				prevAtNS[inst] = pat
			} else {
				prevAtNS[inst] = -1
			}
		}

		byScopeMin := map[svcEnv]map[int64]*minTotals{}
		netRxByScope := map[svcEnv]int64{}
		netTxByScope := map[svcEnv]int64{}
		for _, sr := range hourSamples {
			var drx, dtx int64
			if p, ok := prev[sr.inst]; ok {
				if sr.rx >= p.rx {
					drx = sr.rx - p.rx
				} else {
					drx = sr.rx
				}
				if sr.tx >= p.tx {
					dtx = sr.tx - p.tx
				} else {
					dtx = sr.tx
				}
			}
			// If no prior baseline exists within 24h, treat the first sample as baseline (0 delta)
			// so lifetime cumulative counters are never attributed to a single hour.
			prev[sr.inst] = netPrev{rx: sr.rx, tx: sr.tx}
			prevAtNS[sr.inst] = sr.atNS

			sk := svcEnv{svc: sr.svc, env: sr.env}
			netRxByScope[sk] += drx
			netTxByScope[sk] += dtx
			minBucket := sr.atNS / 60_000_000_000
			mins := byScopeMin[sk]
			if mins == nil {
				mins = map[int64]*minTotals{}
				byScopeMin[sk] = mins
			}
			mt := mins[minBucket]
			if mt == nil {
				mt = &minTotals{}
				mins[minBucket] = mt
			}
			mt.cpu += sr.cpu
			mt.mem += sr.mem
			mt.replicas++
		}

		tx, err := hdb.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		ins1h, err := tx.PrepareContext(ctx, `INSERT INTO service_metrics_1h(
			service_id, environment_id, hour_utc,
			cpu_milli_avg, cpu_milli_max, memory_mb_avg, memory_mb_max,
			net_rx_bytes, net_tx_bytes, replicas_avg_x10, replicas_max, sample_count)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(service_id, environment_id, hour_utc) DO UPDATE SET
				cpu_milli_avg=excluded.cpu_milli_avg, cpu_milli_max=excluded.cpu_milli_max,
				memory_mb_avg=excluded.memory_mb_avg, memory_mb_max=excluded.memory_mb_max,
				net_rx_bytes=excluded.net_rx_bytes, net_tx_bytes=excluded.net_tx_bytes,
				replicas_avg_x10=excluded.replicas_avg_x10, replicas_max=excluded.replicas_max,
				sample_count=excluded.sample_count`)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		for sk, mins := range byScopeMin {
			var cpuSum, cpuMax, memSum, memMax, repSum, count int64
			var repMax int
			for _, mt := range mins {
				cpuSum += mt.cpu
				if mt.cpu > cpuMax {
					cpuMax = mt.cpu
				}
				memSum += mt.mem
				if mt.mem > memMax {
					memMax = mt.mem
				}
				repSum += int64(mt.replicas) * 10
				if mt.replicas > repMax {
					repMax = mt.replicas
				}
				count++
			}
			if count == 0 {
				continue
			}
			if _, err := ins1h.ExecContext(ctx,
				sk.svc, sk.env, hr,
				cpuSum/count, cpuMax, memSum/count, memMax,
				netRxByScope[sk], netTxByScope[sk], repSum/count, repMax, count); err != nil {
				_ = ins1h.Close()
				_ = tx.Rollback()
				return err
			}
		}
		_ = ins1h.Close()
		_, _ = tx.ExecContext(ctx, `DELETE FROM dirty_hours WHERE dataset = 'svc_metrics_1h' AND hour_utc = ?`, hr)
		if day := (hr / daySec) * daySec; day < todaySec && day >= pruned1h {
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('svc_metrics_1d', ?)`, day)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		lastHr = hr
		hasLastHr = true
	}
	if wm1h < curHour {
		if err := saveWatermark(ctx, hdb, "svc_metrics_1h", curHour, now); err != nil {
			return err
		}
	}

	// Step B: service_metrics_1h -> stats-<YYYY>.db service_metrics_1d for completed days.
	wm1d := loadWatermark(ctx, hdb, "svc_metrics_1d")
	daysSet := map[int64]bool{}
	dRows, err := hdb.QueryContext(ctx, `SELECT DISTINCT (hour_utc / 86400) * 86400
		FROM service_metrics_1h WHERE hour_utc >= ? AND hour_utc < ?`, max(wm1d, pruned1h), todaySec)
	if err != nil {
		return err
	}
	for dRows.Next() {
		var d int64
		if err := dRows.Scan(&d); err != nil {
			_ = dRows.Close()
			return err
		}
		daysSet[d] = true
	}
	if err := dRows.Err(); err != nil {
		_ = dRows.Close()
		return err
	}
	_ = dRows.Close()
	existingDirty := loadDirtyDays(ctx, hdb, "svc_metrics_1d")
	for d := range existingDirty {
		if d < pruned1h {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'svc_metrics_1d' AND day_utc = ?`, d)
			delete(existingDirty, d)
			continue
		}
		if d < todaySec {
			daysSet[d] = true
		}
	}

	days := make([]int64, 0, len(daysSet))
	for d := range daysSet {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })

	for _, day := range days {
		year := time.Unix(day, 0).UTC().Year()
		ydb, err := h.getYearDB(ctx, year, true, now)
		if errors.Is(err, ErrShardSealed) {
			// Keep day marked dirty while inside hot 1h retention so ServiceMetrics1d folds
			// late-arriving sealed-year rows from service_metrics_1h until hot pruning passes day.
			if !existingDirty[day] {
				_, _ = hdb.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('svc_metrics_1d', ?)`, day)
			}
			continue
		}
		if err != nil {
			return err
		}
		r, err := hdb.QueryContext(ctx, `SELECT service_id, environment_id,
			SUM(cpu_milli_avg * sample_count), MAX(cpu_milli_max),
			SUM(memory_mb_avg * sample_count), MAX(memory_mb_max),
			SUM(net_rx_bytes), SUM(net_tx_bytes),
			SUM(replicas_avg_x10 * sample_count), MAX(replicas_max),
			SUM(sample_count)
			FROM service_metrics_1h WHERE hour_utc >= ? AND hour_utc < ?
			GROUP BY service_id, environment_id`, day, day+daySec)
		if err != nil {
			return err
		}
		type dayRow struct {
			svc, env                              string
			cpuAvg, cpuMax, memAvg, memMax        int64
			rx, tx, repX10, samples               int64
			repMax                                int
		}
		var batch []dayRow
		for r.Next() {
			var svc, env string
			var cpuSum, cpuMax, memSum, memMax, rx, tx, repSum, samples int64
			var repMax int
			if err := r.Scan(&svc, &env, &cpuSum, &cpuMax, &memSum, &memMax, &rx, &tx, &repSum, &repMax, &samples); err != nil {
				_ = r.Close()
				return err
			}
			if samples <= 0 {
				continue
			}
			batch = append(batch, dayRow{
				svc: svc, env: env,
				cpuAvg: cpuSum / samples, cpuMax: cpuMax,
				memAvg: memSum / samples, memMax: memMax,
				rx: rx, tx: tx, repX10: repSum / samples, repMax: repMax, samples: samples,
			})
		}
		if err := r.Err(); err != nil {
			_ = r.Close()
			return err
		}
		_ = r.Close()

		if len(batch) > 0 {
			tx, err := ydb.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM service_metrics_1d WHERE day_utc = ?`, day); err != nil {
				_ = tx.Rollback()
				return err
			}
			ins1d, err := tx.PrepareContext(ctx, `INSERT INTO service_metrics_1d(
				service_id, environment_id, day_utc,
				cpu_milli_avg, cpu_milli_max, memory_mb_avg, memory_mb_max,
				net_rx_bytes, net_tx_bytes, replicas_avg_x10, replicas_max, sample_count)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			for _, row := range batch {
				if _, err := ins1d.ExecContext(ctx,
					row.svc, row.env, day,
					row.cpuAvg, row.cpuMax, row.memAvg, row.memMax,
					row.rx, row.tx, row.repX10, row.repMax, row.samples); err != nil {
					_ = ins1d.Close()
					_ = tx.Rollback()
					return err
				}
			}
			_ = ins1d.Close()
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'svc_metrics_1d' AND day_utc = ?`, day)
	}
	if wm1d < todaySec {
		return saveWatermark(ctx, hdb, "svc_metrics_1d", todaySec, now)
	}
	return nil
}

// PruneServiceMetrics deletes expired 1m and 1h service metric rows after rolling them up.
func (s *Store) PruneServiceMetrics(ctx context.Context, orgID, orgSlug string, hot1mDays, hot1hDays int, now time.Time) error {
	return s.pruneServiceMetrics(ctx, orgID, orgSlug, hot1mDays, hot1hDays, now, true)
}

func (s *Store) pruneServiceMetrics(ctx context.Context, orgID, orgSlug string, hot1mDays, hot1hDays int, now time.Time, reclaim bool) error {
	if hot1mDays <= 0 {
		hot1mDays = core.TelemetryDefaultMetrics1mDays
	}
	if hot1hDays <= 0 {
		hot1hDays = core.TelemetryDefaultMetrics1hDays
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

	if err := h.rollupServiceMetricsLocked(ctx, now); err != nil {
		return err
	}
	hdb, err := h.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}
	if wm1h := loadWatermark(ctx, hdb, "svc_metrics_1h"); wm1h > 0 {
		cut1m := min(now.Add(-time.Duration(hot1mDays)*24*time.Hour).Unix(), wm1h)
		if err := advanceWatermark(ctx, hdb, "svc_metrics_1m_pruned_before", cut1m, now); err != nil {
			return err
		}
		if _, err := deleteInChunksYielding(ctx, &h.writeMu, hdb,
			`DELETE FROM metrics_1m WHERE (instance_id, at) IN (SELECT instance_id, at FROM metrics_1m WHERE at < ? LIMIT ?)`,
			cut1m*1e9, telemetryPruneChunk); err != nil {
			return err
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_hours WHERE dataset = 'svc_metrics_1h' AND hour_utc < ?`, cut1m)
	}
	if wm1d := loadWatermark(ctx, hdb, "svc_metrics_1d"); wm1d > 0 {
		cut1h := min(now.Add(-time.Duration(hot1hDays)*24*time.Hour).Unix(), wm1d)
		if err := advanceWatermark(ctx, hdb, "svc_metrics_1h_pruned_before", cut1h, now); err != nil {
			return err
		}
		if _, err := deleteInChunksYielding(ctx, &h.writeMu, hdb,
			`DELETE FROM service_metrics_1h WHERE (service_id, environment_id, hour_utc) IN (SELECT service_id, environment_id, hour_utc FROM service_metrics_1h WHERE hour_utc < ? LIMIT ?)`,
			cut1h, telemetryPruneChunk); err != nil {
			return err
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'svc_metrics_1d' AND day_utc < ?`, cut1h)
	}
	if reclaim {
		ReclaimDB(ctx, hdb)
	}
	return nil
}

// ---------- Node Metrics (system/hot.db -> system/stats-<YYYY>.db) ----------

// PutNodeMetrics persists 1-minute node memory samples into telemetry/system/hot.db.
func (s *Store) PutNodeMetrics(ctx context.Context, points []store.NodeMetricPoint) error {
	if len(points) == 0 {
		return nil
	}
	now := s.now()
	curHour := utcHourStart(now.Add(-2 * time.Minute))
	todaySec := utcDayStart(now)
	return s.WithSystemHot(ctx, true, func(db *sql.DB) error {
		pruned1m := loadWatermark(ctx, db, "node_metrics_1m_pruned_before")
		pruned1h := loadWatermark(ctx, db, "node_metrics_1h_pruned_before")
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		insStmt, err := tx.PrepareContext(ctx, `INSERT INTO node_metrics_1m(
			node_id, at, detailed, mem_total_mb, mem_used_mb, workloads_mb, buildkit_mb,
			ingress_mb, proxies_mb, registry_mb, agent_mb, panel_mb, system_other_mb, headscale_mb)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(node_id, at) DO UPDATE SET
				detailed=excluded.detailed, mem_total_mb=excluded.mem_total_mb, mem_used_mb=excluded.mem_used_mb,
				workloads_mb=excluded.workloads_mb, buildkit_mb=excluded.buildkit_mb, ingress_mb=excluded.ingress_mb,
				proxies_mb=excluded.proxies_mb, registry_mb=excluded.registry_mb, agent_mb=excluded.agent_mb,
				panel_mb=excluded.panel_mb, system_other_mb=excluded.system_other_mb,
				headscale_mb=excluded.headscale_mb`)
		if err != nil {
			return err
		}
		defer func() { _ = insStmt.Close() }()
		dirtyHours := map[int64]bool{}
		dirty := map[int64]bool{}
		for _, p := range points {
			if p.NodeID == "" || p.At.IsZero() {
				continue
			}
			det := 0
			if p.Detailed {
				det = 1
			}
			if _, err := insStmt.ExecContext(ctx,
				p.NodeID, p.At.UTC().UnixNano(), det, p.TotalMB, p.UsedMB, p.WorkloadsMB, p.BuildkitMB,
				p.IngressMB, p.ProxiesMB, p.RegistryMB, p.AgentMB, p.PanelMB, p.SystemOtherMB, p.HeadscaleMB); err != nil {
				return err
			}
			if hr := utcHourStart(p.At); hr < curHour && hr >= pruned1m {
				dirtyHours[hr] = true
			}
			if d := utcDayStart(p.At); d < todaySec && d >= pruned1h {
				dirty[d] = true
			}
		}
		for hr := range dirtyHours {
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_hours(dataset, hour_utc) VALUES ('node_metrics_1h', ?)`, hr)
		}
		for d := range dirty {
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('node_metrics_1d', ?)`, d)
		}
		return tx.Commit()
	})
}

// NodeMetrics1m queries 1-minute node memory points from telemetry/system/hot.db.
func (s *Store) NodeMetrics1m(ctx context.Context, nodeID string, since time.Time) ([]store.NodeMetricPoint, error) {
	var out []store.NodeMetricPoint
	err := s.WithSystemHot(ctx, false, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT node_id, at, detailed, mem_total_mb, mem_used_mb, workloads_mb,
			buildkit_mb, ingress_mb, proxies_mb, registry_mb, agent_mb, panel_mb, system_other_mb, headscale_mb
			FROM node_metrics_1m WHERE node_id = ? AND at >= ? ORDER BY at ASC`, nodeID, since.UTC().UnixNano())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p store.NodeMetricPoint
			var atNS int64
			var det int
			if err := rows.Scan(&p.NodeID, &atNS, &det, &p.TotalMB, &p.UsedMB, &p.WorkloadsMB, &p.BuildkitMB,
				&p.IngressMB, &p.ProxiesMB, &p.RegistryMB, &p.AgentMB, &p.PanelMB, &p.SystemOtherMB, &p.HeadscaleMB); err != nil {
				return err
			}
			p.At = time.Unix(0, atNS).UTC()
			p.Detailed = det != 0
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// LatestNodeMetrics returns the newest 1-minute point per node since `since`.
func (s *Store) LatestNodeMetrics(ctx context.Context, since time.Time) (map[string]store.NodeMetricPoint, error) {
	out := map[string]store.NodeMetricPoint{}
	err := s.WithSystemHot(ctx, false, func(db *sql.DB) error {
		sinceNS := since.UTC().UnixNano()
		// Loose index skip-scan over PRIMARY KEY (node_id, at) WITHOUT ROWID: O(nodes * log N)
		// B-tree seeks instead of scanning all 1-minute rows with a correlated subquery.
		rows, err := db.QueryContext(ctx, `WITH RECURSIVE nodes(nid) AS (
			SELECT MIN(node_id) FROM node_metrics_1m
			UNION ALL
			SELECT (SELECT MIN(node_id) FROM node_metrics_1m WHERE node_id > nid)
			FROM nodes WHERE nid IS NOT NULL
		)
		SELECT m.node_id, m.at, m.detailed, m.mem_total_mb, m.mem_used_mb,
			m.workloads_mb, m.buildkit_mb, m.ingress_mb, m.proxies_mb, m.registry_mb, m.agent_mb, m.panel_mb, m.system_other_mb, m.headscale_mb
		FROM nodes n
		JOIN node_metrics_1m m
		  ON m.node_id = n.nid
		 AND m.at = (SELECT MAX(at) FROM node_metrics_1m WHERE node_id = n.nid AND at >= ?)
		WHERE n.nid IS NOT NULL`, sinceNS)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p store.NodeMetricPoint
			var atNS int64
			var det int
			if err := rows.Scan(&p.NodeID, &atNS, &det, &p.TotalMB, &p.UsedMB, &p.WorkloadsMB, &p.BuildkitMB,
				&p.IngressMB, &p.ProxiesMB, &p.RegistryMB, &p.AgentMB, &p.PanelMB, &p.SystemOtherMB, &p.HeadscaleMB); err != nil {
				return err
			}
			p.At = time.Unix(0, atNS).UTC()
			p.Detailed = det != 0
			out[p.NodeID] = p
		}
		return rows.Err()
	})
	return out, err
}

// NodeMetrics1h queries hourly node rollups from telemetry/system/hot.db.
func (s *Store) NodeMetrics1h(ctx context.Context, nodeID string, from, to time.Time) ([]core.NodeMetricRollupPoint, error) {
	var out []core.NodeMetricRollupPoint
	err := s.WithSystemHot(ctx, false, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT hour_utc, detailed, mem_total_mb, mem_used_mb_avg, mem_used_mb_max,
			workloads_mb_avg, workloads_mb_max, buildkit_mb_avg, ingress_mb_avg, proxies_mb_avg,
			registry_mb_avg, agent_mb_avg, panel_mb_avg, system_other_mb_avg, headscale_mb_avg, sample_count
			FROM node_metrics_1h WHERE node_id = ? AND hour_utc >= ? AND hour_utc <= ? ORDER BY hour_utc ASC`,
			nodeID, utcHourStart(from), utcHourStart(to))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p core.NodeMetricRollupPoint
			var hr int64
			var det int
			if err := rows.Scan(&hr, &det, &p.TotalMB, &p.UsedMBAvg, &p.UsedMBMax, &p.WorkloadsMBAvg, &p.WorkloadsMBMax,
				&p.BuildkitMBAvg, &p.IngressMBAvg, &p.ProxiesMBAvg, &p.RegistryMBAvg, &p.AgentMBAvg, &p.PanelMBAvg,
				&p.SystemOtherMBAvg, &p.HeadscaleMBAvg, &p.SampleCount); err != nil {
				return err
			}
			p.NodeID = nodeID
			p.At = time.Unix(hr, 0).UTC()
			p.Detailed = det != 0
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// NodeMetrics1d queries daily node rollups across system/stats-<YYYY>.db (up to 3 years).
func (s *Store) NodeMetrics1d(ctx context.Context, nodeID string, from, to time.Time) ([]core.NodeMetricRollupPoint, error) {
	s.sys.writeMu.RLock()
	defer s.sys.writeMu.RUnlock()

	now := s.now()
	fromDay := utcDayStart(from)
	toDay := utcDayStart(to) + daySec
	byDay := map[int64]core.NodeMetricRollupPoint{}
	var missingYears []int

	for _, y := range YearRange(from, to) {
		ydb, err := s.sys.getYearDB(ctx, y, false, now)
		if err != nil {
			return nil, err
		}
		if ydb == nil {
			missingYears = append(missingYears, y)
			continue
		}
		headscale := "headscale_mb_avg"
		if have, err := hasColumn(ctx, ydb, "node_metrics_1d", headscale); err != nil {
			return nil, err
		} else if !have {
			headscale = "NULL" // written before the column existed, and sealed or not yet reopened
		}
		rows, err := ydb.QueryContext(ctx, `SELECT day_utc, detailed, mem_total_mb, mem_used_mb_avg, mem_used_mb_max,
			workloads_mb_avg, workloads_mb_max, buildkit_mb_avg, ingress_mb_avg, proxies_mb_avg,
			registry_mb_avg, agent_mb_avg, panel_mb_avg, system_other_mb_avg, `+headscale+`, sample_count
			FROM node_metrics_1d WHERE node_id = ? AND day_utc >= ? AND day_utc < ? ORDER BY day_utc ASC`,
			nodeID, fromDay, toDay)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p core.NodeMetricRollupPoint
			var d int64
			var det int
			if err := rows.Scan(&d, &det, &p.TotalMB, &p.UsedMBAvg, &p.UsedMBMax, &p.WorkloadsMBAvg, &p.WorkloadsMBMax,
				&p.BuildkitMBAvg, &p.IngressMBAvg, &p.ProxiesMBAvg, &p.RegistryMBAvg, &p.AgentMBAvg, &p.PanelMBAvg,
				&p.SystemOtherMBAvg, &p.HeadscaleMBAvg, &p.SampleCount); err != nil {
				_ = rows.Close()
				return nil, err
			}
			p.NodeID = nodeID
			p.At = time.Unix(d, 0).UTC()
			p.Detailed = det != 0
			byDay[d] = p
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	// Fold unrolled/dirty hours from system/hot.db, pushing watermark bounds into SQL.
	hdb, err := s.sys.getHotReadDB(ctx, now)
	if err != nil {
		return nil, err
	}
	if hdb != nil {
		wm := loadWatermark(ctx, hdb, "node_metrics_1d")
		dirty := loadDirtyDays(ctx, hdb, "node_metrics_1d")
		for d := range dirty {
			delete(byDay, d)
		}
		ranges := hotScanRanges(fromDay, toDay, wm, dirty, missingYears)
		if len(ranges) > 0 {
			var q strings.Builder
			q.WriteString(`SELECT (hour_utc / 86400) * 86400 AS day_utc,
				MAX(detailed), MAX(mem_total_mb),
				SUM(mem_used_mb_avg * sample_count), MAX(mem_used_mb_max),
				SUM(workloads_mb_avg * sample_count), MAX(workloads_mb_max),
				SUM(buildkit_mb_avg * sample_count), SUM(ingress_mb_avg * sample_count),
				SUM(proxies_mb_avg * sample_count), SUM(registry_mb_avg * sample_count),
				SUM(agent_mb_avg * sample_count), SUM(panel_mb_avg * sample_count),
				SUM(system_other_mb_avg * sample_count), SUM(headscale_mb_avg * sample_count), SUM(sample_count)
				FROM node_metrics_1h WHERE node_id = ? AND (`)
			args := appendSecRangeClause(&q, "hour_utc", ranges, []any{nodeID})
			q.WriteString(`) GROUP BY day_utc`)
			rows, err := hdb.QueryContext(ctx, q.String(), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var d, det, total, usedS, usedM, wlS, wlM, bkS, ingS, prxS, regS, agS, panS, othS, samples int64
				var hsS *int64
				if err := rows.Scan(&d, &det, &total, &usedS, &usedM, &wlS, &wlM, &bkS, &ingS, &prxS, &regS, &agS, &panS, &othS, &hsS, &samples); err != nil {
					_ = rows.Close()
					return nil, err
				}
				if samples <= 0 {
					continue
				}
				if _, exists := byDay[d]; exists && d < wm && !dirty[d] {
					continue
				}
				byDay[d] = core.NodeMetricRollupPoint{
					NodeID: nodeID, At: time.Unix(d, 0).UTC(), Detailed: det != 0, TotalMB: total,
					UsedMBAvg: usedS / samples, UsedMBMax: usedM,
					WorkloadsMBAvg: wlS / samples, WorkloadsMBMax: wlM,
					BuildkitMBAvg: bkS / samples, IngressMBAvg: ingS / samples,
					ProxiesMBAvg: prxS / samples, RegistryMBAvg: regS / samples,
					AgentMBAvg: agS / samples, PanelMBAvg: panS / samples,
					SystemOtherMBAvg: othS / samples, HeadscaleMBAvg: divided(hsS, samples), SampleCount: samples,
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
	out := make([]core.NodeMetricRollupPoint, 0, len(keys))
	for _, d := range keys {
		out = append(out, byDay[d])
	}
	return out, nil
}

// divided is sum / n, nil for a sum over values that were never reported. Headscale's averages
// are over all samples, like the other parts': only then do the parts add up to the used memory.
func divided(sum *int64, n int64) *int64 {
	if sum == nil {
		return nil
	}
	v := *sum / n
	return &v
}

// RollupNodeMetrics rolls completed system node_metrics_1m -> 1h -> yearly stats-<YYYY>.db 1d.
func (s *Store) RollupNodeMetrics(ctx context.Context, now time.Time) error {
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	s.sys.writeMu.Lock()
	defer s.sys.writeMu.Unlock()
	return s.rollupNodeMetricsLocked(ctx, now)
}

func (s *Store) rollupNodeMetricsLocked(ctx context.Context, now time.Time) error {
	hdb, err := s.sys.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}
	graceNow := now.Add(-2 * time.Minute)
	curHour := utcHourStart(graceNow)
	todaySec := utcDayStart(graceNow)
	wm1h := loadWatermark(ctx, hdb, "node_metrics_1h")
	pruned1m := loadWatermark(ctx, hdb, "node_metrics_1m_pruned_before")
	pruned1h := loadWatermark(ctx, hdb, "node_metrics_1h_pruned_before")

	hoursSet := map[int64]bool{}
	hRows, err := hdb.QueryContext(ctx, `SELECT DISTINCT (at / 3600000000000) * 3600
		FROM node_metrics_1m WHERE at >= ? AND at < ?`, max(wm1h, pruned1m)*1e9, curHour*1e9)
	if err != nil {
		return err
	}
	for hRows.Next() {
		var hr int64
		if err := hRows.Scan(&hr); err != nil {
			_ = hRows.Close()
			return err
		}
		hoursSet[hr] = true
	}
	if err := hRows.Err(); err != nil {
		_ = hRows.Close()
		return err
	}
	_ = hRows.Close()
	for hr := range loadDirtyHours(ctx, hdb, "node_metrics_1h") {
		if hr < pruned1m {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_hours WHERE dataset = 'node_metrics_1h' AND hour_utc = ?`, hr)
			continue
		}
		if hr < curHour {
			hoursSet[hr] = true
		}
	}
	hours := make([]int64, 0, len(hoursSet))
	for hr := range hoursSet {
		hours = append(hours, hr)
	}
	sort.Slice(hours, func(i, j int) bool { return hours[i] < hours[j] })

	for _, hr := range hours {
		if _, err := hdb.ExecContext(ctx, `INSERT INTO node_metrics_1h(
			node_id, hour_utc, detailed, mem_total_mb, mem_used_mb_avg, mem_used_mb_max,
			workloads_mb_avg, workloads_mb_max, buildkit_mb_avg, ingress_mb_avg, proxies_mb_avg,
			registry_mb_avg, agent_mb_avg, panel_mb_avg, system_other_mb_avg, headscale_mb_avg, sample_count)
			SELECT node_id, (at / 3600000000000) * 3600 AS hour_utc,
				MAX(detailed), MAX(mem_total_mb),
				CAST(AVG(mem_used_mb) AS INTEGER), MAX(mem_used_mb),
				CAST(AVG(workloads_mb) AS INTEGER), MAX(workloads_mb),
				CAST(AVG(buildkit_mb) AS INTEGER), CAST(AVG(ingress_mb) AS INTEGER),
				CAST(AVG(proxies_mb) AS INTEGER), CAST(AVG(registry_mb) AS INTEGER),
				CAST(AVG(agent_mb) AS INTEGER), CAST(AVG(panel_mb) AS INTEGER),
				CAST(AVG(system_other_mb) AS INTEGER), SUM(headscale_mb) / COUNT(*), COUNT(*)
			FROM node_metrics_1m
			WHERE at >= ? AND at < ?
			GROUP BY node_id, hour_utc
			ON CONFLICT(node_id, hour_utc) DO UPDATE SET
				detailed=excluded.detailed, mem_total_mb=excluded.mem_total_mb,
				mem_used_mb_avg=excluded.mem_used_mb_avg, mem_used_mb_max=excluded.mem_used_mb_max,
				workloads_mb_avg=excluded.workloads_mb_avg, workloads_mb_max=excluded.workloads_mb_max,
				buildkit_mb_avg=excluded.buildkit_mb_avg, ingress_mb_avg=excluded.ingress_mb_avg,
				proxies_mb_avg=excluded.proxies_mb_avg, registry_mb_avg=excluded.registry_mb_avg,
				agent_mb_avg=excluded.agent_mb_avg, panel_mb_avg=excluded.panel_mb_avg,
				system_other_mb_avg=excluded.system_other_mb_avg,
				headscale_mb_avg=excluded.headscale_mb_avg, sample_count=excluded.sample_count`,
			hr*1e9, (hr+hourSec)*1e9); err != nil {
			return err
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_hours WHERE dataset = 'node_metrics_1h' AND hour_utc = ?`, hr)
		if day := (hr / daySec) * daySec; day < todaySec && day >= pruned1h {
			_, _ = hdb.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('node_metrics_1d', ?)`, day)
		}
	}
	if wm1h < curHour {
		if err := saveWatermark(ctx, hdb, "node_metrics_1h", curHour, now); err != nil {
			return err
		}
	}

	wm1d := loadWatermark(ctx, hdb, "node_metrics_1d")
	daysSet := map[int64]bool{}
	rows, err := hdb.QueryContext(ctx, `SELECT DISTINCT (hour_utc / 86400) * 86400
		FROM node_metrics_1h WHERE hour_utc >= ? AND hour_utc < ?`, max(wm1d, pruned1h), todaySec)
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
	existingDirty := loadDirtyDays(ctx, hdb, "node_metrics_1d")
	for d := range existingDirty {
		if d < pruned1h {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'node_metrics_1d' AND day_utc = ?`, d)
			delete(existingDirty, d)
			continue
		}
		if d < todaySec {
			daysSet[d] = true
		}
	}

	days := make([]int64, 0, len(daysSet))
	for d := range daysSet {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })

	for _, day := range days {
		year := time.Unix(day, 0).UTC().Year()
		ydb, err := s.sys.getYearDB(ctx, year, true, now)
		if errors.Is(err, ErrShardSealed) {
			// Keep day marked dirty while inside hot 1h retention so NodeMetrics1d folds
			// late-arriving sealed-year rows from node_metrics_1h until hot pruning passes day.
			if !existingDirty[day] {
				_, _ = hdb.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('node_metrics_1d', ?)`, day)
			}
			continue
		}
		if err != nil {
			return err
		}
		r, err := hdb.QueryContext(ctx, `SELECT node_id, MAX(detailed), MAX(mem_total_mb),
			SUM(mem_used_mb_avg * sample_count), MAX(mem_used_mb_max),
			SUM(workloads_mb_avg * sample_count), MAX(workloads_mb_max),
			SUM(buildkit_mb_avg * sample_count), SUM(ingress_mb_avg * sample_count),
			SUM(proxies_mb_avg * sample_count), SUM(registry_mb_avg * sample_count),
			SUM(agent_mb_avg * sample_count), SUM(panel_mb_avg * sample_count),
			SUM(system_other_mb_avg * sample_count), SUM(headscale_mb_avg * sample_count), SUM(sample_count)
			FROM node_metrics_1h WHERE hour_utc >= ? AND hour_utc < ?
			GROUP BY node_id`, day, day+daySec)
		if err != nil {
			return err
		}
		type nRow struct {
			nodeID                                                                string
			det, total, usedA, usedM, wlA, wlM, bkA, ingA, prxA, regA, agA, panA, othA, samples int64
			hsA                                                                                 *int64
		}
		var batch []nRow
		for r.Next() {
			var id string
			var det, total, usedS, usedM, wlS, wlM, bkS, ingS, prxS, regS, agS, panS, othS, samples int64
			var hsS *int64
			if err := r.Scan(&id, &det, &total, &usedS, &usedM, &wlS, &wlM, &bkS, &ingS, &prxS, &regS, &agS, &panS, &othS, &hsS, &samples); err != nil {
				_ = r.Close()
				return err
			}
			if samples <= 0 {
				continue
			}
			batch = append(batch, nRow{
				nodeID: id, det: det, total: total,
				usedA: usedS / samples, usedM: usedM, wlA: wlS / samples, wlM: wlM,
				bkA: bkS / samples, ingA: ingS / samples, prxA: prxS / samples,
				regA: regS / samples, agA: agS / samples, panA: panS / samples, othA: othS / samples,
				hsA:     divided(hsS, samples),
				samples: samples,
			})
		}
		if err := r.Err(); err != nil {
			_ = r.Close()
			return err
		}
		_ = r.Close()

		if len(batch) > 0 {
			tx, err := ydb.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM node_metrics_1d WHERE day_utc = ?`, day); err != nil {
				_ = tx.Rollback()
				return err
			}
			ins1d, err := tx.PrepareContext(ctx, `INSERT INTO node_metrics_1d(
				node_id, day_utc, detailed, mem_total_mb, mem_used_mb_avg, mem_used_mb_max,
				workloads_mb_avg, workloads_mb_max, buildkit_mb_avg, ingress_mb_avg, proxies_mb_avg,
				registry_mb_avg, agent_mb_avg, panel_mb_avg, system_other_mb_avg, headscale_mb_avg, sample_count)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			for _, row := range batch {
				if _, err := ins1d.ExecContext(ctx,
					row.nodeID, day, row.det, row.total, row.usedA, row.usedM, row.wlA, row.wlM,
					row.bkA, row.ingA, row.prxA, row.regA, row.agA, row.panA, row.othA, row.hsA, row.samples); err != nil {
					_ = ins1d.Close()
					_ = tx.Rollback()
					return err
				}
			}
			_ = ins1d.Close()
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'node_metrics_1d' AND day_utc = ?`, day)
	}
	if wm1d < todaySec {
		return saveWatermark(ctx, hdb, "node_metrics_1d", todaySec, now)
	}
	return nil
}

// PruneNodeMetrics rolls up and prunes expired 1m/1h node metrics in telemetry/system/hot.db.
func (s *Store) PruneNodeMetrics(ctx context.Context, hot1mDays, hot1hDays int, now time.Time) error {
	if hot1mDays <= 0 {
		hot1mDays = core.TelemetryDefaultMetrics1mDays
	}
	if hot1hDays <= 0 {
		hot1hDays = core.TelemetryDefaultMetrics1hDays
	}
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	s.sys.writeMu.Lock()
	defer s.sys.writeMu.Unlock()

	if err := s.rollupNodeMetricsLocked(ctx, now); err != nil {
		return err
	}
	hdb, err := s.sys.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}
	if wm1h := loadWatermark(ctx, hdb, "node_metrics_1h"); wm1h > 0 {
		cut1m := min(now.Add(-time.Duration(hot1mDays)*24*time.Hour).Unix(), wm1h)
		if err := advanceWatermark(ctx, hdb, "node_metrics_1m_pruned_before", cut1m, now); err != nil {
			return err
		}
		if _, err := deleteInChunksYielding(ctx, &s.sys.writeMu, hdb,
			`DELETE FROM node_metrics_1m WHERE (node_id, at) IN (SELECT node_id, at FROM node_metrics_1m WHERE at < ? LIMIT ?)`,
			cut1m*1e9, telemetryPruneChunk); err != nil {
			return err
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_hours WHERE dataset = 'node_metrics_1h' AND hour_utc < ?`, cut1m)
	}
	if wm1d := loadWatermark(ctx, hdb, "node_metrics_1d"); wm1d > 0 {
		cut1h := min(now.Add(-time.Duration(hot1hDays)*24*time.Hour).Unix(), wm1d)
		if err := advanceWatermark(ctx, hdb, "node_metrics_1h_pruned_before", cut1h, now); err != nil {
			return err
		}
		if _, err := deleteInChunksYielding(ctx, &s.sys.writeMu, hdb,
			`DELETE FROM node_metrics_1h WHERE (node_id, hour_utc) IN (SELECT node_id, hour_utc FROM node_metrics_1h WHERE hour_utc < ? LIMIT ?)`,
			cut1h, telemetryPruneChunk); err != nil {
			return err
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'node_metrics_1d' AND day_utc < ?`, cut1h)
	}
	ReclaimDB(ctx, hdb)
	return nil
}

// ---------- HTTP Router Metrics (1m -> 1h -> 1d) ----------

// PutHTTPMetrics writes 1-minute HTTP router status counts into <org>/hot.db.
func (s *Store) PutHTTPMetrics(ctx context.Context, orgID, orgSlug string, points []store.HTTPMetric) error {
	if len(points) == 0 {
		return nil
	}
	now := s.now()
	curHour := utcHourStart(now.Add(-2 * time.Minute))
	todaySec := utcDayStart(now)
	return s.WithOrgHot(ctx, orgID, orgSlug, true, func(db *sql.DB) error {
		pruned1m := loadWatermark(ctx, db, "http_metrics_1m_pruned_before")
		pruned1h := loadWatermark(ctx, db, "http_metrics_1h_pruned_before")
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		insStmt, err := tx.PrepareContext(ctx, `INSERT INTO http_metrics_1m(
			service_id, environment_id, node_id, router, at, last_sample, seconds, statuses)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(service_id, environment_id, at, node_id, router)
			DO UPDATE SET last_sample=excluded.last_sample, seconds=excluded.seconds, statuses=excluded.statuses`)
		if err != nil {
			return err
		}
		defer func() { _ = insStmt.Close() }()
		dirtyHours := map[int64]bool{}
		dirty := map[int64]bool{}
		for _, p := range points {
			if p.Seconds <= 0 || p.Seconds > 120 || math.IsNaN(p.Seconds) || math.IsInf(p.Seconds, 0) || len(p.Statuses) > 500 {
				return core.ErrInvalid
			}
			for code, count := range p.Statuses {
				if code < 100 || code > 599 || count < 0 {
					return core.ErrInvalid
				}
			}
			b, err := json.Marshal(p.Statuses)
			if err != nil {
				return err
			}
			if _, err := insStmt.ExecContext(ctx,
				p.ServiceID, p.EnvironmentID, p.NodeID, p.Router, p.At.UTC().UnixNano(), p.LastSample.UTC().UnixNano(), p.Seconds, string(b)); err != nil {
				return err
			}
			if hr := utcHourStart(p.At); hr < curHour && hr >= pruned1m {
				dirtyHours[hr] = true
			}
			if d := utcDayStart(p.At); d < todaySec && d >= pruned1h {
				dirty[d] = true
			}
		}
		for hr := range dirtyHours {
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_hours(dataset, hour_utc) VALUES ('http_metrics_1h', ?)`, hr)
		}
		for d := range dirty {
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('http_metrics_1d', ?)`, d)
		}
		return tx.Commit()
	})
}

// HTTPMetrics1m queries 1m/5m/15m grouped HTTP router metrics from <org>/hot.db.
func (s *Store) HTTPMetrics1m(ctx context.Context, orgID, orgSlug, serviceID, envID string, since time.Time, resolution time.Duration) ([]store.HTTPMetric, error) {
	if resolution != time.Minute && resolution != 5*time.Minute && resolution != 15*time.Minute {
		return nil, core.ErrInvalid
	}
	var out []store.HTTPMetric
	resNS := int64(resolution)
	err := s.WithOrgHot(ctx, orgID, orgSlug, false, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT
			(at / ?) * ? AS bucket,
			MAX(last_sample) AS last_sample,
			CAST(j.key AS INTEGER) AS code,
			SUM(CAST(j.value AS INTEGER)) AS count,
			SUM(CAST(j.value AS REAL) / seconds) / COUNT(DISTINCT at) AS qps
			FROM http_metrics_1m, json_each(statuses) j
			WHERE service_id = ? AND environment_id = ? AND at >= ?
			GROUP BY bucket, code
			ORDER BY bucket ASC, code ASC`,
			resNS, resNS, serviceID, envID, since.UTC().UnixNano())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var atNS, lastNS, count int64
			var code int
			var qps float64
			if err := rows.Scan(&atNS, &lastNS, &code, &count, &qps); err != nil {
				return err
			}
			at := time.Unix(0, atNS).UTC()
			if len(out) == 0 || !out[len(out)-1].At.Equal(at) {
				out = append(out, store.HTTPMetric{At: at, Statuses: map[int]int64{}})
			}
			p := &out[len(out)-1]
			p.Statuses[code] = count
			p.QPS += qps
			if last := time.Unix(0, lastNS).UTC(); last.After(p.LastSample) {
				p.LastSample = last
			}
		}
		return rows.Err()
	})
	return out, err
}

// HTTPMetrics1h queries hourly HTTP rollups from <org>/hot.db.
func (s *Store) HTTPMetrics1h(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time) ([]core.HTTPMetricRollupPoint, error) {
	var out []core.HTTPMetricRollupPoint
	err := s.WithOrgHot(ctx, orgID, orgSlug, false, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT hour_utc, requests, avg_qps, peak_qps, status_2xx, status_3xx, status_4xx, status_5xx, statuses_json
			FROM http_metrics_1h
			WHERE service_id = ? AND environment_id = ? AND hour_utc >= ? AND hour_utc <= ?
			ORDER BY hour_utc ASC`, serviceID, envID, utcHourStart(from), utcHourStart(to))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p core.HTTPMetricRollupPoint
			var hr int64
			var stJSON string
			if err := rows.Scan(&hr, &p.Requests, &p.AvgQPS, &p.PeakQPS, &p.Status2xx, &p.Status3xx, &p.Status4xx, &p.Status5xx, &stJSON); err != nil {
				return err
			}
			p.At = time.Unix(hr, 0).UTC()
			p.Statuses = map[int]int64{}
			_ = json.Unmarshal([]byte(stJSON), &p.Statuses)
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// HTTPMetrics1d queries daily HTTP rollups across stats-<YYYY>.db (up to 3 years) + live hours.
func (s *Store) HTTPMetrics1d(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time) ([]core.HTTPMetricRollupPoint, error) {
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return nil, err
	}
	defer release()
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	now := s.now()
	fromDay := utcDayStart(from)
	toDay := utcDayStart(to) + daySec
	byDay := map[int64]core.HTTPMetricRollupPoint{}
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
		rows, err := ydb.QueryContext(ctx, `SELECT day_utc, requests, avg_qps, peak_qps, status_2xx, status_3xx, status_4xx, status_5xx, statuses_json
			FROM http_metrics_1d
			WHERE service_id = ? AND environment_id = ? AND day_utc >= ? AND day_utc < ?
			ORDER BY day_utc ASC`, serviceID, envID, fromDay, toDay)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p core.HTTPMetricRollupPoint
			var d int64
			var stJSON string
			if err := rows.Scan(&d, &p.Requests, &p.AvgQPS, &p.PeakQPS, &p.Status2xx, &p.Status3xx, &p.Status4xx, &p.Status5xx, &stJSON); err != nil {
				_ = rows.Close()
				return nil, err
			}
			p.At = time.Unix(d, 0).UTC()
			p.Statuses = map[int]int64{}
			_ = json.Unmarshal([]byte(stJSON), &p.Statuses)
			byDay[d] = p
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	// Fold unrolled/dirty hours from hot.db, pushing watermark bounds into SQL.
	hdb, err := h.getHotReadDB(ctx, now)
	if err != nil {
		return nil, err
	}
	if hdb != nil {
		wm := loadWatermark(ctx, hdb, "http_metrics_1d")
		dirty := loadDirtyDays(ctx, hdb, "http_metrics_1d")
		for d := range dirty {
			delete(byDay, d)
		}
		ranges := hotScanRanges(fromDay, toDay, wm, dirty, missingYears)
		if len(ranges) > 0 {
			var q strings.Builder
			q.WriteString(`SELECT hour_utc, requests, avg_qps, peak_qps, status_2xx, status_3xx, status_4xx, status_5xx, statuses_json
				FROM http_metrics_1h WHERE service_id = ? AND environment_id = ? AND (`)
			args := appendSecRangeClause(&q, "hour_utc", ranges, []any{serviceID, envID})
			q.WriteString(`) ORDER BY hour_utc ASC`)
			rows, err := hdb.QueryContext(ctx, q.String(), args...)
			if err != nil {
				return nil, err
			}
			type acc struct {
				p     core.HTTPMetricRollupPoint
				hours int
			}
			live := map[int64]*acc{}
			for rows.Next() {
				var hr, req, s2, s3, s4, s5 int64
				var aq, pq float64
				var stJSON string
				if err := rows.Scan(&hr, &req, &aq, &pq, &s2, &s3, &s4, &s5, &stJSON); err != nil {
					_ = rows.Close()
					return nil, err
				}
				d := (hr / daySec) * daySec
				if _, exists := byDay[d]; exists && d < wm && !dirty[d] {
					continue
				}
				a := live[d]
				if a == nil {
					a = &acc{p: core.HTTPMetricRollupPoint{At: time.Unix(d, 0).UTC(), Statuses: map[int]int64{}}}
					live[d] = a
				}
				a.p.Requests += req
				a.p.AvgQPS += aq
				if pq > a.p.PeakQPS {
					a.p.PeakQPS = pq
				}
				a.p.Status2xx += s2
				a.p.Status3xx += s3
				a.p.Status4xx += s4
				a.p.Status5xx += s5
				var m map[int]int64
				if json.Unmarshal([]byte(stJSON), &m) == nil {
					for code, c := range m {
						a.p.Statuses[code] += c
					}
				}
				a.hours++
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, err
			}
			_ = rows.Close()
			for d, a := range live {
				if a.hours > 0 {
					a.p.AvgQPS /= float64(a.hours)
				}
				byDay[d] = a.p
			}
		}
	}

	keys := make([]int64, 0, len(byDay))
	for d := range byDay {
		keys = append(keys, d)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	out := make([]core.HTTPMetricRollupPoint, 0, len(keys))
	for _, d := range keys {
		out = append(out, byDay[d])
	}
	return out, nil
}

// RollupHTTPMetrics rolls completed http_metrics_1m -> 1h -> yearly stats-<YYYY>.db 1d.
func (s *Store) RollupHTTPMetrics(ctx context.Context, orgID, orgSlug string, now time.Time) error {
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
	return h.rollupHTTPMetricsLocked(ctx, now)
}

func (h *orgHandle) rollupHTTPMetricsLocked(ctx context.Context, now time.Time) error {
	hdb, err := h.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}
	graceNow := now.Add(-2 * time.Minute)
	curHour := utcHourStart(graceNow)
	todaySec := utcDayStart(graceNow)
	wm1h := loadWatermark(ctx, hdb, "http_metrics_1h")
	pruned1m := loadWatermark(ctx, hdb, "http_metrics_1m_pruned_before")
	pruned1h := loadWatermark(ctx, hdb, "http_metrics_1h_pruned_before")

	// Step A: http_metrics_1m -> http_metrics_1h (new completed hours + dirty hours).
	hoursSet := map[int64]bool{}
	hRows, err := hdb.QueryContext(ctx, `SELECT DISTINCT (at / 3600000000000) * 3600
		FROM http_metrics_1m WHERE at >= ? AND at < ?`, max(wm1h, pruned1m)*1e9, curHour*1e9)
	if err != nil {
		return err
	}
	for hRows.Next() {
		var hr int64
		if err := hRows.Scan(&hr); err != nil {
			_ = hRows.Close()
			return err
		}
		hoursSet[hr] = true
	}
	if err := hRows.Err(); err != nil {
		_ = hRows.Close()
		return err
	}
	_ = hRows.Close()
	for hr := range loadDirtyHours(ctx, hdb, "http_metrics_1h") {
		if hr < pruned1m {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_hours WHERE dataset = 'http_metrics_1h' AND hour_utc = ?`, hr)
			continue
		}
		if hr < curHour {
			hoursSet[hr] = true
		}
	}
	hours := make([]int64, 0, len(hoursSet))
	for hr := range hoursSet {
		hours = append(hours, hr)
	}
	sort.Slice(hours, func(i, j int) bool { return hours[i] < hours[j] })

	type hKey struct {
		svc, env string
		hour     int64
	}
	type hAgg struct {
		requests       int64
		s2, s3, s4, s5 int64
		statuses       map[int]int64
		minQPS         map[int64]float64
	}
	for _, hr := range hours {
		r, err := hdb.QueryContext(ctx, `SELECT service_id, environment_id, at, seconds, statuses
			FROM http_metrics_1m WHERE at >= ? AND at < ? ORDER BY at ASC`, hr*1e9, (hr+hourSec)*1e9)
		if err != nil {
			return err
		}
		aggByHour := map[hKey]*hAgg{}
		for r.Next() {
			var svc, env, stJSON string
			var atNS int64
			var secs float64
			if err := r.Scan(&svc, &env, &atNS, &secs, &stJSON); err != nil {
				_ = r.Close()
				return err
			}
			var m map[int]int64
			if json.Unmarshal([]byte(stJSON), &m) != nil || len(m) == 0 {
				continue
			}
			minBucket := atNS / 60_000_000_000
			k := hKey{svc: svc, env: env, hour: hr}
			a := aggByHour[k]
			if a == nil {
				a = &hAgg{statuses: map[int]int64{}, minQPS: map[int64]float64{}}
				aggByHour[k] = a
			}
			var reqSum int64
			for code, c := range m {
				if c <= 0 {
					continue
				}
				reqSum += c
				a.statuses[code] += c
				switch code / 100 {
				case 2:
					a.s2 += c
				case 3:
					a.s3 += c
				case 4:
					a.s4 += c
				case 5:
					a.s5 += c
				}
			}
			a.requests += reqSum
			if secs > 0 {
				a.minQPS[minBucket] += float64(reqSum) / secs
			}
		}
		if err := r.Err(); err != nil {
			_ = r.Close()
			return err
		}
		_ = r.Close()

		tx, err := hdb.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		ins1h, err := tx.PrepareContext(ctx, `INSERT INTO http_metrics_1h(
			service_id, environment_id, hour_utc, requests, peak_qps, avg_qps,
			status_2xx, status_3xx, status_4xx, status_5xx, statuses_json)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(service_id, environment_id, hour_utc) DO UPDATE SET
				requests=excluded.requests, peak_qps=excluded.peak_qps, avg_qps=excluded.avg_qps,
				status_2xx=excluded.status_2xx, status_3xx=excluded.status_3xx,
				status_4xx=excluded.status_4xx, status_5xx=excluded.status_5xx,
				statuses_json=excluded.statuses_json`)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		for k, a := range aggByHour {
			var qpsSum, peak float64
			for _, q := range a.minQPS {
				qpsSum += q
				if q > peak {
					peak = q
				}
			}
			avg := 0.0
			if len(a.minQPS) > 0 {
				avg = qpsSum / float64(len(a.minQPS))
			}
			sb, _ := json.Marshal(a.statuses)
			if _, err := ins1h.ExecContext(ctx,
				k.svc, k.env, k.hour, a.requests, peak, avg, a.s2, a.s3, a.s4, a.s5, string(sb)); err != nil {
				_ = ins1h.Close()
				_ = tx.Rollback()
				return err
			}
		}
		_ = ins1h.Close()
		_, _ = tx.ExecContext(ctx, `DELETE FROM dirty_hours WHERE dataset = 'http_metrics_1h' AND hour_utc = ?`, hr)
		if day := (hr / daySec) * daySec; day < todaySec && day >= pruned1h {
			_, _ = tx.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('http_metrics_1d', ?)`, day)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	if wm1h < curHour {
		if err := saveWatermark(ctx, hdb, "http_metrics_1h", curHour, now); err != nil {
			return err
		}
	}

	// Step B: http_metrics_1h -> stats-<YYYY>.db http_metrics_1d.
	wm1d := loadWatermark(ctx, hdb, "http_metrics_1d")
	daysSet := map[int64]bool{}
	dr, err := hdb.QueryContext(ctx, `SELECT DISTINCT (hour_utc / 86400) * 86400
		FROM http_metrics_1h WHERE hour_utc >= ? AND hour_utc < ?`, max(wm1d, pruned1h), todaySec)
	if err != nil {
		return err
	}
	for dr.Next() {
		var d int64
		if err := dr.Scan(&d); err != nil {
			_ = dr.Close()
			return err
		}
		daysSet[d] = true
	}
	if err := dr.Err(); err != nil {
		_ = dr.Close()
		return err
	}
	_ = dr.Close()
	existingDirty := loadDirtyDays(ctx, hdb, "http_metrics_1d")
	for d := range existingDirty {
		if d < pruned1h {
			_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'http_metrics_1d' AND day_utc = ?`, d)
			delete(existingDirty, d)
			continue
		}
		if d < todaySec {
			daysSet[d] = true
		}
	}
	days := make([]int64, 0, len(daysSet))
	for d := range daysSet {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })

	type svcEnv struct{ svc, env string }
	type dAgg struct {
		req, s2, s3, s4, s5 int64
		avgSum, peak        float64
		hours               int
		statuses            map[int]int64
	}
	for _, day := range days {
		year := time.Unix(day, 0).UTC().Year()
		ydb, err := h.getYearDB(ctx, year, true, now)
		if errors.Is(err, ErrShardSealed) {
			// Keep day marked dirty while inside hot 1h retention so HTTPMetrics1d folds
			// late-arriving sealed-year rows from http_metrics_1h until hot pruning passes day.
			if !existingDirty[day] {
				_, _ = hdb.ExecContext(ctx, `INSERT OR IGNORE INTO dirty_days(dataset, day_utc) VALUES ('http_metrics_1d', ?)`, day)
			}
			continue
		}
		if err != nil {
			return err
		}
		hrRows, err := hdb.QueryContext(ctx, `SELECT service_id, environment_id, requests, peak_qps, avg_qps,
			status_2xx, status_3xx, status_4xx, status_5xx, statuses_json
			FROM http_metrics_1h WHERE hour_utc >= ? AND hour_utc < ?`, day, day+daySec)
		if err != nil {
			return err
		}
		byScope := map[svcEnv]*dAgg{}
		for hrRows.Next() {
			var svc, env, stJSON string
			var req, s2, s3, s4, s5 int64
			var pq, aq float64
			if err := hrRows.Scan(&svc, &env, &req, &pq, &aq, &s2, &s3, &s4, &s5, &stJSON); err != nil {
				_ = hrRows.Close()
				return err
			}
			sk := svcEnv{svc: svc, env: env}
			a := byScope[sk]
			if a == nil {
				a = &dAgg{statuses: map[int]int64{}}
				byScope[sk] = a
			}
			a.req += req
			a.s2 += s2
			a.s3 += s3
			a.s4 += s4
			a.s5 += s5
			a.avgSum += aq
			if pq > a.peak {
				a.peak = pq
			}
			a.hours++
			var m map[int]int64
			if json.Unmarshal([]byte(stJSON), &m) == nil {
				for code, c := range m {
					a.statuses[code] += c
				}
			}
		}
		if err := hrRows.Err(); err != nil {
			_ = hrRows.Close()
			return err
		}
		_ = hrRows.Close()

		if len(byScope) > 0 {
			tx, err := ydb.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM http_metrics_1d WHERE day_utc = ?`, day); err != nil {
				_ = tx.Rollback()
				return err
			}
			ins1d, err := tx.PrepareContext(ctx, `INSERT INTO http_metrics_1d(
				service_id, environment_id, day_utc, requests, peak_qps, avg_qps,
				status_2xx, status_3xx, status_4xx, status_5xx, statuses_json)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			for sk, a := range byScope {
				avg := 0.0
				if a.hours > 0 {
					avg = a.avgSum / float64(a.hours)
				}
				sb, _ := json.Marshal(a.statuses)
				if _, err := ins1d.ExecContext(ctx,
					sk.svc, sk.env, day, a.req, a.peak, avg, a.s2, a.s3, a.s4, a.s5, string(sb)); err != nil {
					_ = ins1d.Close()
					_ = tx.Rollback()
					return err
				}
			}
			_ = ins1d.Close()
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'http_metrics_1d' AND day_utc = ?`, day)
	}
	if wm1d < todaySec {
		return saveWatermark(ctx, hdb, "http_metrics_1d", todaySec, now)
	}
	return nil
}

// PruneHTTPMetrics rolls up and prunes expired 1m/1h HTTP metrics in <org>/hot.db.
func (s *Store) PruneHTTPMetrics(ctx context.Context, orgID, orgSlug string, hot1mDays, hot1hDays int, now time.Time) error {
	return s.pruneHTTPMetrics(ctx, orgID, orgSlug, hot1mDays, hot1hDays, now, true)
}

func (s *Store) pruneHTTPMetrics(ctx context.Context, orgID, orgSlug string, hot1mDays, hot1hDays int, now time.Time, reclaim bool) error {
	if hot1mDays <= 0 {
		hot1mDays = core.TelemetryDefaultMetrics1mDays
	}
	if hot1hDays <= 0 {
		hot1hDays = core.TelemetryDefaultMetrics1hDays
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

	if err := h.rollupHTTPMetricsLocked(ctx, now); err != nil {
		return err
	}
	hdb, err := h.getHotDB(ctx, false, now)
	if err != nil || hdb == nil {
		return err
	}
	if wm1h := loadWatermark(ctx, hdb, "http_metrics_1h"); wm1h > 0 {
		cut1m := min(now.Add(-time.Duration(hot1mDays)*24*time.Hour).Unix(), wm1h)
		if err := advanceWatermark(ctx, hdb, "http_metrics_1m_pruned_before", cut1m, now); err != nil {
			return err
		}
		if _, err := deleteInChunksYielding(ctx, &h.writeMu, hdb,
			`DELETE FROM http_metrics_1m WHERE (service_id, environment_id, at, node_id, router) IN (SELECT service_id, environment_id, at, node_id, router FROM http_metrics_1m WHERE at < ? LIMIT ?)`,
			cut1m*1e9, telemetryPruneChunk); err != nil {
			return err
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_hours WHERE dataset = 'http_metrics_1h' AND hour_utc < ?`, cut1m)
	}
	if wm1d := loadWatermark(ctx, hdb, "http_metrics_1d"); wm1d > 0 {
		cut1h := min(now.Add(-time.Duration(hot1hDays)*24*time.Hour).Unix(), wm1d)
		if err := advanceWatermark(ctx, hdb, "http_metrics_1h_pruned_before", cut1h, now); err != nil {
			return err
		}
		if _, err := deleteInChunksYielding(ctx, &h.writeMu, hdb,
			`DELETE FROM http_metrics_1h WHERE (service_id, environment_id, hour_utc) IN (SELECT service_id, environment_id, hour_utc FROM http_metrics_1h WHERE hour_utc < ? LIMIT ?)`,
			cut1h, telemetryPruneChunk); err != nil {
			return err
		}
		_, _ = hdb.ExecContext(ctx, `DELETE FROM dirty_days WHERE dataset = 'http_metrics_1d' AND day_utc < ?`, cut1h)
	}
	if reclaim {
		ReclaimDB(ctx, hdb)
	}
	return nil
}
