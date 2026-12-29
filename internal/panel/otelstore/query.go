package otelstore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

// TraceFilter scopes QueryTraces results within one organization's traces.db.
type TraceFilter struct {
	ProjectServiceIDs []string
	ServiceID         string
	EnvironmentID     string
	Status            string
	Operation         string
	HTTPStatus        int
	DeploymentID      string
	TraceID           string
	RequestID         string
	MinDurationMS     float64
	From              time.Time
	To                time.Time
	Limit             int
	BeforeID          int64
}

// QueryRED computes RED totals, P50/P95/P99 latency percentiles, time-series
// points, and Top Operations (sorted by TotalTimeMS descending) for one service.
// Reads on an org with no stored telemetry return an empty summary without
// creating any files.
func (s *Store) QueryRED(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time) (*core.OTelREDSummary, error) {
	return s.QueryREDWithRetention(ctx, orgID, orgSlug, serviceID, envID, from, to, DefaultRetentionDays)
}

// QueryREDWithRetention behaves like QueryRED while respecting the configured hot 1h retention
// window so windows extending before hotRetentionDays route directly to warm 1d shards.
func (s *Store) QueryREDWithRetention(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time, hotRetentionDays int) (*core.OTelREDSummary, error) {
	if hotRetentionDays <= 0 {
		hotRetentionDays = DefaultRetentionDays
	}
	if to.IsZero() {
		to = s.now()
	} else {
		to = to.UTC()
	}
	if from.IsZero() {
		from = to.Add(-time.Hour)
	} else {
		from = from.UTC()
	}
	empty := &core.OTelREDSummary{
		From:       from,
		To:         to,
		Series:     []core.OTelREDPoint{},
		Operations: []core.OTelOperationStats{},
	}

	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbMetrics)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return empty, nil
	}
	defer release()

	now := s.now()
	db, err := h.getMetricsReadDB(ctx, now)
	if err != nil {
		return nil, err
	}

	// 3-tier resolution routing:
	//   - 1m (60s):   windows <= 48h fully inside the 7-day hot 1m retention window
	//   - 1h (3600s): windows <= 30d inside the configured hot 1h retention window
	//   - 1d (86400s): windows > 30d or starting before hotRetentionDays (up to 3 years), reading
	//     yearly warm stats-<YYYY>.db shards and folding live/unrolled hours from service_red_1h.
	// Stream rows directly into acc without allocating intermediate []redRow slices.
	acc := newREDAccumulator()
	resSec := 3600
	useDaily := to.Sub(from) > 30*24*time.Hour || from.Before(now.Add(-time.Duration(hotRetentionDays)*24*time.Hour))
	useHourly := !useDaily && (to.Sub(from) > 48*time.Hour || from.Before(now.Add(-red1mRetentionDays*24*time.Hour)))

	switch {
	case useDaily:
		resSec = 86400
		err = h.streamRED1dRows(ctx, serviceID, envID, from, to, now, acc.add)
	case db == nil:
	case useHourly:
		err = streamREDRows(ctx, db, "service_red_1h", 3600, serviceID, envID, from, to, acc.add)
	default:
		resSec = 60
		err = streamREDRows(ctx, db, "service_red_1m", 60, serviceID, envID, from, to, acc.add)
	}
	if err != nil {
		return nil, err
	}
	// The disk cap evicts fine buckets before coarse ones. Coarser buckets may then stand
	// in, but only those lying wholly inside the window.
	if acc.rowCount == 0 && !useDaily && !useHourly && db != nil {
		if lo, hi, ok := wholeBuckets(from, to, 3600); ok {
			resSec = 3600
			if err = streamREDRows(ctx, db, "service_red_1h", 3600, serviceID, envID, lo, hi, acc.add); err != nil {
				return nil, err
			}
		}
	}
	if acc.rowCount == 0 && !useDaily {
		if lo, hi, ok := wholeBuckets(from, to, daySec); ok {
			resSec = 86400
			if err = h.streamRED1dRows(ctx, serviceID, envID, lo, hi, now, acc.add); err != nil {
				return nil, err
			}
		}
	}
	if acc.rowCount == 0 {
		return empty, nil
	}

	return acc.finish(from, to, resSec), nil
}

type redAgg struct {
	requests int64
	errors   int64
	durSumUS int64
	hist     []uint32
}

type redAccumulator struct {
	rowCount   int
	byBucket   map[int64]*redAgg
	byOp       map[string]*redAgg
	totalReq   int64
	totalErr   int64
	totalDurUS int64
	totalHist  []uint32
}

func newREDAccumulator() *redAccumulator {
	return &redAccumulator{
		byBucket: map[int64]*redAgg{},
		byOp:     map[string]*redAgg{},
	}
}

