package otelstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/otelwire"
)

const (
	clockSkewFuture = 5 * time.Minute
	ackRetention    = time.Hour
	maxMessageBytes = 256
	maxOpKeyBytes   = 256
	summaryOverhead = 256
	spanOverhead    = 192
	redRowOverhead  = 128
)

// IngestBatch atomically persists RED metric buckets (to metrics.db) and trace
// bundles (to traces.db) for one organization.
//
// Records outside [now-90d, now+5m] or tagged for a different org_id are dropped.
// Replaying an already-acked batchID skips duplicate RED increments and summary
// counter additions; spans are always deduplicated by UNIQUE(trace_id, span_id).
func (s *Store) IngestBatch(ctx context.Context, orgID, orgSlug, batchID string, red []otelwire.REDBucket, traces []otelwire.TraceBundle, now time.Time) (int, error) {
	if err := ValidateOrgSlug(orgSlug); err != nil {
		return 0, err
	}
	if strings.TrimSpace(orgID) == "" {
		return 0, fmt.Errorf("missing org_id: %w", ErrInvalidSlug)
	}
	if now.IsZero() {
		now = s.now()
	} else {
		now = now.UTC()
	}

	minTime := now.Add(-time.Duration(DefaultRetentionDays) * 24 * time.Hour)
	maxTime := now.Add(clockSkewFuture)

	validRED := make([]otelwire.REDBucket, 0, len(red))
	for _, b := range red {
		if b.OrgID != "" && b.OrgID != orgID {
			continue
		}
		if b.ServiceID == "" || b.BucketUnix <= 0 {
			continue
		}
		bt := time.Unix(b.BucketUnix, 0).UTC()
		if bt.Before(minTime) || bt.After(maxTime) {
			continue
		}
		if b.Requests <= 0 && b.Errors <= 0 && len(b.Hist) == 0 {
			continue
		}
		validRED = append(validRED, b)
	}

	validTraces := make([]otelwire.TraceBundle, 0, len(traces))
	for _, tb := range traces {
		if tb.OrgID != "" && tb.OrgID != orgID {
			continue
		}
		tb.TraceID = strings.ToLower(strings.TrimSpace(tb.TraceID))
		if tb.TraceID == "" || tb.ServiceID == "" || tb.StartedAtNS <= 0 {
			continue
		}
		st := time.Unix(0, tb.StartedAtNS).UTC()
		if st.Before(minTime) || st.After(maxTime) {
			continue
		}
		validTraces = append(validTraces, tb)
	}

	if len(validRED) == 0 && len(validTraces) == 0 {
		return 0, nil
	}

	prefer := dbAny
	if len(validTraces) > 0 && len(validRED) == 0 {
		prefer = dbTraces
	} else if len(validRED) > 0 && len(validTraces) == 0 {
		prefer = dbMetrics
	}
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, true, prefer)
	if err != nil {
		return 0, err
	}
	defer release()

	// Pre-resolve and decode any SourceMaps needed for error stacktraces BEFORE acquiring
	// h.writeMu.Lock() or opening the traces.db write transaction.
	var preloadedMaps map[ingestSourceMapKey]*SourceMap
	if len(validTraces) > 0 && bundlesHaveErrorCandidates(validTraces) {
		preloadedMaps, err = h.preloadTraceSourceMaps(ctx, validTraces, now)
		if err != nil {
			return 0, err
		}
	}

	h.writeMu.Lock()
	defer h.writeMu.Unlock()

	accepted := 0
	if len(validRED) > 0 {
		n, err := h.ingestRED(ctx, batchID, validRED, now)
		if err != nil {
			return accepted, err
		}
		accepted += n
	}
	if len(validTraces) > 0 {
		n, err := h.ingestTraces(ctx, batchID, validTraces, preloadedMaps, now)
		if err != nil {
			return accepted, err
		}
		accepted += n
	}
	return accepted, nil
}

type redAggKey struct {
	svc      string
	env      string
	bucketTS int64
	op       string
}

type redBucketScope struct {
	svc      string
	env      string
	bucketTS int64
}

type redTableStmts struct {
	selStmt *sql.Stmt
	updStmt *sql.Stmt
	cntStmt *sql.Stmt
	insStmt *sql.Stmt
	opCount map[redBucketScope]int
}

