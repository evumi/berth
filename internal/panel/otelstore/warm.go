package otelstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/telemetry"
)

const (
	daySec = int64(86400)
	dayMS  = int64(86_400_000)

	// DefaultWarmRetentionDays is the default warm daily rollup retention (1 year, max 3 years).
	DefaultWarmRetentionDays = core.TelemetryDefaultWarmDays
)

type otelYearShard struct {
	year     int
	path     string
	db       *sql.DB
	readDB   *sql.DB
	readOnly bool
	sealed   bool
}

type otelWarmState struct {
	REDWatermark         int64   `json:"red_watermark"`
	ErrorWatermark       int64   `json:"error_watermark"`
	REDHotPrunedBefore   int64   `json:"red_hot_pruned_before,omitempty"`
	ErrorHotPrunedBefore int64   `json:"error_hot_pruned_before,omitempty"`
	REDDirtyDays         []int64 `json:"red_dirty_days,omitempty"`
	ErrorDirtyDays       []int64 `json:"error_dirty_days,omitempty"`
}

func (h *orgHandle) warmStatePath() string {
	return filepath.Join(h.dir, "warm-state.json")
}

func (h *orgHandle) loadWarmState() otelWarmState {
	var st otelWarmState
	b, err := os.ReadFile(h.warmStatePath())
	if err != nil {
		return st
	}
	_ = json.Unmarshal(b, &st)
	return st
}