func (a *redAccumulator) add(bucketTS int64, operation string, requests, errorsCount, durSumUS int64, histBlob []byte) {
	a.rowCount++
	hCounts := otelwire.DecodeHist(histBlob)
	a.totalReq += requests
	a.totalErr += errorsCount
	a.totalDurUS += durSumUS
	a.totalHist = otelwire.MergeHist(a.totalHist, hCounts)

	ba := a.byBucket[bucketTS]
	if ba == nil {
		ba = &redAgg{}
		a.byBucket[bucketTS] = ba
	}
	ba.requests += requests
	ba.errors += errorsCount
	ba.durSumUS += durSumUS
	ba.hist = otelwire.MergeHist(ba.hist, hCounts)

	oa := a.byOp[operation]
	if oa == nil {
		oa = &redAgg{}
		a.byOp[operation] = oa
	}
	oa.requests += requests
	oa.errors += errorsCount
	oa.durSumUS += durSumUS
	oa.hist = otelwire.MergeHist(oa.hist, hCounts)
}

func (a *redAccumulator) finish(from, to time.Time, resSec int) *core.OTelREDSummary {
	bucketKeys := make([]int64, 0, len(a.byBucket))
	for ts := range a.byBucket {
		bucketKeys = append(bucketKeys, ts)
	}
	sort.Slice(bucketKeys, func(i, j int) bool { return bucketKeys[i] < bucketKeys[j] })

	series := make([]core.OTelREDPoint, 0, len(bucketKeys))
	for _, ts := range bucketKeys {
		ba := a.byBucket[ts]
		series = append(series, core.OTelREDPoint{
			Bucket:    time.Unix(ts, 0).UTC(),
			Requests:  ba.requests,
			Errors:    ba.errors,
			ErrorRate: safeRatio(ba.errors, ba.requests),
			P50MS:     otelwire.HistQuantileMS(ba.hist, 0.50),
			P95MS:     otelwire.HistQuantileMS(ba.hist, 0.95),
			P99MS:     otelwire.HistQuantileMS(ba.hist, 0.99),
			AvgMS:     avgMS(ba.durSumUS, ba.requests),
		})
	}

	ops := make([]core.OTelOperationStats, 0, len(a.byOp))
	for op, oa := range a.byOp {
		var timeShare float64
		if a.totalDurUS > 0 {
			timeShare = float64(oa.durSumUS) / float64(a.totalDurUS)
		}
		ops = append(ops, core.OTelOperationStats{
			Operation:   op,
			Requests:    oa.requests,
			Errors:      oa.errors,
			ErrorRate:   safeRatio(oa.errors, oa.requests),
			P50MS:       otelwire.HistQuantileMS(oa.hist, 0.50),
			P95MS:       otelwire.HistQuantileMS(oa.hist, 0.95),
			P99MS:       otelwire.HistQuantileMS(oa.hist, 0.99),
			AvgMS:       avgMS(oa.durSumUS, oa.requests),
			TotalTimeMS: round2(float64(oa.durSumUS) / 1000.0),
			TimeShare:   timeShare,
		})
	}
	sort.Slice(ops, func(i, j int) bool {
		if ops[i].TotalTimeMS != ops[j].TotalTimeMS {
			return ops[i].TotalTimeMS > ops[j].TotalTimeMS
		}
		if ops[i].Requests != ops[j].Requests {
			return ops[i].Requests > ops[j].Requests
		}
		return ops[i].Operation < ops[j].Operation
	})

	return &core.OTelREDSummary{
		From:              from,
		To:                to,
		ResolutionSeconds: resSec,
		TotalRequests:     a.totalReq,
		TotalErrors:       a.totalErr,
		ErrorRate:         safeRatio(a.totalErr, a.totalReq),
		P50MS:             otelwire.HistQuantileMS(a.totalHist, 0.50),
		P95MS:             otelwire.HistQuantileMS(a.totalHist, 0.95),
		P99MS:             otelwire.HistQuantileMS(a.totalHist, 0.99),
		Series:            series,
		Operations:        ops,
	}
}

// wholeBuckets returns the first and last start of the step-sized buckets contained in
// [from, to].
func wholeBuckets(from, to time.Time, step int64) (time.Time, time.Time, bool) {
	lo := (from.Unix() + step - 1) / step * step
	hi := to.Unix()/step*step - step
	return time.Unix(lo, 0).UTC(), time.Unix(hi, 0).UTC(), lo <= hi
}