func prepareREDTableStmts(ctx context.Context, tx *sql.Tx, table string) (*redTableStmts, error) {
	selStmt, err := tx.PrepareContext(ctx, `SELECT hist_blob FROM `+table+`
		WHERE service_id = ? AND environment_id = ? AND bucket_ts = ? AND operation_key = ?`)
	if err != nil {
		return nil, err
	}
	updStmt, err := tx.PrepareContext(ctx, `UPDATE `+table+`
		SET requests = requests + ?, errors = errors + ?,
		    duration_sum_us = duration_sum_us + ?,
		    duration_max_us = MAX(duration_max_us, ?),
		    hist_blob = ?
		WHERE service_id = ? AND environment_id = ? AND bucket_ts = ? AND operation_key = ?`)
	if err != nil {
		_ = selStmt.Close()
		return nil, err
	}
	cntStmt, err := tx.PrepareContext(ctx, `SELECT COUNT(*) FROM `+table+`
		WHERE service_id = ? AND environment_id = ? AND bucket_ts = ?`)
	if err != nil {
		_ = selStmt.Close()
		_ = updStmt.Close()
		return nil, err
	}
	insStmt, err := tx.PrepareContext(ctx, `INSERT INTO `+table+`
		(service_id, environment_id, bucket_ts, operation_key, requests, errors, duration_sum_us, duration_max_us, hist_blob)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = selStmt.Close()
		_ = updStmt.Close()
		_ = cntStmt.Close()
		return nil, err
	}
	return &redTableStmts{
		selStmt: selStmt,
		updStmt: updStmt,
		cntStmt: cntStmt,
		insStmt: insStmt,
		opCount: map[redBucketScope]int{},
	}, nil
}

func (st *redTableStmts) close() {
	if st == nil {
		return
	}
	_ = st.selStmt.Close()
	_ = st.updStmt.Close()
	_ = st.cntStmt.Close()
	_ = st.insStmt.Close()
}

func (st *redTableStmts) upsert(ctx context.Context, serviceID, envID string, bucketTS int64, op string, b *otelwire.REDBucket) (int64, error) {
	var existingBlob []byte
	err := st.selStmt.QueryRowContext(ctx, serviceID, envID, bucketTS, op).Scan(&existingBlob)
	if err == nil {
		merged := otelwire.MergeHist(otelwire.DecodeHist(existingBlob), b.Hist)
		newBlob := otelwire.EncodeHist(merged)
		if _, err := st.updStmt.ExecContext(ctx,
			b.Requests, b.Errors, b.DurationSumUS, b.DurationMaxUS, newBlob,
			serviceID, envID, bucketTS, op); err != nil {
			return 0, err
		}
		return max(int64(len(newBlob)-len(existingBlob)), 0), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}

	scope := redBucketScope{svc: serviceID, env: envID, bucketTS: bucketTS}
	if op != OverflowOperation {
		count, ok := st.opCount[scope]
		if !ok {
			if err := st.cntStmt.QueryRowContext(ctx, serviceID, envID, bucketTS).Scan(&count); err != nil {
				return 0, err
			}
			st.opCount[scope] = count
		}
		if count >= MaxOpsPerBucket {
			return st.upsert(ctx, serviceID, envID, bucketTS, OverflowOperation, b)
		}
	}

	histBlob := otelwire.EncodeHist(otelwire.MergeHist(nil, b.Hist))
	if _, err := st.insStmt.ExecContext(ctx,
		serviceID, envID, bucketTS, op, b.Requests, b.Errors, b.DurationSumUS, b.DurationMaxUS, histBlob); err != nil {
		return 0, err
	}
	if count, ok := st.opCount[scope]; ok {
		st.opCount[scope] = count + 1
	}
	return int64(redRowOverhead + len(op) + len(histBlob)), nil
}

func (h *orgHandle) ingestRED(ctx context.Context, batchID string, buckets []otelwire.REDBucket, now time.Time) (int, error) {
	// Pre-aggregate duplicate (service, env, bucket, op) entries in memory BEFORE opening the
	// write transaction so multi-minute or multi-replica batches touch each DB row once.
	todaySec := utcDayStart(now)
	dirtyDays := map[int64]bool{}

	agg1m := make(map[redAggKey]*otelwire.REDBucket, len(buckets))
	keys1m := make([]redAggKey, 0, len(buckets))
	agg1h := make(map[redAggKey]*otelwire.REDBucket, len(buckets))
	keys1h := make([]redAggKey, 0, len(buckets))

	mergeInto := func(m map[redAggKey]*otelwire.REDBucket, keys *[]redAggKey, k redAggKey, b otelwire.REDBucket) {
		cur := m[k]
		if cur == nil {
			cp := otelwire.REDBucket{
				ServiceID:     b.ServiceID,
				EnvironmentID: b.EnvironmentID,
				BucketUnix:    k.bucketTS,
				Operation:     k.op,
				Requests:      b.Requests,
				Errors:        b.Errors,
				DurationSumUS: b.DurationSumUS,
				DurationMaxUS: b.DurationMaxUS,
				Hist:          otelwire.MergeHist(nil, b.Hist),
			}
			m[k] = &cp
			*keys = append(*keys, k)
			return
		}
		cur.Requests += b.Requests
		cur.Errors += b.Errors
		cur.DurationSumUS += b.DurationSumUS
		if b.DurationMaxUS > cur.DurationMaxUS {
			cur.DurationMaxUS = b.DurationMaxUS
		}
		cur.Hist = otelwire.MergeHist(cur.Hist, b.Hist)
	}

	for _, b := range buckets {
		op := normalizeOp(b.Operation)
		bucket1m := (b.BucketUnix / 60) * 60
		bucket1h := (b.BucketUnix / 3600) * 3600
		if bucketDay := (b.BucketUnix / daySec) * daySec; bucketDay < todaySec {
			dirtyDays[bucketDay] = true
		}
		mergeInto(agg1m, &keys1m, redAggKey{svc: b.ServiceID, env: b.EnvironmentID, bucketTS: bucket1m, op: op}, b)
		mergeInto(agg1h, &keys1h, redAggKey{svc: b.ServiceID, env: b.EnvironmentID, bucketTS: bucket1h, op: op}, b)
	}

	db, err := h.getMetricsDB(ctx, true, now)
	if err != nil {
		return 0, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if batchID != "" {
		var seen int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM acked_batches WHERE batch_id = ?`, batchID).Scan(&seen)
		if err == nil {
			return 0, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}

	stmts1m, err := prepareREDTableStmts(ctx, tx, "service_red_1m")
	if err != nil {
		return 0, err
	}
	defer stmts1m.close()

	stmts1h, err := prepareREDTableStmts(ctx, tx, "service_red_1h")
	if err != nil {
		return 0, err
	}
	defer stmts1h.close()

	usageDelta := map[[2]string]int64{}
	for _, k := range keys1m {
		added, err := stmts1m.upsert(ctx, k.svc, k.env, k.bucketTS, k.op, agg1m[k])
		if err != nil {
			return 0, err
		}
		if added > 0 {
			usageDelta[[2]string{k.svc, k.env}] += added
		}
	}
	for _, k := range keys1h {
		added, err := stmts1h.upsert(ctx, k.svc, k.env, k.bucketTS, k.op, agg1h[k])
		if err != nil {
			return 0, err
		}
		if added > 0 {
			usageDelta[[2]string{k.svc, k.env}] += added
		}
	}

	if len(usageDelta) > 0 {
		usageStmt, err := tx.PrepareContext(ctx, `INSERT INTO metric_usage(service_id, environment_id, bytes) VALUES (?, ?, ?)
			ON CONFLICT(service_id, environment_id) DO UPDATE SET bytes = bytes + excluded.bytes`)
		if err != nil {
			return 0, err
		}
		for key, bytesAdded := range usageDelta {
			if _, err := usageStmt.ExecContext(ctx, key[0], key[1], bytesAdded); err != nil {
				_ = usageStmt.Close()
				return 0, err
			}
		}
		_ = usageStmt.Close()
	}

	if batchID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO acked_batches(batch_id, acked_at) VALUES (?, ?)`, batchID, now.Unix()); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM acked_batches WHERE acked_at < ?`, now.Add(-ackRetention).Unix()); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if len(dirtyDays) > 0 {
		h.markWarmDirtyDays(dirtyDays, nil)
	}
	return len(buckets), nil
}