func normalizeDirtyDays(days []int64, prunedBefore int64) []int64 {
	if len(days) == 0 {
		return nil
	}
	out := make([]int64, 0, len(days))
	for _, d := range days {
		if d >= prunedBefore {
			out = append(out, d)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	out = slices.Compact(out)
	return out
}

func (h *orgHandle) saveWarmState(st otelWarmState) error {
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return err
	}
	st.REDDirtyDays = normalizeDirtyDays(st.REDDirtyDays, st.REDHotPrunedBefore)
	st.ErrorDirtyDays = normalizeDirtyDays(st.ErrorDirtyDays, st.ErrorHotPrunedBefore)
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(h.dir, ".warm-state-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	_ = os.Chmod(tmpName, 0o600)
	if err := os.Rename(tmpName, h.warmStatePath()); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// updateWarmState rewrites the state from what is on disk now. The caller holds writeMu, and must
// not keep a state it loaded before giving writeMu up: ingest records late days in between.
func (h *orgHandle) updateWarmState(change func(*otelWarmState)) error {
	st := h.loadWarmState()
	change(&st)
	return h.saveWarmState(st)
}

// evictableBefore is the time (unix seconds) before which every hot row is in the warm rollup.
// Days that turned dirty after the sweep's rollup are held back for the next one; known lists the
// days that were already dirty then, which are in sealed years and would block eviction forever.
func evictableBefore(watermark int64, dirty, known []int64) int64 {
	for _, d := range dirty {
		if d < watermark && !slices.Contains(known, d) {
			watermark = d
		}
	}
	return watermark
}

func (h *orgHandle) markWarmDirtyDays(redDays, errDays map[int64]bool) {
	if len(redDays) == 0 && len(errDays) == 0 {
		return
	}
	st := h.loadWarmState()
	redSet := make(map[int64]bool, len(st.REDDirtyDays)+len(redDays))
	for _, d := range st.REDDirtyDays {
		redSet[d] = true
	}
	for d := range redDays {
		if d >= st.REDHotPrunedBefore {
			redSet[d] = true
		}
	}
	st.REDDirtyDays = st.REDDirtyDays[:0]
	for d := range redSet {
		if d >= st.REDHotPrunedBefore {
			st.REDDirtyDays = append(st.REDDirtyDays, d)
		}
	}
	errSet := make(map[int64]bool, len(st.ErrorDirtyDays)+len(errDays))
	for _, d := range st.ErrorDirtyDays {
		errSet[d] = true
	}
	for d := range errDays {
		if d >= st.ErrorHotPrunedBefore {
			errSet[d] = true
		}
	}
	st.ErrorDirtyDays = st.ErrorDirtyDays[:0]
	for d := range errSet {
		if d >= st.ErrorHotPrunedBefore {
			st.ErrorDirtyDays = append(st.ErrorDirtyDays, d)
		}
	}
	_ = h.saveWarmState(st)
}

func initOTelYearSchema(ctx context.Context, db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS service_red_1d (
	service_id      TEXT NOT NULL,
	environment_id  TEXT NOT NULL,
	day_utc         INTEGER NOT NULL,
	operation_key   TEXT NOT NULL,
	requests        INTEGER NOT NULL DEFAULT 0,
	errors          INTEGER NOT NULL DEFAULT 0,
	duration_sum_us INTEGER NOT NULL DEFAULT 0,
	duration_max_us INTEGER NOT NULL DEFAULT 0,
	hist_blob       BLOB NOT NULL,
	PRIMARY KEY(service_id, environment_id, day_utc, operation_key)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_red_1d_day ON service_red_1d(day_utc);

CREATE TABLE IF NOT EXISTS error_buckets_1d (
	issue_id       TEXT NOT NULL,
	service_id     TEXT NOT NULL,
	environment_id TEXT NOT NULL,
	day_utc        INTEGER NOT NULL,
	count          INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(issue_id, day_utc)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_error_buckets_1d_svc_day
	ON error_buckets_1d(service_id, environment_id, day_utc);
`
	_, err := db.ExecContext(ctx, ddl)
	return err
}

func (h *orgHandle) getYearDB(ctx context.Context, year int, writable bool, now time.Time) (*sql.DB, error) {
	h.dbMu.Lock()
	defer h.dbMu.Unlock()
	if h.yearDBs == nil {
		h.yearDBs = map[int]*otelYearShard{}
	}
	if ys, ok := h.yearDBs[year]; ok {
		if writable && ys.readOnly {
			if ys.sealed {
				return nil, telemetry.ErrShardSealed
			}
			_ = closeOTelYearShard(ys)
			delete(h.yearDBs, year)
		} else if !writable && ys.readDB != nil {
			return ys.readDB, nil
		} else {
			return ys.db, nil
		}
	}
	if writable && h.sealedYears[year] {
		return nil, telemetry.ErrShardSealed
	}
	path := filepath.Join(h.dir, telemetry.YearFileName(year))
	expected := telemetry.ShardMeta{
		Scope:     telemetry.ScopeOrg,
		OrgID:     h.orgID,
		ShardKind: telemetry.ShardKindOTelStatsYear,
		ShardYear: year,
	}
	if !writable {
		if !fileExists(path) {
			return nil, nil
		}
		db, meta, err := telemetry.OpenReadOnlyShard(ctx, path, expected)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			if errors.Is(err, telemetry.ErrOrgMismatch) {
				return nil, ErrOrgMismatch
			}
			return nil, err
		}
		h.yearDBs[year] = &otelYearShard{year: year, path: path, db: db, readDB: db, readOnly: true, sealed: meta.Sealed}
		if meta.Sealed {
			if h.sealedYears == nil {
				h.sealedYears = map[int]bool{}
			}
			h.sealedYears[year] = true
		}
		return db, nil
	}
	wdb, rdb, _, err := telemetry.OpenWritableShardPair(ctx, path, expected, true, initOTelYearSchema, now)
	if err != nil {
		if errors.Is(err, telemetry.ErrShardSealed) {
			if h.sealedYears == nil {
				h.sealedYears = map[int]bool{}
			}
			h.sealedYears[year] = true
		}
		if errors.Is(err, telemetry.ErrOrgMismatch) {
			return nil, ErrOrgMismatch
		}
		return nil, err
	}
	h.yearDBs[year] = &otelYearShard{year: year, path: path, db: wdb, readDB: rdb, readOnly: false, sealed: false}
	return wdb, nil
}

func (h *orgHandle) closeYearLocked(year int) error {
	delete(h.sealedYears, year)
	if h.yearDBs == nil {
		return nil
	}
	ys, ok := h.yearDBs[year]
	if !ok {
		return nil
	}
	delete(h.yearDBs, year)
	return closeOTelYearShard(ys)
}

func closeOTelYearShard(ys *otelYearShard) error {
	if ys == nil {
		return nil
	}
	var rerr error
	if ys.readDB != nil && ys.readDB != ys.db {
		rerr = ys.readDB.Close()
	}
	if ys.db == nil {
		return rerr
	}
	if !ys.readOnly {
		_, _ = ys.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return errors.Join(rerr, ys.db.Close())
}

func utcDayStart(t time.Time) int64 {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).Unix()
}

// RollupWarm rolls up all completed UTC days from metrics.db (service_red_1h) and traces.db
// (error_buckets_1h) into yearly warm shards stats-<YYYY>.db and seals completed prior years.
func (s *Store) RollupWarm(ctx context.Context, orgID, orgSlug string, now time.Time) error {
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
	return h.rollupWarmLocked(ctx, now, s.sealGrace)
}

func (h *orgHandle) rollupWarmLocked(ctx context.Context, now time.Time, sealGrace time.Duration) error {
	todaySec := utcDayStart(now)
	st := h.loadWarmState()
	dirtyChanged := false

	mdb, err := h.getMetricsDB(ctx, false, now)
	if err != nil {
		return err
	}
	if mdb != nil {
		changed, err := h.rollupRED1dLocked(ctx, mdb, &st, todaySec, now)
		if err != nil {
			return err
		}
		dirtyChanged = dirtyChanged || changed
	}

	tdb, err := h.getTracesDB(ctx, false, now)
	if err != nil {
		return err
	}
	if tdb != nil {
		if ok, err := h.hasErrorSchema(ctx, tdb); err != nil {
			return err
		} else if ok {
			changed, err := h.rollupError1dLocked(ctx, tdb, &st, todaySec, now)
			if err != nil {
				return err
			}
			dirtyChanged = dirtyChanged || changed
		}
	}

	if dirtyChanged {
		if err := h.saveWarmState(st); err != nil {
			return err
		}
	}

	// Seal completed prior-year shards after the grace window.
	years, err := telemetry.ListShardYears(h.dir)
	if err != nil {
		return err
	}
	for _, y := range telemetry.SealableYears(years, now, sealGrace) {
		p := filepath.Join(h.dir, telemetry.YearFileName(y))
		meta, err := telemetry.ReadShardMeta(ctx, p)
		if err != nil {
			return err
		}
		if telemetry.ShardFullySealed(p, meta) {
			continue
		}
		h.dbMu.Lock()
		_ = h.closeYearLocked(y)
		h.dbMu.Unlock()
		if err := telemetry.SealShard(ctx, p, telemetry.ShardMeta{
			Scope: telemetry.ScopeOrg, OrgID: h.orgID, ShardKind: telemetry.ShardKindOTelStatsYear, ShardYear: y,
		}, now); err != nil {
			return err
		}
	}
	return nil
}

func (h *orgHandle) rollupRED1dLocked(ctx context.Context, mdb *sql.DB, st *otelWarmState, todaySec int64, now time.Time) (bool, error) {
	daysSet := map[int64]bool{}

	rows, err := mdb.QueryContext(ctx, `SELECT DISTINCT (bucket_ts / 86400) * 86400 FROM service_red_1h WHERE bucket_ts >= ? AND bucket_ts < ?`, max(st.REDWatermark, st.REDHotPrunedBefore), todaySec)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var d int64
		if err := rows.Scan(&d); err != nil {
			_ = rows.Close()
			return false, err
		}
		daysSet[d] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	var remainingDirty []int64
	for _, d := range st.REDDirtyDays {
		if d < st.REDHotPrunedBefore {
			continue
		}
		if d < todaySec {
			daysSet[d] = true
		} else {
			remainingDirty = append(remainingDirty, d)
		}
	}

	if len(daysSet) == 0 {
		if st.REDWatermark < todaySec || len(remainingDirty) != len(st.REDDirtyDays) {
			st.REDWatermark = todaySec
			st.REDDirtyDays = remainingDirty
			return true, nil
		}
		return false, nil
	}

	days := make([]int64, 0, len(daysSet))
	for d := range daysSet {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })

	type svcEnv struct {
		svc string
		env string
	}
	type dayOpAgg struct {
		op     string
		req    int64
		errs   int64
		durSum int64
		durMax int64
		hist   []uint32
	}

	for _, day := range days {
		year := time.Unix(day, 0).UTC().Year()
		ydb, err := h.getYearDB(ctx, year, true, now)
		if errors.Is(err, telemetry.ErrShardSealed) {
			// Preserve the dirty marker while day remains inside hot retention so QueryRED 1d
			// folds late-arriving sealed-year hours from service_red_1h until hot pruning passes day.
			remainingDirty = append(remainingDirty, day)
			continue
		}
		if err != nil {
			return false, err
		}

		r, err := mdb.QueryContext(ctx, `SELECT service_id, environment_id, operation_key, requests, errors, duration_sum_us, duration_max_us, hist_blob
			FROM service_red_1h WHERE bucket_ts >= ? AND bucket_ts < ?`, day, day+daySec)
		if err != nil {
			return false, err
		}
		byScope := map[svcEnv]map[string]*dayOpAgg{}
		for r.Next() {
			var svc, env, op string
			var req, errs, durSum, durMax int64
			var blob []byte
			if err := r.Scan(&svc, &env, &op, &req, &errs, &durSum, &durMax, &blob); err != nil {
				_ = r.Close()
				return false, err
			}
			sk := svcEnv{svc: svc, env: env}
			ops := byScope[sk]
			if ops == nil {
				ops = map[string]*dayOpAgg{}
				byScope[sk] = ops
			}
			a := ops[op]
			if a == nil {
				a = &dayOpAgg{op: op}
				ops[op] = a
			}
			a.req += req
			a.errs += errs
			a.durSum += durSum
			if durMax > a.durMax {
				a.durMax = durMax
			}
			a.hist = otelwire.MergeHist(a.hist, otelwire.DecodeHist(blob))
		}
		if err := r.Err(); err != nil {
			_ = r.Close()
			return false, err
		}
		_ = r.Close()

		if len(byScope) == 0 {
			continue
		}

		tx, err := ydb.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM service_red_1d WHERE day_utc = ?`, day); err != nil {
			_ = tx.Rollback()
			return false, err
		}
		for sk, ops := range byScope {
			list := make([]*dayOpAgg, 0, len(ops))
			var other *dayOpAgg
			for _, a := range ops {
				if a.op == OverflowOperation {
					other = a
					continue
				}
				list = append(list, a)
			}
			sort.Slice(list, func(i, j int) bool {
				if list[i].durSum != list[j].durSum {
					return list[i].durSum > list[j].durSum
				}
				if list[i].req != list[j].req {
					return list[i].req > list[j].req
				}
				return list[i].op < list[j].op
			})
			limit := MaxOpsPerBucket
			if other != nil && limit > 0 {
				limit--
			}
			if len(list) > limit {
				for _, drop := range list[limit:] {
					if other == nil {
						other = &dayOpAgg{op: OverflowOperation}
					}
					other.req += drop.req
					other.errs += drop.errs
					other.durSum += drop.durSum
					if drop.durMax > other.durMax {
						other.durMax = drop.durMax
					}
					other.hist = otelwire.MergeHist(other.hist, drop.hist)
				}
				list = list[:limit]
			}
			if other != nil {
				list = append(list, other)
			}
			for _, a := range list {
				if _, err := tx.ExecContext(ctx, `INSERT INTO service_red_1d(
					service_id, environment_id, day_utc, operation_key, requests, errors, duration_sum_us, duration_max_us, hist_blob)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
					sk.svc, sk.env, day, a.op, a.req, a.errs, a.durSum, a.durMax, otelwire.EncodeHist(a.hist)); err != nil {
					_ = tx.Rollback()
					return false, err
				}
			}
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
	}

	nextDirty := normalizeDirtyDays(remainingDirty, st.REDHotPrunedBefore)
	if st.REDWatermark == todaySec && slices.Equal(st.REDDirtyDays, nextDirty) {
		return false, nil
	}
	st.REDWatermark = todaySec
	st.REDDirtyDays = nextDirty
	return true, nil
}

func (h *orgHandle) rollupError1dLocked(ctx context.Context, tdb *sql.DB, st *otelWarmState, todaySec int64, now time.Time) (bool, error) {
	todayMS := todaySec * 1000
	watermarkMS := max(st.ErrorWatermark, st.ErrorHotPrunedBefore) * 1000

	daysSet := map[int64]bool{}
	rows, err := tdb.QueryContext(ctx, `SELECT DISTINCT (bucket_ts / 86400000) * 86400 FROM error_buckets_1h WHERE bucket_ts >= ? AND bucket_ts < ?`, watermarkMS, todayMS)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var d int64
		if err := rows.Scan(&d); err != nil {
			_ = rows.Close()
			return false, err
		}
		daysSet[d] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	var remainingDirty []int64
	for _, d := range st.ErrorDirtyDays {
		if d < st.ErrorHotPrunedBefore {
			continue
		}
		if d < todaySec {
			daysSet[d] = true
		} else {
			remainingDirty = append(remainingDirty, d)
		}
	}

	if len(daysSet) == 0 {
		if st.ErrorWatermark < todaySec || len(remainingDirty) != len(st.ErrorDirtyDays) {
			st.ErrorWatermark = todaySec
			st.ErrorDirtyDays = remainingDirty
			return true, nil
		}
		return false, nil
	}

	days := make([]int64, 0, len(daysSet))
	for d := range daysSet {
		days = append(days, d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i] < days[j] })

	type errDayRow struct {
		issueID string
		svcID   string
		envID   string
		count   int64
	}

	for _, day := range days {
		year := time.Unix(day, 0).UTC().Year()
		ydb, err := h.getYearDB(ctx, year, true, now)
		if errors.Is(err, telemetry.ErrShardSealed) {
			// Preserve the dirty marker while day remains inside hot retention so queryIssueBuckets1d
			// folds late-arriving sealed-year hours from error_buckets_1h until hot pruning passes day.
			remainingDirty = append(remainingDirty, day)
			continue
		}
		if err != nil {
			return false, err
		}

		r, err := tdb.QueryContext(ctx, `SELECT b.issue_id, i.service_id, i.environment_id, SUM(b.count)
			FROM error_buckets_1h b
			JOIN error_issues i ON i.id = b.issue_id
			WHERE b.org_id = ? AND b.bucket_ts >= ? AND b.bucket_ts < ?
			GROUP BY b.issue_id, i.service_id, i.environment_id`,
			h.orgID, day*1000, (day+daySec)*1000)
		if err != nil {
			return false, err
		}
		var batch []errDayRow
		for r.Next() {
			var row errDayRow
			if err := r.Scan(&row.issueID, &row.svcID, &row.envID, &row.count); err != nil {
				_ = r.Close()
				return false, err
			}
			if row.count > 0 {
				batch = append(batch, row)
			}
		}
		if err := r.Err(); err != nil {
			_ = r.Close()
			return false, err
		}
		_ = r.Close()

		if len(batch) == 0 {
			continue
		}

		tx, err := ydb.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM error_buckets_1d WHERE day_utc = ?`, day); err != nil {
			_ = tx.Rollback()
			return false, err
		}
		for _, row := range batch {
			if _, err := tx.ExecContext(ctx, `INSERT INTO error_buckets_1d(issue_id, service_id, environment_id, day_utc, count)
				VALUES (?, ?, ?, ?, ?)`, row.issueID, row.svcID, row.envID, day, row.count); err != nil {
				_ = tx.Rollback()
				return false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
	}

	nextDirty := normalizeDirtyDays(remainingDirty, st.ErrorHotPrunedBefore)
	if st.ErrorWatermark == todaySec && slices.Equal(st.ErrorDirtyDays, nextDirty) {
		return false, nil
	}
	st.ErrorWatermark = todaySec
	st.ErrorDirtyDays = nextDirty
	return true, nil
}

func (h *orgHandle) expireWarmYearsLocked(warmRetentionDays int, now time.Time) ([]int, error) {
	if warmRetentionDays <= 0 {
		warmRetentionDays = DefaultWarmRetentionDays
	}
	years, err := telemetry.ListShardYears(h.dir)
	if err != nil {
		return nil, err
	}
	var removed []int
	for _, y := range telemetry.ExpiredYears(years, now, warmRetentionDays) {
		h.dbMu.Lock()
		_ = h.closeYearLocked(y)
		h.dbMu.Unlock()
		p := filepath.Join(h.dir, telemetry.YearFileName(y))
		_ = os.Remove(p + "-wal")
		_ = os.Remove(p + "-shm")
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		removed = append(removed, y)
	}
	return removed, nil
}

// streamRED1dRows streams daily RED rows directly from yearly warm shards and unrolled/dirty
// hot hours into visit without buffering intermediate []redRow slices.
func (h *orgHandle) streamRED1dRows(ctx context.Context, serviceID, envID string, from, to time.Time, now time.Time, visit func(bucketTS int64, op string, req, errs, durSumUS int64, histBlob []byte)) error {
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	fromDay := (from.UTC().Unix() / daySec) * daySec
	toDay := (to.UTC().Unix() / daySec) * daySec
	years := telemetry.YearRange(from, to)

	mdb, err := h.getMetricsReadDB(ctx, now)
	if err != nil {
		return err
	}
	var (
		st        otelWarmState
		dirtyDays map[int64]bool
	)
	if mdb != nil {
		st = h.loadWarmState()
		if len(st.REDDirtyDays) > 0 {
			dirtyDays = make(map[int64]bool, len(st.REDDirtyDays))
			for _, d := range st.REDDirtyDays {
				dirtyDays[d] = true
			}
		}
	}

	coveredDays := map[int64]bool{}
	var missingYears []int
	for _, y := range years {
		ydb, err := h.getYearDB(ctx, y, false, now)
		if err != nil {
			return err
		}
		if ydb == nil {
			missingYears = append(missingYears, y)
			continue
		}
		var (
			q    string
			args []any
		)
		if envID != "" {
			q = `SELECT day_utc, operation_key, requests, errors, duration_sum_us, hist_blob
				FROM service_red_1d
				WHERE service_id = ? AND environment_id = ? AND day_utc >= ? AND day_utc <= ?`
			args = []any{serviceID, envID, fromDay, toDay}
		} else {
			q = `SELECT day_utc, operation_key, requests, errors, duration_sum_us, hist_blob
				FROM service_red_1d
				WHERE service_id = ? AND day_utc >= ? AND day_utc <= ?`
			args = []any{serviceID, fromDay, toDay}
		}
		rows, err := ydb.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var (
				bucketTS           int64
				op                 string
				req, errs, durSum  int64
				histBlob           []byte
			)
			if err := rows.Scan(&bucketTS, &op, &req, &errs, &durSum, &histBlob); err != nil {
				_ = rows.Close()
				return err
			}
			if dirtyDays[bucketTS] {
				continue
			}
			coveredDays[bucketTS] = true
			visit(bucketTS, op, req, errs, durSum, histBlob)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}

	// Merge any live/unrolled/dirty days from service_red_1h so 3-year queries stay real-time,
	// pushing watermark + dirty-day + unbacked-year bounds into SQL to avoid scanning rolled-up days.
	if mdb != nil {
		toEnd := toDay + daySec
		ranges := hotScanRanges(fromDay, toEnd, st.REDWatermark, dirtyDays, missingYears)
		if len(ranges) > 0 {
			var q strings.Builder
			var args []any
			if envID != "" {
				q.WriteString(`SELECT bucket_ts, operation_key, requests, errors, duration_sum_us, hist_blob
					FROM service_red_1h
					WHERE service_id = ? AND environment_id = ? AND (`)
				args = append(args, serviceID, envID)
			} else {
				q.WriteString(`SELECT bucket_ts, operation_key, requests, errors, duration_sum_us, hist_blob
					FROM service_red_1h
					WHERE service_id = ? AND (`)
				args = append(args, serviceID)
			}
			for i, rg := range ranges {
				if i > 0 {
					q.WriteString(` OR `)
				}
				q.WriteString(`(bucket_ts >= ? AND bucket_ts < ?)`)
				args = append(args, rg.lo, rg.hi)
			}
			q.WriteString(`)`)
			sqlRows, err := mdb.QueryContext(ctx, q.String(), args...)
			if err != nil {
				return err
			}
			for sqlRows.Next() {
				var (
					hrTS              int64
					op                string
					req, errs, durSum int64
					histBlob          []byte
				)
				if err := sqlRows.Scan(&hrTS, &op, &req, &errs, &durSum, &histBlob); err != nil {
					_ = sqlRows.Close()
					return err
				}
				day := (hrTS / daySec) * daySec
				if coveredDays[day] && day < st.REDWatermark && !dirtyDays[day] {
					continue
				}
				visit(day, op, req, errs, durSum, histBlob)
			}
			if err := sqlRows.Err(); err != nil {
				_ = sqlRows.Close()
				return err
			}
			_ = sqlRows.Close()
		}
	}
	return nil
}

type secRange struct{ lo, hi int64 }

// hotScanRanges computes coalesced [lo, hi) UTC-second intervals in [fromDay, toEnd) that must
// be read from hot tables: unrolled days >= watermark, dirty days < watermark, and any year
// missing a warm shard file.
func hotScanRanges(fromDay, toEnd, watermark int64, dirty map[int64]bool, missingYears []int) []secRange {
	if fromDay >= toEnd {
		return nil
	}
	var ranges []secRange
	hotStart := max(fromDay, watermark)
	if hotStart < toEnd {
		ranges = append(ranges, secRange{lo: hotStart, hi: toEnd})
	}
	for d := range dirty {
		if d >= fromDay && d < hotStart && d < toEnd {
			ranges = append(ranges, secRange{lo: d, hi: min(d+daySec, toEnd)})
		}
	}
	for _, y := range missingYears {
		yStart := time.Date(y, time.January, 1, 0, 0, 0, 0, time.UTC).Unix()
		yEnd := time.Date(y+1, time.January, 1, 0, 0, 0, 0, time.UTC).Unix()
		lo := max(fromDay, yStart)
		hi := min(hotStart, min(toEnd, yEnd))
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

func (h *orgHandle) queryIssueBuckets1d(ctx context.Context, tdb *sql.DB, orgID, issueID string, now time.Time) ([]core.OTelErrorBucket, error) {
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	years, err := telemetry.ListShardYears(h.dir)
	if err != nil {
		return nil, err
	}
	byDay := map[int64]int64{}
	for _, y := range years {
		ydb, err := h.getYearDB(ctx, y, false, now)
		if err != nil {
			return nil, err
		}
		if ydb == nil {
			continue
		}
		rows, err := ydb.QueryContext(ctx, `SELECT day_utc, count FROM error_buckets_1d WHERE issue_id = ?`, issueID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var d, c int64
			if err := rows.Scan(&d, &c); err != nil {
				_ = rows.Close()
				return nil, err
			}
			byDay[d] = c
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	if tdb != nil {
		st := h.loadWarmState()
		watermark := st.ErrorWatermark
		todaySec := utcDayStart(now)
		if watermark > todaySec {
			watermark = todaySec
		}
		for _, d := range st.ErrorDirtyDays {
			delete(byDay, d)
		}
		// Scan hot error_buckets_1h from watermark (0 if warm rollup has never run yet) plus dirty days.
		q := `SELECT (bucket_ts / 86400000) * 86400 AS day_utc, SUM(count)
			FROM error_buckets_1h
			WHERE issue_id = ? AND org_id = ? AND (bucket_ts >= ?`
		args := []any{issueID, orgID, watermark * 1000}
		for _, d := range st.ErrorDirtyDays {
			if d < watermark {
				q += ` OR (bucket_ts >= ? AND bucket_ts < ?)`
				args = append(args, d*1000, (d+daySec)*1000)
			}
		}
		q += `) GROUP BY day_utc`
		rows, err := tdb.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var d, c int64
			if err := rows.Scan(&d, &c); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if c > 0 {
				byDay[d] = c
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	if len(byDay) == 0 {
		return nil, nil
	}
	keys := make([]int64, 0, len(byDay))
	for d := range byDay {
		keys = append(keys, d)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	out := make([]core.OTelErrorBucket, 0, len(keys))
	for _, d := range keys {
		out = append(out, core.OTelErrorBucket{Bucket: time.Unix(d, 0).UTC(), Count: byDay[d]})
	}
	return out, nil
}

// ExpireWarmOverBytes evicts the oldest completed prior-year otel/<slug>/stats-<YYYY>.db shards
// when an organization's OTel warm footprint exceeds maxBytes. The active current year is preserved.
func (s *Store) ExpireWarmOverBytes(ctx context.Context, orgID, orgSlug string, maxBytes int64, now time.Time) ([]int, error) {
	if maxBytes < 0 {
		return nil, nil
	}
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}
	h, release, err := s.acquire(ctx, orgID, orgSlug, false)
	if err != nil || h == nil {
		return nil, err
	}
	defer release()

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	years, err := telemetry.ListShardYears(h.dir)
	if err != nil || len(years) == 0 {
		return nil, err
	}
	var total int64
	sizes := make(map[int]int64, len(years))
	for _, y := range years {
		sz := telemetry.DBDiskBytes(filepath.Join(h.dir, telemetry.YearFileName(y)))
		sizes[y] = sz
		total += sz
	}
	if total <= maxBytes {
		return nil, nil
	}
	curYear := now.Year()
	var removed []int
	for _, y := range years {
		if total <= maxBytes || y >= curYear {
			break
		}
		h.dbMu.Lock()
		_ = h.closeYearLocked(y)
		h.dbMu.Unlock()
		p := filepath.Join(h.dir, telemetry.YearFileName(y))
		_ = os.Remove(p + "-wal")
		_ = os.Remove(p + "-shm")
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		total -= sizes[y]
		removed = append(removed, y)
	}
	return removed, nil
}

func (h *orgHandle) deleteIssueWarmBucketsLocked(ctx context.Context, issueID string, now time.Time) {
	years, err := telemetry.ListShardYears(h.dir)
	if err != nil {
		return
	}
	for _, y := range years {
		ydb, err := h.getYearDB(ctx, y, true, now)
		if err != nil || ydb == nil {
			continue
		}
		_, _ = ydb.ExecContext(ctx, `DELETE FROM error_buckets_1d WHERE issue_id = ?`, issueID)
	}
}

// OrgWarmBytes returns total physical bytes occupied by stats-<YYYY>.db warm shards for orgSlug.
func (s *Store) OrgWarmBytes(orgSlug string) int64 {
	if ValidateOrgSlug(orgSlug) != nil {
		return 0
	}
	return warmDirDiskBytes(s.orgDir(orgSlug))
}

func warmDirDiskBytes(dir string) int64 {
	years, err := telemetry.ListShardYears(dir)
	if err != nil {
		return 0
	}
	var total int64
	for _, y := range years {
		total += dbDiskBytes(filepath.Join(dir, telemetry.YearFileName(y)))
	}
	return total
}