func streamREDRows(ctx context.Context, db *sql.DB, table string, stepSec int64, serviceID, envID string, from, to time.Time, visit func(bucketTS int64, op string, req, errs, durSumUS int64, histBlob []byte)) error {
	fromSec := (from.Unix() / stepSec) * stepSec
	toSec := to.Unix()
	var (
		q    string
		args []any
	)
	if envID != "" {
		q = `SELECT bucket_ts, operation_key, requests, errors, duration_sum_us, hist_blob
			FROM ` + table + `
			WHERE service_id = ? AND environment_id = ? AND bucket_ts >= ? AND bucket_ts <= ?`
		args = []any{serviceID, envID, fromSec, toSec}
	} else {
		q = `SELECT bucket_ts, operation_key, requests, errors, duration_sum_us, hist_blob
			FROM ` + table + `
			WHERE service_id = ? AND bucket_ts >= ? AND bucket_ts <= ?`
		args = []any{serviceID, fromSec, toSec}
	}
	sqlRows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer sqlRows.Close()

	for sqlRows.Next() {
		var (
			bucketTS          int64
			op                string
			req, errs, durSum int64
			histBlob          []byte
		)
		if err := sqlRows.Scan(&bucketTS, &op, &req, &errs, &durSum, &histBlob); err != nil {
			return err
		}
		visit(bucketTS, op, req, errs, durSum, histBlob)
	}
	return sqlRows.Err()
}

// traceStrategy is how a service or project filter finds its traces. Both select the same rows.
type traceStrategy int

const (
	traceStrategyAuto traceStrategy = iota
	// traceByMembership collects every trace the services appear in, then sorts. Its cost
	// follows the number of their spans, so it suits quiet services.
	traceByMembership
	// traceByRecency walks traces newest first and tests each for membership, stopping at the
	// limit. Its cost follows the limit when the services appear in many traces.
	traceByRecency
)

// traceRecencyScanFactor bounds how many recent org traces the bounded recency path inspects
// per requested row (4x = requires >= 25% match share in the requested window before using
// recency order, otherwise falling back to indexed membership lookup).
const traceRecencyScanFactor = 4

// QueryTraces lists matching traces for one organization ordered newest-first.
// Reads on an org with no stored telemetry return an empty slice without creating files.
func (s *Store) QueryTraces(ctx context.Context, orgID, orgSlug string, f TraceFilter) ([]core.OTelTraceSummary, error) {
	out, _, err := s.queryTracesWithStats(ctx, orgID, orgSlug, f, traceStrategyAuto)
	return out, err
}

func (s *Store) queryTraces(ctx context.Context, orgID, orgSlug string, f TraceFilter, strategy traceStrategy) ([]core.OTelTraceSummary, error) {
	out, _, err := s.queryTracesWithStats(ctx, orgID, orgSlug, f, strategy)
	return out, err
}

type traceQueryStats struct {
	recencyAttempted bool
	usedRecency      bool
}

func hasSelectiveTraceFilters(f TraceFilter) bool {
	return f.Status != "" ||
		f.HTTPStatus > 0 ||
		f.Operation != "" ||
		f.DeploymentID != "" ||
		f.MinDurationMS > 0
}