type traceUsageDelta struct {
	bytes int64
	count int64
}

type serviceMapKey struct {
	bucketTS int64
	srcSvc   string
	srcEnv   string
	dstSvc   string
	dstEnv   string
}

type serviceMapAgg struct {
	srcName  string
	dstName  string
	calls    int64
	errors   int64
	durSumUS int64
}

type spanRef struct {
	serviceID   string
	serviceName string
	envID       string
}

type preparedSpan struct {
	wire       otelwire.SpanWire
	spanID     string
	parentID   string
	svcID      string
	svcName    string
	envID      string
	startNS    int64
	durUS      int64
	status     string
	statusMsg  string
	attrsJSON  string
	eventsJSON string
	sizeBytes  int64
}

type traceIngestTx struct {
	tx             *sql.Tx
	selSummaryStmt *sql.Stmt
	insSummaryStmt *sql.Stmt
	updSummaryStmt *sql.Stmt
	insSpanStmt    *sql.Stmt
	selParentStmt  *sql.Stmt

	usageDelta map[[2]string]*traceUsageDelta
	smDelta    map[serviceMapKey]*serviceMapAgg
	errEvents  []extractedErrorEvent
}

func newTraceIngestTx(ctx context.Context, tx *sql.Tx) (*traceIngestTx, error) {
	selSummaryStmt, err := tx.PrepareContext(ctx, `SELECT id, request_id, service_id, service_name, environment_id, deployment_id, instance_id,
		root_span_name, root_kind, has_root, http_method, http_route, http_status, status,
		started_at_ns, ended_at_ns, duration_us, span_count, error_span_count,
		error_type, error_message, size_bytes
		FROM trace_summaries WHERE trace_id = ?`)
	if err != nil {
		return nil, err
	}
	insSummaryStmt, err := tx.PrepareContext(ctx, `INSERT INTO trace_summaries (
		trace_id, request_id, service_id, service_name, environment_id, deployment_id, instance_id,
		root_span_name, root_kind, has_root, http_method, http_route, http_status, status,
		started_at_ns, ended_at_ns, duration_us, span_count, error_span_count,
		error_type, error_message, size_bytes
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = selSummaryStmt.Close()
		return nil, err
	}
	insSpanStmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO trace_spans (
		trace_row_id, trace_id, span_id, parent_span_id,
		service_id, service_name, environment_id,
		name, kind, start_ns, duration_us, status, status_message,
		attrs_json, events_json, size_bytes
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = selSummaryStmt.Close()
		_ = insSummaryStmt.Close()
		return nil, err
	}
	return &traceIngestTx{
		tx:             tx,
		selSummaryStmt: selSummaryStmt,
		insSummaryStmt: insSummaryStmt,
		insSpanStmt:    insSpanStmt,
		usageDelta:     map[[2]string]*traceUsageDelta{},
		smDelta:        map[serviceMapKey]*serviceMapAgg{},
	}, nil
}

func (b *traceIngestTx) close() {
	if b.selSummaryStmt != nil {
		_ = b.selSummaryStmt.Close()
	}
	if b.insSummaryStmt != nil {
		_ = b.insSummaryStmt.Close()
	}
	if b.updSummaryStmt != nil {
		_ = b.updSummaryStmt.Close()
	}
	if b.insSpanStmt != nil {
		_ = b.insSpanStmt.Close()
	}
	if b.selParentStmt != nil {
		_ = b.selParentStmt.Close()
	}
}

func (b *traceIngestTx) addUsage(serviceID, envID string, deltaBytes, deltaCount int64) {
	if deltaBytes == 0 && deltaCount == 0 {
		return
	}
	k := [2]string{serviceID, envID}
	d := b.usageDelta[k]
	if d == nil {
		d = &traceUsageDelta{}
		b.usageDelta[k] = d
	}
	d.bytes += deltaBytes
	d.count += deltaCount
}

func (b *traceIngestTx) addServiceMapEdge(startNS int64, srcSvc, srcName, srcEnv, dstSvc, dstName, dstEnv, status string, durUS int64) {
	if srcSvc == "" || dstSvc == "" || srcSvc == dstSvc {
		return
	}
	bucketTS := (startNS / 1e9 / 3600) * 3600
	k := serviceMapKey{
		bucketTS: bucketTS,
		srcSvc:   srcSvc,
		srcEnv:   srcEnv,
		dstSvc:   dstSvc,
		dstEnv:   dstEnv,
	}
	a := b.smDelta[k]
	if a == nil {
		a = &serviceMapAgg{srcName: srcName, dstName: dstName}
		b.smDelta[k] = a
	} else {
		if srcName > a.srcName {
			a.srcName = srcName
		}
		if dstName > a.dstName {
			a.dstName = dstName
		}
	}
	a.calls++
	if status == "error" {
		a.errors++
	}
	a.durSumUS += durUS
}

func (b *traceIngestTx) lookupParentSpan(ctx context.Context, traceID, parentID string) (spanRef, bool, error) {
	if b.selParentStmt == nil {
		st, err := b.tx.PrepareContext(ctx, `SELECT service_id, service_name, environment_id FROM trace_spans WHERE trace_id = ? AND span_id = ?`)
		if err != nil {
			return spanRef{}, false, err
		}
		b.selParentStmt = st
	}
	var ref spanRef
	err := b.selParentStmt.QueryRowContext(ctx, traceID, parentID).Scan(&ref.serviceID, &ref.serviceName, &ref.envID)
	if errors.Is(err, sql.ErrNoRows) {
		return spanRef{}, false, nil
	}
	if err != nil {
		return spanRef{}, false, err
	}
	return ref, true, nil
}

// stitchedChildrenSQL finds the stored children of n spans of one trace by index seek, so its cost
// follows the batch and not the size of the trace.
func stitchedChildrenSQL(n int) string {
	return `SELECT parent_span_id, span_id, service_id, service_name, environment_id, start_ns, status, duration_us
		FROM trace_spans WHERE trace_row_id = ? AND parent_span_id IN (` + placeholders(n) + `)`
}

// recordStitchedChildEdges adds the edges from newly inserted spans to children that arrived in
// an earlier batch.
func (b *traceIngestTx) recordStitchedChildEdges(ctx context.Context, traceRowID int64, inserted []preparedSpan, newlyInserted map[string]bool) error {
	const batchMax = 500 // stays under SQLite's bind parameter limit
	for chunk := range slices.Chunk(inserted, batchMax) {
		parents := make(map[string]preparedSpan, len(chunk))
		args := make([]any, 0, len(chunk)+1)
		args = append(args, traceRowID)
		for _, sp := range chunk {
			parents[sp.spanID] = sp
			args = append(args, sp.spanID)
		}
		if err := b.addChildEdges(ctx, stitchedChildrenSQL(len(chunk)), args, parents, newlyInserted); err != nil {
			return err
		}
	}
	return nil
}

func (b *traceIngestTx) addChildEdges(ctx context.Context, query string, args []any, parents map[string]preparedSpan, newlyInserted map[string]bool) error {
	rows, err := b.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			parentID, spanID, svcID, svcName, envID, status string
			startNS, durUS                                  int64
		)
		if err := rows.Scan(&parentID, &spanID, &svcID, &svcName, &envID, &startNS, &status, &durUS); err != nil {
			return err
		}
		parent := parents[parentID]
		if newlyInserted[spanID] || svcID == parent.svcID {
			continue
		}
		b.addServiceMapEdge(startNS, parent.svcID, parent.svcName, parent.envID, svcID, svcName, envID, status, durUS)
	}
	return rows.Err()
}

func (b *traceIngestTx) flushAccumulators(ctx context.Context, h *orgHandle, now time.Time) (bool, error) {
	if len(b.errEvents) > 0 {
		if err := upsertExtractedErrorsBatch(ctx, b.tx, b.errEvents, now); err != nil {
			return false, err
		}
	}
	createdSM := false
	if len(b.smDelta) > 0 {
		if err := h.ensureServiceMapSchemaTx(ctx, b.tx); err != nil {
			return false, err
		}
		createdSM = true
		smStmt, err := b.tx.PrepareContext(ctx, `INSERT INTO service_map_1h (
			bucket_ts, source_service_id, source_service_name, source_environment_id,
			target_service_id, target_service_name, target_environment_id,
			calls, errors, duration_sum_us
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(bucket_ts, source_service_id, source_environment_id, target_service_id, target_environment_id) DO UPDATE SET
			source_service_name = MAX(service_map_1h.source_service_name, excluded.source_service_name),
			target_service_name = MAX(service_map_1h.target_service_name, excluded.target_service_name),
			calls = service_map_1h.calls + excluded.calls,
			errors = service_map_1h.errors + excluded.errors,
			duration_sum_us = service_map_1h.duration_sum_us + excluded.duration_sum_us`)
		if err != nil {
			return false, err
		}
		for k, a := range b.smDelta {
			if _, err := smStmt.ExecContext(ctx,
				k.bucketTS, k.srcSvc, a.srcName, k.srcEnv,
				k.dstSvc, a.dstName, k.dstEnv,
				a.calls, a.errors, a.durSumUS); err != nil {
				_ = smStmt.Close()
				return false, err
			}
		}
		_ = smStmt.Close()
	}
	if len(b.usageDelta) > 0 {
		uStmt, err := b.tx.PrepareContext(ctx, `INSERT INTO trace_usage(service_id, environment_id, bytes, trace_count)
			VALUES (?, ?, MAX(0, ?), MAX(0, ?))
			ON CONFLICT(service_id, environment_id) DO UPDATE SET
				bytes = MAX(0, bytes + ?),
				trace_count = MAX(0, trace_count + ?)`)
		if err != nil {
			return false, err
		}
		for k, d := range b.usageDelta {
			if _, err := uStmt.ExecContext(ctx, k[0], k[1], d.bytes, d.count, d.bytes, d.count); err != nil {
				_ = uStmt.Close()
				return false, err
			}
		}
		_ = uStmt.Close()
	}
	return createdSM, nil
}

func (h *orgHandle) ingestTraces(ctx context.Context, batchID string, bundles []otelwire.TraceBundle, preloadedMaps map[ingestSourceMapKey]*SourceMap, now time.Time) (int, error) {
	db, err := h.getTracesDB(ctx, true, now)
	if err != nil {
		return 0, err
	}
	if bundlesHaveErrorCandidates(bundles) {
		if err := h.ensureErrorSchema(ctx, db); err != nil {
			return 0, err
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if batchID != "" {
		var seen int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM acked_batches WHERE batch_id = ?`, batchID).Scan(&seen)
		if err == nil {
			return 0, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}

	batchTx, err := newTraceIngestTx(ctx, tx)
	if err != nil {
		return 0, err
	}
	defer batchTx.close()

	for _, tb := range bundles {
		if err := batchTx.upsertTraceBundle(ctx, h.orgID, tb, preloadedMaps, now); err != nil {
			return 0, err
		}
	}
	createdSM, err := batchTx.flushAccumulators(ctx, h, now)
	if err != nil {
		return 0, err
	}

	if batchID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO acked_batches(batch_id, acked_at) VALUES (?, ?)`, batchID, now.Unix()); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM acked_batches WHERE acked_at < ?`, now.Add(-ackRetention).Unix()); err != nil {
			return 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if createdSM {
		h.markServiceMapReady()
	}
	todaySec := utcDayStart(now)
	errDirty := map[int64]bool{}
	for _, tb := range bundles {
		if day := (tb.StartedAtNS / 1e9 / daySec) * daySec; day > 0 && day < todaySec {
			errDirty[day] = true
		}
	}
	if len(errDirty) > 0 {
		h.markWarmDirtyDays(nil, errDirty)
	}
	return len(bundles), nil
}

type existingSummary struct {
	id             int64
	requestID      string
	serviceID      string
	serviceName    string
	environmentID  string
	deploymentID   string
	instanceID     string
	rootSpanName   string
	rootKind       string
	hasRoot        bool
	httpMethod     string
	httpRoute      string
	httpStatus     int
	status         string
	startedAtNS    int64
	endedAtNS      int64
	durationUS     int64
	spanCount      int
	errorSpanCount int
	errorType      string
	errorMessage   string
	sizeBytes      int64
}

func prepareSpans(tb otelwire.TraceBundle, fallbackStartNS int64) ([]preparedSpan, int64, map[string]spanRef) {
	if len(tb.Spans) == 0 {
		return nil, 0, nil
	}
	out := make([]preparedSpan, 0, len(tb.Spans))
	refs := make(map[string]spanRef, len(tb.Spans))
	var totalBytes int64
	for _, sp := range tb.Spans {
		spanID := strings.ToLower(strings.TrimSpace(sp.SpanID))
		if spanID == "" {
			continue
		}
		if _, dup := refs[spanID]; dup {
			continue
		}
		if sp.StartUnixNS <= 0 {
			sp.StartUnixNS = fallbackStartNS
		}
		parentID := strings.ToLower(strings.TrimSpace(sp.ParentSpanID))
		svcID := sp.ServiceID
		if svcID == "" {
			svcID = tb.ServiceID
		}
		svcName := sp.ServiceName
		if svcName == "" {
			svcName = tb.ServiceName
		}
		envID := sp.EnvironmentID
		if envID == "" {
			envID = tb.EnvironmentID
		}
		st := normalizeStatus(sp.Status)
		stMsg := truncateString(sp.StatusMessage, maxMessageBytes)

		attrsJSON := "{}"
		if len(sp.Attributes) > 0 {
			if b, e := json.Marshal(sp.Attributes); e == nil {
				attrsJSON = string(b)
			}
		}
		eventsJSON := "[]"
		if len(sp.Events) > 0 {
			if b, e := json.Marshal(sp.Events); e == nil {
				eventsJSON = string(b)
			}
		}
		spanSize := int64(spanOverhead + len(sp.Name) + len(stMsg) + len(attrsJSON) + len(eventsJSON))
		totalBytes += spanSize
		refs[spanID] = spanRef{serviceID: svcID, serviceName: svcName, envID: envID}
		out = append(out, preparedSpan{
			wire:       sp,
			spanID:     spanID,
			parentID:   parentID,
			svcID:      svcID,
			svcName:    svcName,
			envID:      envID,
			startNS:    sp.StartUnixNS,
			durUS:      max(sp.DurationUS, 0),
			status:     st,
			statusMsg:  stMsg,
			attrsJSON:  attrsJSON,
			eventsJSON: eventsJSON,
			sizeBytes:  spanSize,
		})
	}
	return out, totalBytes, refs
}

func (b *traceIngestTx) upsertTraceBundle(ctx context.Context, orgID string, tb otelwire.TraceBundle, preloadedMaps map[ingestSourceMapKey]*SourceMap, now time.Time) error {
	status := normalizeStatus(tb.Status)
	errMsg := truncateString(tb.ErrorMessage, maxMessageBytes)
	errType := truncateString(tb.ErrorType, maxMessageBytes)

	incomingStart := tb.StartedAtNS
	incomingEnd := tb.StartedAtNS + max(tb.DurationUS, 0)*1000
	trueRoot := false
	spanErrCount := 0
	for _, sp := range tb.Spans {
		if sp.ParentSpanID == "" {
			trueRoot = true
		}
		if normalizeStatus(sp.Status) == "error" {
			spanErrCount++
			status = "error"
		}
		if sp.StartUnixNS > 0 {
			if sp.StartUnixNS < incomingStart {
				incomingStart = sp.StartUnixNS
			}
			if spEnd := sp.StartUnixNS + max(sp.DurationUS, 0)*1000; spEnd > incomingEnd {
				incomingEnd = spEnd
			}
		} else if spEnd := incomingStart + max(sp.DurationUS, 0)*1000; spEnd > incomingEnd {
			incomingEnd = spEnd
		}
	}
	hasRoot := trueRoot || (len(tb.Spans) == 0 && tb.RootSpanName != "")

	var ex existingSummary
	var hasRootInt int
	reqID := normalizeRequestID(tb.RequestID)
	err := b.selSummaryStmt.QueryRowContext(ctx, tb.TraceID).Scan(
		&ex.id, &ex.requestID, &ex.serviceID, &ex.serviceName, &ex.environmentID, &ex.deploymentID, &ex.instanceID,
		&ex.rootSpanName, &ex.rootKind, &hasRootInt, &ex.httpMethod, &ex.httpRoute, &ex.httpStatus, &ex.status,
		&ex.startedAtNS, &ex.endedAtNS, &ex.durationUS, &ex.spanCount, &ex.errorSpanCount,
		&ex.errorType, &ex.errorMessage, &ex.sizeBytes,
	)
	prepSpans, prepSpansBytes, localRefs := prepareSpans(tb, incomingStart)

	if errors.Is(err, sql.ErrNoRows) {
		spanCount := max(tb.SpanCount, len(tb.Spans))
		errSpanCount := max(tb.ErrorSpanCount, spanErrCount)
		durUS := max(tb.DurationUS, (incomingEnd-incomingStart)/1000)
		baseSize := int64(summaryOverhead + len(reqID) + len(tb.RootSpanName) + len(tb.HTTPRoute) + len(errType) + len(errMsg))
		totalBytes := baseSize + prepSpansBytes

		// Insert trace_summaries with final size_bytes up front, eliminating a second UPDATE.
		res, err := b.insSummaryStmt.ExecContext(ctx,
			tb.TraceID, reqID, tb.ServiceID, tb.ServiceName, tb.EnvironmentID, tb.DeploymentID, tb.InstanceID,
			tb.RootSpanName, tb.RootKind, b2i(hasRoot), tb.HTTPMethod, tb.HTTPRoute, tb.HTTPStatus, status,
			incomingStart, incomingEnd, durUS, spanCount, errSpanCount, errType, errMsg, totalBytes,
		)
		if err != nil {
			return err
		}
		rowID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		insertedWire, insertedPrep, _, insertedBytes, err := b.insertPreparedSpans(ctx, rowID, tb.TraceID, prepSpans)
		if err != nil {
			return err
		}
		if insertedBytes != prepSpansBytes {
			totalBytes = baseSize + insertedBytes
			if _, err := b.tx.ExecContext(ctx, `UPDATE trace_summaries SET size_bytes = ? WHERE id = ?`, totalBytes, rowID); err != nil {
				return err
			}
		}
		// Record intra-bundle cross-service edges directly from localRefs (zero DB queries).
		for _, sp := range insertedPrep {
			if sp.parentID == "" {
				continue
			}
			if pref, ok := localRefs[sp.parentID]; ok && pref.serviceID != sp.svcID {
				b.addServiceMapEdge(sp.startNS, pref.serviceID, pref.serviceName, pref.envID, sp.svcID, sp.svcName, sp.envID, sp.status, sp.durUS)
			}
		}
		b.collectErrorEvents(orgID, tb, insertedWire, true, preloadedMaps, now)
		b.addUsage(tb.ServiceID, tb.EnvironmentID, totalBytes, 1)
		return nil
	}
	if err != nil {
		return err
	}
	ex.hasRoot = hasRootInt != 0

	// Existing trace: cross-node trace stitching.
	insertedSpanList, insertedPrep, insertedErrors, insertedBytes, err := b.insertPreparedSpans(ctx, ex.id, tb.TraceID, prepSpans)
	if err != nil {
		return err
	}
	if len(insertedPrep) > 0 {
		newlyInserted := make(map[string]bool, len(insertedPrep))
		for _, sp := range insertedPrep {
			newlyInserted[sp.spanID] = true
		}
		for _, sp := range insertedPrep {
			if sp.parentID != "" {
				if pref, ok := localRefs[sp.parentID]; ok {
					if pref.serviceID != sp.svcID {
						b.addServiceMapEdge(sp.startNS, pref.serviceID, pref.serviceName, pref.envID, sp.svcID, sp.svcName, sp.envID, sp.status, sp.durUS)
					}
				} else if pref, ok, lerr := b.lookupParentSpan(ctx, tb.TraceID, sp.parentID); lerr != nil {
					return lerr
				} else if ok && pref.serviceID != sp.svcID {
					b.addServiceMapEdge(sp.startNS, pref.serviceID, pref.serviceName, pref.envID, sp.svcID, sp.svcName, sp.envID, sp.status, sp.durUS)
				}
			}
		}
		if err := b.recordStitchedChildEdges(ctx, ex.id, insertedPrep, newlyInserted); err != nil {
			return err
		}
	}
	if len(insertedSpanList) > 0 {
		b.collectErrorEvents(orgID, tb, insertedSpanList, false, preloadedMaps, now)
	}
	insertedSpans := len(insertedSpanList)

	var addedSpans, addedErrors int
	if len(tb.Spans) > 0 {
		if insertedSpans > 0 {
			folded := max(0, tb.SpanCount-len(tb.Spans))
			addedSpans = insertedSpans + folded
			addedErrors = max(insertedErrors, min(tb.ErrorSpanCount, addedSpans))
		}
	} else {
		addedSpans = tb.SpanCount
		addedErrors = tb.ErrorSpanCount
	}

	newStart := min(ex.startedAtNS, incomingStart)
	newEnd := max(ex.endedAtNS, incomingEnd)
	newDurUS := max((newEnd-newStart)/1000, max(ex.durationUS, tb.DurationUS))

	newStatus := ex.status
	if status == "error" || addedErrors > 0 || ex.errorSpanCount+addedErrors > 0 {
		newStatus = "error"
	} else if newStatus != "error" && newStatus == "unset" && status == "ok" {
		newStatus = "ok"
	}

	newErrType := ex.errorType
	if newErrType == "" && errType != "" {
		newErrType = errType
	}
	newErrMsg := ex.errorMessage
	if newErrMsg == "" && errMsg != "" {
		newErrMsg = errMsg
	}

	oldSvc, oldEnv := ex.serviceID, ex.environmentID
	newSvc, newSvcName, newEnv := ex.serviceID, ex.serviceName, ex.environmentID
	newDeploy, newInst := ex.deploymentID, ex.instanceID
	newRootName, newRootKind, newHasRoot := ex.rootSpanName, ex.rootKind, ex.hasRoot
	newMethod, newRoute, newHTTPStatus := ex.httpMethod, ex.httpRoute, ex.httpStatus

	// When the incoming bundle carries a true root span (parent_span_id == ""),
	// promote its root metadata so out-of-order cross-node arrivals still display
	// the true entry point.
	if trueRoot && !ex.hasRoot {
		newSvc = tb.ServiceID
		newSvcName = tb.ServiceName
		newEnv = tb.EnvironmentID
		if tb.DeploymentID != "" {
			newDeploy = tb.DeploymentID
		}
		if tb.InstanceID != "" {
			newInst = tb.InstanceID
		}
		if tb.RootSpanName != "" {
			newRootName = tb.RootSpanName
		}
		if tb.RootKind != "" {
			newRootKind = tb.RootKind
		}
		if tb.HTTPMethod != "" {
			newMethod = tb.HTTPMethod
		}
		if tb.HTTPRoute != "" {
			newRoute = tb.HTTPRoute
		}
		if tb.HTTPStatus > 0 {
			newHTTPStatus = tb.HTTPStatus
		}
		newHasRoot = true
	} else if newRootName == "" && tb.RootSpanName != "" {
		newRootName = tb.RootSpanName
	}
	if newRoute == "" && tb.HTTPRoute != "" {
		newRoute = tb.HTTPRoute
	}

	newRequestID := ex.requestID
	if newRequestID == "" && reqID != "" {
		newRequestID = reqID
	}
	newSize := ex.sizeBytes + insertedBytes
	if b.updSummaryStmt == nil {
		st, err := b.tx.PrepareContext(ctx, `UPDATE trace_summaries SET
			request_id = ?, service_id = ?, service_name = ?, environment_id = ?, deployment_id = ?, instance_id = ?,
			root_span_name = ?, root_kind = ?, has_root = ?, http_method = ?, http_route = ?, http_status = ?,
			status = ?, started_at_ns = ?, ended_at_ns = ?, duration_us = ?,
			span_count = span_count + ?, error_span_count = error_span_count + ?,
			error_type = ?, error_message = ?, size_bytes = ?
			WHERE id = ?`)
		if err != nil {
			return err
		}
		b.updSummaryStmt = st
	}
	if _, err := b.updSummaryStmt.ExecContext(ctx,
		newRequestID, newSvc, newSvcName, newEnv, newDeploy, newInst,
		newRootName, newRootKind, b2i(newHasRoot), newMethod, newRoute, newHTTPStatus,
		newStatus, newStart, newEnd, newDurUS,
		addedSpans, addedErrors, newErrType, newErrMsg, newSize, ex.id,
	); err != nil {
		return err
	}

	if newSvc != oldSvc || newEnv != oldEnv {
		b.addUsage(oldSvc, oldEnv, -ex.sizeBytes, -1)
		b.addUsage(newSvc, newEnv, newSize, 1)
		return nil
	}
	if insertedBytes > 0 {
		b.addUsage(newSvc, newEnv, insertedBytes, 0)
	}
	return nil
}

func (b *traceIngestTx) insertPreparedSpans(ctx context.Context, traceRowID int64, traceID string, prep []preparedSpan) (insertedWire []otelwire.SpanWire, insertedPrep []preparedSpan, errSpans int, bytesAdded int64, err error) {
	for _, sp := range prep {
		res, err := b.insSpanStmt.ExecContext(ctx,
			traceRowID, traceID, sp.spanID, sp.parentID,
			sp.svcID, sp.svcName, sp.envID,
			sp.wire.Name, sp.wire.Kind, sp.startNS, sp.durUS, sp.status, sp.statusMsg,
			sp.attrsJSON, sp.eventsJSON, sp.sizeBytes,
		)
		if err != nil {
			return insertedWire, insertedPrep, errSpans, bytesAdded, err
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			insertedWire = append(insertedWire, sp.wire)
			insertedPrep = append(insertedPrep, sp)
			bytesAdded += sp.sizeBytes
			if sp.status == "error" {
				errSpans++
			}
		}
	}
	return insertedWire, insertedPrep, errSpans, bytesAdded, nil
}

func (b *traceIngestTx) collectErrorEvents(orgID string, tb otelwire.TraceBundle, insertedSpans []otelwire.SpanWire, summaryInserted bool, preloadedMaps map[ingestSourceMapKey]*SourceMap, now time.Time) {
	events := extractErrorEvents(orgID, tb, insertedSpans, summaryInserted, now)
	if len(events) == 0 {
		return
	}
	for _, ev := range events {
		if len(preloadedMaps) > 0 && ev.stacktrace != "" && (ev.commitSHA != "" || ev.deploymentID != "") {
			if sym, n := SymbolicateStacktrace(ev.stacktrace, func(fp string) *SourceMap {
				return preloadedMaps[ingestSourceMapKey{
					serviceID:    ev.serviceID,
					commitSHA:    ev.commitSHA,
					deploymentID: ev.deploymentID,
					filePath:     fp,
				}]
			}); n > 0 {
				ev.stacktrace = truncateUTF8(sym, maxSampleStacktraceBytes)
			}
		}
		b.errEvents = append(b.errEvents, ev)
	}
}

func addTraceUsage(ctx context.Context, tx *sql.Tx, serviceID, envID string, deltaBytes, deltaCount int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO trace_usage(service_id, environment_id, bytes, trace_count)
		VALUES (?, ?, MAX(0, ?), MAX(0, ?))
		ON CONFLICT(service_id, environment_id) DO UPDATE SET
			bytes = MAX(0, bytes + ?),
			trace_count = MAX(0, trace_count + ?)`,
		serviceID, envID, deltaBytes, deltaCount, deltaBytes, deltaCount)
	return err
}

func normalizeOp(op string) string {
	op = strings.TrimSpace(op)
	if op == "" {
		return "__unknown__"
	}
	return truncateString(op, maxOpKeyBytes)
}

func normalizeStatus(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "error":
		return "error"
	case "ok":
		return "ok"
	default:
		return "unset"
	}
}

func truncateString(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	return strings.ToValidUTF8(s[:maxBytes], "")
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}