func (s *Store) queryTracesWithStats(ctx context.Context, orgID, orgSlug string, f TraceFilter, strategy traceStrategy) ([]core.OTelTraceSummary, traceQueryStats, error) {
	var stats traceQueryStats
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil {
		return nil, stats, err
	}
	if h == nil {
		return []core.OTelTraceSummary{}, stats, nil
	}
	defer release()

	db, err := h.getTracesReadDB(ctx, s.now())
	if err != nil {
		return nil, stats, err
	}
	if db == nil {
		return []core.OTelTraceSummary{}, stats, nil
	}

	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}

	hasFrom := !f.From.IsZero()
	hasTo := !f.To.IsZero()
	var fromNS, toNS int64
	if hasFrom {
		fromNS = f.From.UTC().UnixNano()
	}
	if hasTo {
		toNS = f.To.UTC().UnixNano()
	}

	var (
		cursorStartNS int64
		hasCursor     bool
	)
	if f.BeforeID > 0 {
		if err := db.QueryRowContext(ctx, `SELECT started_at_ns FROM trace_summaries WHERE id = ?`, f.BeforeID).Scan(&cursorStartNS); err == nil {
			hasCursor = true
		}
	}

	// An ID search reads a handful of rows through its own index, whatever the services.
	byID := strings.TrimSpace(f.TraceID) != "" || strings.TrimSpace(f.RequestID) != ""
	hasServiceFilter := f.ServiceID != "" || len(f.ProjectServiceIDs) > 0
	if strategy == traceStrategyAuto {
		if byID {
			strategy = traceByRecency
		} else if hasServiceFilter && !hasSelectiveTraceFilters(f) && (f.BeforeID <= 0 || hasCursor) {
			// Try a strictly bounded scan of the most recent org traces in [From, To] (up to
			// limit*4 rows). This serves busy services (>= 25% share of recent org traces) in
			// O(limit) without ever scanning the whole table for minority services, filtered
			// queries, or quiet historical windows.
			stats.recencyAttempted = true
			out, ok, err := tryQueryTracesByRecency(ctx, h, db, f, limit, fromNS, toNS, hasFrom, hasTo, cursorStartNS, hasCursor)
			if err != nil {
				return nil, stats, err
			}
			if ok {
				stats.usedRecency = true
				return out, stats, nil
			}
			strategy = traceByMembership
		} else {
			strategy = traceByMembership
		}
	}

	var where []string
	var args []any

	rootToNS := toNS
	hasRootTo := hasTo
	if hasCursor && (!hasRootTo || cursorStartNS < rootToNS) {
		rootToNS = cursorStartNS
		hasRootTo = true
	}

	if len(f.ProjectServiceIDs) > 0 {
		clause, a := traceMembership(strategy, f.ProjectServiceIDs, "", fromNS, rootToNS, hasFrom, hasRootTo)
		where = append(where, clause)
		args = append(args, a...)
	}
	if f.ServiceID != "" {
		clause, a := traceMembership(strategy, []string{f.ServiceID}, f.EnvironmentID, fromNS, rootToNS, hasFrom, hasRootTo)
		where = append(where, clause)
		args = append(args, a...)
	} else if f.EnvironmentID != "" {
		where = append(where, "ts.environment_id = ?")
		args = append(args, f.EnvironmentID)
	}
	if f.Status != "" {
		where = append(where, "ts.status = ?")
		args = append(args, strings.ToLower(strings.TrimSpace(f.Status)))
	}
	if f.Operation != "" {
		where = append(where, "(ts.root_span_name = ? OR ts.http_route = ? OR (ts.http_method != '' AND ts.http_route != '' AND (ts.http_method || ' ' || ts.http_route) = ?))")
		args = append(args, f.Operation, f.Operation, f.Operation)
	}
	if f.HTTPStatus > 0 {
		where = append(where, "ts.http_status = ?")
		args = append(args, f.HTTPStatus)
	}
	if f.DeploymentID != "" {
		where = append(where, "ts.deployment_id = ?")
		args = append(args, f.DeploymentID)
	}
	if f.TraceID != "" {
		raw := strings.TrimSpace(f.TraceID)
		if isHexTraceID(raw) {
			where = append(where, "ts.trace_id = ?")
			args = append(args, strings.ToLower(raw))
		} else if rid := normalizeRequestID(raw); rid != "" {
			where = append(where, "(ts.trace_id = ? OR ts.request_id = ?)")
			args = append(args, strings.ToLower(raw), rid)
		} else {
			where = append(where, "ts.trace_id = ?")
			args = append(args, strings.ToLower(raw))
		}
	}
	if raw := strings.TrimSpace(f.RequestID); raw != "" {
		rid := normalizeRequestID(raw)
		if rid == "" {
			return []core.OTelTraceSummary{}, stats, nil
		}
		where = append(where, "ts.request_id = ?")
		args = append(args, rid)
	}
	if f.MinDurationMS > 0 {
		where = append(where, "ts.duration_us >= ?")
		args = append(args, int64(f.MinDurationMS*1000))
	}
	if hasFrom {
		where = append(where, "ts.started_at_ns >= ?")
		args = append(args, fromNS)
	}
	if hasTo {
		where = append(where, "ts.started_at_ns <= ?")
		args = append(args, toNS)
	}
	if f.BeforeID > 0 {
		if hasCursor {
			// The first term is implied by the second; it lets the time index seek to the cursor.
			where = append(where, "ts.started_at_ns <= ? AND (ts.started_at_ns < ? OR (ts.started_at_ns = ? AND ts.id < ?))")
			args = append(args, cursorStartNS, cursorStartNS, cursorStartNS, f.BeforeID)
		} else {
			where = append(where, "ts.id < ?")
			args = append(args, f.BeforeID)
		}
	}

	q := traceSummarySelectSQL
	// Only explicit traceByRecency callers (e.g. strategy agreement tests) force the FIFO index directly.
	if strategy == traceByRecency && !byID && hasServiceFilter {
		q += " INDEXED BY idx_trace_summaries_fifo"
		stats.usedRecency = true
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY ts.started_at_ns DESC, ts.id DESC LIMIT ?"
	args = append(args, limit)

	out, err := queryTraceSummaryRows(ctx, db, q, args...)
	return out, stats, err
}

const traceSummarySelectSQL = `SELECT ts.id, ts.trace_id, ts.request_id, ts.service_id, ts.service_name, ts.environment_id,
		ts.deployment_id, ts.instance_id, ts.root_span_name, ts.root_kind,
		ts.http_method, ts.http_route, ts.http_status, ts.status,
		ts.started_at_ns, ts.duration_us, ts.span_count, ts.error_span_count,
		ts.error_type, ts.error_message, ts.error_group
		FROM trace_summaries ts`

func queryTraceSummaryRows(ctx context.Context, db *sql.DB, q string, args ...any) ([]core.OTelTraceSummary, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []core.OTelTraceSummary{}
	for rows.Next() {
		var (
			item        core.OTelTraceSummary
			startedAtNS int64
			durationUS  int64
		)
		if err := rows.Scan(
			&item.ID, &item.TraceID, &item.RequestID, &item.ServiceID, &item.ServiceName, &item.EnvironmentID,
			&item.DeploymentID, &item.InstanceID, &item.RootSpanName, &item.RootKind,
			&item.HTTPMethod, &item.HTTPRoute, &item.HTTPStatus, &item.Status,
			&startedAtNS, &durationUS, &item.SpanCount, &item.ErrorSpanCount,
			&item.ErrorType, &item.ErrorMessage, &item.ErrorGroup,
		); err != nil {
			return nil, err
		}
		item.StartedAt = time.Unix(0, startedAtNS).UTC()
		item.DurationMS = float64(durationUS) / 1000.0
		out = append(out, item)
	}
	return out, rows.Err()
}

// tryQueryTracesByRecency walks at most limit*traceRecencyScanFactor recent org traces in
// [From, To] (at or before BeforeID) newest-first. It returns ok=true only when either
// limit matching traces are collected (proving >= 25% recent match density) or the entire
// requested window contains fewer than sampleWindow traces. Otherwise it returns ok=false
// so the caller falls back to indexed service/span membership lookup.
func tryQueryTracesByRecency(
	ctx context.Context,
	h *orgHandle,
	db *sql.DB,
	f TraceFilter,
	limit int,
	fromNS, toNS int64,
	hasFrom, hasTo bool,
	cursorStartNS int64,
	hasCursor bool,
) ([]core.OTelTraceSummary, bool, error) {
	var matchClauses []string
	var matchArgs []any
	if len(f.ProjectServiceIDs) > 0 {
		clause, a := traceMembership(traceByRecency, f.ProjectServiceIDs, "", fromNS, toNS, hasFrom, hasTo)
		matchClauses = append(matchClauses, clause)
		matchArgs = append(matchArgs, a...)
	}
	if f.ServiceID != "" {
		clause, a := traceMembership(traceByRecency, []string{f.ServiceID}, f.EnvironmentID, fromNS, toNS, hasFrom, hasTo)
		matchClauses = append(matchClauses, clause)
		matchArgs = append(matchArgs, a...)
	} else if f.EnvironmentID != "" {
		matchClauses = append(matchClauses, "ts.environment_id = ?")
		matchArgs = append(matchArgs, f.EnvironmentID)
	}

	var timeWhere []string
	var timeArgs []any
	if hasFrom {
		timeWhere = append(timeWhere, "ts.started_at_ns >= ?")
		timeArgs = append(timeArgs, fromNS)
	}
	if hasTo {
		timeWhere = append(timeWhere, "ts.started_at_ns <= ?")
		timeArgs = append(timeArgs, toNS)
	}
	if hasCursor {
		timeWhere = append(timeWhere, "ts.started_at_ns <= ? AND (ts.started_at_ns < ? OR (ts.started_at_ns = ? AND ts.id < ?))")
		timeArgs = append(timeArgs, cursorStartNS, cursorStartNS, cursorStartNS, f.BeforeID)
	}

	sampleWindow := limit * traceRecencyScanFactor
	scanQ := "SELECT ts.id, CASE WHEN (" + strings.Join(matchClauses, " AND ") + ") THEN 1 ELSE 0 END FROM trace_summaries ts INDEXED BY idx_trace_summaries_fifo"
	if len(timeWhere) > 0 {
		scanQ += " WHERE " + strings.Join(timeWhere, " AND ")
	}
	scanQ += " ORDER BY ts.started_at_ns DESC, ts.id DESC LIMIT ?"
	scanArgs := make([]any, 0, len(matchArgs)+len(timeArgs)+1)
	scanArgs = append(scanArgs, matchArgs...)
	scanArgs = append(scanArgs, timeArgs...)
	scanArgs = append(scanArgs, sampleWindow)

	// Hold RLock across the bounded scan and PK fetch so concurrent retention pruning
	// cannot delete matched IDs between the two queries.
	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	rows, err := db.QueryContext(ctx, scanQ, scanArgs...)
	if err != nil {
		return nil, false, err
	}
	matchedIDs := make([]any, 0, limit)
	scanned := 0
	for rows.Next() {
		scanned++
		var id int64
		var matched int
		if err := rows.Scan(&id, &matched); err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		if matched != 0 {
			matchedIDs = append(matchedIDs, id)
			if len(matchedIDs) == limit {
				break
			}
		}
	}
	rerr := rows.Err()
	_ = rows.Close()
	if rerr != nil {
		return nil, false, rerr
	}

	if len(matchedIDs) < limit && scanned >= sampleWindow {
		return nil, false, nil
	}
	if len(matchedIDs) == 0 {
		return []core.OTelTraceSummary{}, true, nil
	}

	fetchQ := traceSummarySelectSQL + " WHERE ts.id IN (" + placeholders(len(matchedIDs)) + ") ORDER BY ts.started_at_ns DESC, ts.id DESC"
	out, err := queryTraceSummaryRows(ctx, db, fetchQ, matchedIDs...)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// traceMembership matches traces that the services root or have a span in, at or after from.
func traceMembership(strategy traceStrategy, serviceIDs []string, envID string, fromNS, toNS int64, hasFrom, hasTo bool) (string, []any) {
	ph := placeholders(len(serviceIDs))
	var args []any
	match := func(prefix, timeColumn string, upTo bool) string {
		c := prefix + "service_id IN (" + ph + ")"
		for _, id := range serviceIDs {
			args = append(args, id)
		}
		if envID != "" {
			c += " AND " + prefix + "environment_id = ?"
			args = append(args, envID)
		}
		if hasFrom {
			c += " AND " + prefix + timeColumn + " >= ?"
			args = append(args, fromNS)
		}
		if upTo && hasTo {
			c += " AND " + prefix + timeColumn + " <= ?"
			args = append(args, toNS)
		}
		return c
	}
	// Spans have no upper bound: a trace that started in the window may reach a service hours later.
	if strategy == traceByRecency {
		root := match("ts.", "started_at_ns", true)
		span := match("sp.", "start_ns", false)
		return "((" + root + ") OR EXISTS (SELECT 1 FROM trace_spans sp INDEXED BY idx_trace_spans_row_parent WHERE sp.trace_row_id = ts.id AND " + span + "))", args
	}
	// A UNION inside IN (...) drives off idx_trace_summaries_svc_env_start and the covering
	// idx_trace_spans_svc_env_time_row instead of running a subquery on every summary.
	root := match("", "started_at_ns", true)
	span := match("", "start_ns", false)
	return "ts.id IN (SELECT id FROM trace_summaries WHERE " + root + " UNION SELECT trace_row_id FROM trace_spans WHERE " + span + ")", args
}

// GetTrace returns the full cross-service span waterfall for traceID sorted by start_unix_ns.
func (s *Store) GetTrace(ctx context.Context, orgID, orgSlug, traceID string) (*core.OTelTraceDetail, error) {
	traceID = strings.ToLower(strings.TrimSpace(traceID))
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return nil, core.ErrNotFound
	}
	defer release()

	db, err := h.getTracesReadDB(ctx, s.now())
	if err != nil {
		return nil, err
	}
	if db == nil {
		return nil, core.ErrNotFound
	}

	var (
		detail      core.OTelTraceDetail
		startedAtNS int64
		durationUS  int64
		rootSvcID   string
		rootSvcName string
	)
	err = db.QueryRowContext(ctx, `SELECT trace_id, request_id, service_id, service_name, status, started_at_ns, duration_us, span_count, error_span_count
		FROM trace_summaries WHERE trace_id = ?`, traceID).Scan(
		&detail.TraceID, &detail.RequestID, &rootSvcID, &rootSvcName, &detail.Status, &startedAtNS, &durationUS, &detail.SpanCount, &detail.ErrorCount,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, core.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	detail.StartedAt = time.Unix(0, startedAtNS).UTC()
	detail.DurationMS = float64(durationUS) / 1000.0

	rows, err := db.QueryContext(ctx, `SELECT trace_id, span_id, parent_span_id,
		service_id, service_name, environment_id, name, kind,
		start_ns, duration_us, status, status_message, attrs_json, events_json
		FROM trace_spans WHERE trace_id = ?
		ORDER BY start_ns ASC, id ASC`, traceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	svcSeen := map[string]bool{}
	var services []string
	addSvc := func(name, id string) {
		label := name
		if label == "" {
			label = id
		}
		if label != "" && !svcSeen[label] {
			svcSeen[label] = true
			services = append(services, label)
		}
	}

	spans := []core.OTelSpan{}
	for rows.Next() {
		var (
			sp         core.OTelSpan
			durUS      int64
			attrsJSON  string
			eventsJSON string
		)
		if err := rows.Scan(
			&sp.TraceID, &sp.SpanID, &sp.ParentSpanID,
			&sp.ServiceID, &sp.ServiceName, &sp.EnvironmentID, &sp.Name, &sp.Kind,
			&sp.StartUnixNS, &durUS, &sp.Status, &sp.StatusMessage, &attrsJSON, &eventsJSON,
		); err != nil {
			return nil, err
		}
		sp.DurationMS = float64(durUS) / 1000.0
		if attrsJSON != "" && attrsJSON != "{}" {
			var m map[string]string
			if json.Unmarshal([]byte(attrsJSON), &m) == nil && len(m) > 0 {
				sp.Attributes = m
			}
		}
		if eventsJSON != "" && eventsJSON != "[]" {
			var evs []core.OTelSpanEvent
			if json.Unmarshal([]byte(eventsJSON), &evs) == nil && len(evs) > 0 {
				sp.Events = evs
			}
		}
		addSvc(sp.ServiceName, sp.ServiceID)
		spans = append(spans, sp)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(services) == 0 {
		addSvc(rootSvcName, rootSvcID)
	}
	if services == nil {
		services = []string{}
	}
	detail.Services = services
	detail.Spans = spans
	return &detail, nil
}

// QueryServiceMap aggregates cross-service caller -> callee dependency edges
// where parent.service_id != child.service_id. Whole hours come from the pre-aggregated
// service_map_1h; spans supply the partial hours at both ends of the window and everything before
// otel_meta.service_map_since, which was stored before the table was kept.
func (s *Store) QueryServiceMap(ctx context.Context, orgID, orgSlug string, serviceIDs []string, envID string, from, to time.Time) ([]core.OTelServiceMapEdge, error) {
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return []core.OTelServiceMapEdge{}, nil
	}
	defer release()

	db, err := h.getTracesReadDB(ctx, s.now())
	if err != nil {
		return nil, err
	}
	if db == nil {
		return []core.OTelServiceMapEdge{}, nil
	}
	// One snapshot, so a span ingested between the queries is counted exactly once.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var since int64
	if err := tx.QueryRowContext(ctx, `SELECT service_map_since FROM otel_meta LIMIT 1`).Scan(&since); err != nil {
		return nil, err
	}
	const hourNS = int64(time.Hour)
	fromNS, endNS := int64(0), int64(math.MaxInt64) // [fromNS, endNS)
	if !from.IsZero() {
		fromNS = max(from.UTC().UnixNano(), 0)
	}
	if !to.IsZero() {
		endNS = to.UTC().UnixNano() + 1
	}
	// Whole hours [firstNS, lastNS) are read from the table.
	firstNS := max((fromNS+hourNS-1)/hourNS*hourNS, since*1e9)
	lastNS := endNS
	if !to.IsZero() {
		lastNS = endNS / hourNS * hourNS
	}

	acc := serviceMapEdges{}
	if firstNS >= lastNS {
		if err := acc.addSpans(ctx, tx, serviceIDs, envID, fromNS, endNS); err != nil {
			return nil, err
		}
		return acc.sorted(), nil
	}
	if err := acc.addSpans(ctx, tx, serviceIDs, envID, fromNS, firstNS); err != nil {
		return nil, err
	}
	if err := acc.addHours(ctx, tx, serviceIDs, envID, firstNS/1e9, lastNS/1e9); err != nil {
		return nil, err
	}
	if err := acc.addSpans(ctx, tx, serviceIDs, envID, lastNS, endNS); err != nil {
		return nil, err
	}
	return acc.sorted(), nil
}

type serviceMapTotal struct {
	edge     core.OTelServiceMapEdge
	durSumUS int64
}

// serviceMapEdges sums edges by source and target service.
type serviceMapEdges map[[2]string]*serviceMapTotal

// addHours adds the service_map_1h buckets in [fromSec, endSec).
func (m serviceMapEdges) addHours(ctx context.Context, tx *sql.Tx, serviceIDs []string, envID string, fromSec, endSec int64) error {
	where := []string{"bucket_ts >= ?", "bucket_ts < ?"}
	args := []any{fromSec, endSec}
	if envID != "" {
		where = append(where, "source_environment_id = ? AND target_environment_id = ?")
		args = append(args, envID, envID)
	}
	where, args = serviceMapScope(where, args, "source_service_id", "target_service_id", serviceIDs)
	err := m.add(ctx, tx, `SELECT
		source_service_id,
		MAX(source_service_name),
		target_service_id,
		MAX(target_service_name),
		SUM(calls),
		SUM(errors),
		SUM(duration_sum_us)
		FROM service_map_1h
		WHERE `+strings.Join(where, " AND ")+`
		GROUP BY source_service_id, target_service_id`, args)
	if err != nil && strings.Contains(err.Error(), "no such table") {
		return nil // created with the first cross-service edge
	}
	return err
}

// addSpans adds the edges of child spans that started in [fromNS, endNS).
func (m serviceMapEdges) addSpans(ctx context.Context, tx *sql.Tx, serviceIDs []string, envID string, fromNS, endNS int64) error {
	if fromNS >= endNS {
		return nil
	}
	where := []string{
		"c.parent_span_id != ''",
		"p.service_id != c.service_id",
		"c.start_ns >= ?",
		"c.start_ns < ?",
	}
	args := []any{fromNS, endNS}
	if envID != "" {
		where = append(where, "c.environment_id = ? AND p.environment_id = ?")
		args = append(args, envID, envID)
	}
	where, args = serviceMapScope(where, args, "p.service_id", "c.service_id", serviceIDs)
	return m.add(ctx, tx, `SELECT
		p.service_id,
		MAX(p.service_name),
		c.service_id,
		MAX(c.service_name),
		COUNT(*),
		SUM(CASE WHEN c.status = 'error' THEN 1 ELSE 0 END),
		SUM(c.duration_us)
		FROM trace_spans c
		JOIN trace_spans p ON p.trace_id = c.trace_id AND p.span_id = c.parent_span_id
		WHERE `+strings.Join(where, " AND ")+`
		GROUP BY p.service_id, c.service_id`, args)
}

func serviceMapScope(where []string, args []any, source, target string, serviceIDs []string) ([]string, []any) {
	if len(serviceIDs) == 0 {
		return where, args
	}
	ph := placeholders(len(serviceIDs))
	where = append(where, fmt.Sprintf("(%s IN (%s) OR %s IN (%s))", source, ph, target, ph))
	for range 2 {
		for _, id := range serviceIDs {
			args = append(args, id)
		}
	}
	return where, args
}

func (m serviceMapEdges) add(ctx context.Context, tx *sql.Tx, query string, args []any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			e        core.OTelServiceMapEdge
			durSumUS int64
		)
		if err := rows.Scan(
			&e.SourceServiceID, &e.SourceServiceName,
			&e.TargetServiceID, &e.TargetServiceName,
			&e.Calls, &e.Errors, &durSumUS,
		); err != nil {
			return err
		}
		k := [2]string{e.SourceServiceID, e.TargetServiceID}
		t := m[k]
		if t == nil {
			m[k] = &serviceMapTotal{edge: e, durSumUS: durSumUS}
			continue
		}
		t.edge.SourceServiceName = max(t.edge.SourceServiceName, e.SourceServiceName)
		t.edge.TargetServiceName = max(t.edge.TargetServiceName, e.TargetServiceName)
		t.edge.Calls += e.Calls
		t.edge.Errors += e.Errors
		t.durSumUS += durSumUS
	}
	return rows.Err()
}

// sorted returns the edges with the busiest first.
func (m serviceMapEdges) sorted() []core.OTelServiceMapEdge {
	out := make([]core.OTelServiceMapEdge, 0, len(m))
	for _, t := range m {
		t.edge.ErrorRate = safeRatio(t.edge.Errors, t.edge.Calls)
		t.edge.AvgMS = avgMS(t.durSumUS, t.edge.Calls)
		out = append(out, t.edge)
	}
	slices.SortFunc(out, func(a, b core.OTelServiceMapEdge) int {
		return cmp.Or(
			cmp.Compare(b.Calls, a.Calls),
			cmp.Compare(a.SourceServiceID, b.SourceServiceID),
			cmp.Compare(a.TargetServiceID, b.TargetServiceID),
		)
	})
	return out
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func safeRatio(num, den int64) float64 {
	if den <= 0 {
		return 0
	}
	return float64(num) / float64(den)
}

func avgMS(durSumUS, count int64) float64 {
	if count <= 0 {
		return 0
	}
	return round2((float64(durSumUS) / float64(count)) / 1000.0)
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func isHexTraceID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// normalizeRequestID accepts either a bare X-Berth-Request-Id ("Fjwmxyhgzoc") or a full
// X-Berth-Id ("401a9e65::dep_xxx::Fjwmxyhgzoc") and returns the trailing request id segment.
func normalizeRequestID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if i := strings.LastIndex(s, "::"); i >= 0 {
		s = strings.TrimSpace(s[i+2:])
	}
	if len(s) > 128 {
		return ""
	}
	return s
}
