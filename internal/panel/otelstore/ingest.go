package otelstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/evumi/berth/internal/otelwire"
)

const (
	clockSkewFuture  = 5 * time.Minute
	ackRetention     = time.Hour
	maxMessageBytes  = 256
	maxOpKeyBytes    = 256
	summaryOverhead  = 256
	spanOverhead     = 192
	redRowOverhead   = 128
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

	h, release, err := s.acquire(ctx, orgID, orgSlug, true)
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

func (h *orgHandle) ingestRED(ctx context.Context, batchID string, buckets []otelwire.REDBucket, now time.Time) (int, error) {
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

	usageDelta := map[[2]string]int64{}
	todaySec := utcDayStart(now)
	dirtyDays := map[int64]bool{}
	for _, b := range buckets {
		op := normalizeOp(b.Operation)
		bucket1m := (b.BucketUnix / 60) * 60
		bucket1h := (b.BucketUnix / 3600) * 3600
		bucketDay := (b.BucketUnix / daySec) * daySec
		if bucketDay < todaySec {
			dirtyDays[bucketDay] = true
		}

		added1m, err := upsertRED(ctx, tx, "service_red_1m", b.ServiceID, b.EnvironmentID, bucket1m, op, b)
		if err != nil {
			return 0, err
		}
		added1h, err := upsertRED(ctx, tx, "service_red_1h", b.ServiceID, b.EnvironmentID, bucket1h, op, b)
		if err != nil {
			return 0, err
		}
		if added1m+added1h > 0 {
			usageDelta[[2]string{b.ServiceID, b.EnvironmentID}] += added1m + added1h
		}
	}

	for key, bytesAdded := range usageDelta {
		if _, err := tx.ExecContext(ctx, `INSERT INTO metric_usage(service_id, environment_id, bytes) VALUES (?, ?, ?)
			ON CONFLICT(service_id, environment_id) DO UPDATE SET bytes = bytes + excluded.bytes`,
			key[0], key[1], bytesAdded); err != nil {
			return 0, err
		}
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

func upsertRED(ctx context.Context, tx *sql.Tx, table, serviceID, envID string, bucketTS int64, op string, b otelwire.REDBucket) (int64, error) {
	// Fast path: check if this exact operation key already exists in the bucket.
	var existingBlob []byte
	err := tx.QueryRowContext(ctx, `SELECT hist_blob FROM `+table+`
		WHERE service_id = ? AND environment_id = ? AND bucket_ts = ? AND operation_key = ?`,
		serviceID, envID, bucketTS, op).Scan(&existingBlob)
	if err == nil {
		merged := otelwire.MergeHist(otelwire.DecodeHist(existingBlob), b.Hist)
		newBlob := otelwire.EncodeHist(merged)
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+`
			SET requests = requests + ?, errors = errors + ?,
			    duration_sum_us = duration_sum_us + ?,
			    duration_max_us = MAX(duration_max_us, ?),
			    hist_blob = ?
			WHERE service_id = ? AND environment_id = ? AND bucket_ts = ? AND operation_key = ?`,
			b.Requests, b.Errors, b.DurationSumUS, b.DurationMaxUS, newBlob,
			serviceID, envID, bucketTS, op); err != nil {
			return 0, err
		}
		return max(int64(len(newBlob)-len(existingBlob)), 0), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}

	// Enforce per-(service, env, bucket) unique operation cap to prevent cardinality blowup.
	if op != OverflowOperation {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+`
			WHERE service_id = ? AND environment_id = ? AND bucket_ts = ?`,
			serviceID, envID, bucketTS).Scan(&count); err != nil {
			return 0, err
		}
		if count >= MaxOpsPerBucket {
			return upsertRED(ctx, tx, table, serviceID, envID, bucketTS, OverflowOperation, b)
		}
	}

	histBlob := otelwire.EncodeHist(otelwire.MergeHist(nil, b.Hist))
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+table+`
		(service_id, environment_id, bucket_ts, operation_key, requests, errors, duration_sum_us, duration_max_us, hist_blob)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		serviceID, envID, bucketTS, op, b.Requests, b.Errors, b.DurationSumUS, b.DurationMaxUS, histBlob); err != nil {
		return 0, err
	}
	return int64(redRowOverhead + len(op) + len(histBlob)), nil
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

	for _, tb := range bundles {
		if err := upsertTraceBundle(ctx, tx, h.orgID, tb, preloadedMaps, now); err != nil {
			return 0, err
		}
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

func upsertTraceBundle(ctx context.Context, tx *sql.Tx, orgID string, tb otelwire.TraceBundle, preloadedMaps map[ingestSourceMapKey]*SourceMap, now time.Time) error {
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
	err := tx.QueryRowContext(ctx, `SELECT id, request_id, service_id, service_name, environment_id, deployment_id, instance_id,
		root_span_name, root_kind, has_root, http_method, http_route, http_status, status,
		started_at_ns, ended_at_ns, duration_us, span_count, error_span_count,
		error_type, error_message, size_bytes
		FROM trace_summaries WHERE trace_id = ?`, tb.TraceID).Scan(
		&ex.id, &ex.requestID, &ex.serviceID, &ex.serviceName, &ex.environmentID, &ex.deploymentID, &ex.instanceID,
		&ex.rootSpanName, &ex.rootKind, &hasRootInt, &ex.httpMethod, &ex.httpRoute, &ex.httpStatus, &ex.status,
		&ex.startedAtNS, &ex.endedAtNS, &ex.durationUS, &ex.spanCount, &ex.errorSpanCount,
		&ex.errorType, &ex.errorMessage, &ex.sizeBytes,
	)
	if errors.Is(err, sql.ErrNoRows) {
		spanCount := max(tb.SpanCount, len(tb.Spans))
		errSpanCount := max(tb.ErrorSpanCount, spanErrCount)
		durUS := max(tb.DurationUS, (incomingEnd-incomingStart)/1000)
		baseSize := int64(summaryOverhead + len(reqID) + len(tb.RootSpanName) + len(tb.HTTPRoute) + len(errType) + len(errMsg))

		res, err := tx.ExecContext(ctx, `INSERT INTO trace_summaries (
			trace_id, request_id, service_id, service_name, environment_id, deployment_id, instance_id,
			root_span_name, root_kind, has_root, http_method, http_route, http_status, status,
			started_at_ns, ended_at_ns, duration_us, span_count, error_span_count,
			error_type, error_message, size_bytes
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			tb.TraceID, reqID, tb.ServiceID, tb.ServiceName, tb.EnvironmentID, tb.DeploymentID, tb.InstanceID,
			tb.RootSpanName, tb.RootKind, b2i(hasRoot), tb.HTTPMethod, tb.HTTPRoute, tb.HTTPStatus, status,
			incomingStart, incomingEnd, durUS, spanCount, errSpanCount, errType, errMsg, baseSize,
		)
		if err != nil {
			return err
		}
		rowID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		insertedSpans, _, spansBytes, err := insertSpans(ctx, tx, rowID, tb, incomingStart)
		if err != nil {
			return err
		}
		if err := upsertErrorEventsForTrace(ctx, tx, orgID, tb, insertedSpans, true, preloadedMaps, now); err != nil {
			return err
		}
		totalBytes := baseSize + spansBytes
		if spansBytes > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE trace_summaries SET size_bytes = ? WHERE id = ?`, totalBytes, rowID); err != nil {
				return err
			}
		}
		return addTraceUsage(ctx, tx, tb.ServiceID, tb.EnvironmentID, totalBytes, 1)
	}
	if err != nil {
		return err
	}
	ex.hasRoot = hasRootInt != 0

	// Existing trace: cross-node trace stitching.
	insertedSpanList, insertedErrors, insertedBytes, err := insertSpans(ctx, tx, ex.id, tb, incomingStart)
	if err != nil {
		return err
	}
	if len(insertedSpanList) > 0 {
		if err := upsertErrorEventsForTrace(ctx, tx, orgID, tb, insertedSpanList, false, preloadedMaps, now); err != nil {
			return err
		}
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
	if _, err := tx.ExecContext(ctx, `UPDATE trace_summaries SET
		request_id = ?, service_id = ?, service_name = ?, environment_id = ?, deployment_id = ?, instance_id = ?,
		root_span_name = ?, root_kind = ?, has_root = ?, http_method = ?, http_route = ?, http_status = ?,
		status = ?, started_at_ns = ?, ended_at_ns = ?, duration_us = ?,
		span_count = span_count + ?, error_span_count = error_span_count + ?,
		error_type = ?, error_message = ?, size_bytes = ?
		WHERE id = ?`,
		newRequestID, newSvc, newSvcName, newEnv, newDeploy, newInst,
		newRootName, newRootKind, b2i(newHasRoot), newMethod, newRoute, newHTTPStatus,
		newStatus, newStart, newEnd, newDurUS,
		addedSpans, addedErrors, newErrType, newErrMsg, newSize, ex.id,
	); err != nil {
		return err
	}

	if newSvc != oldSvc || newEnv != oldEnv {
		if err := addTraceUsage(ctx, tx, oldSvc, oldEnv, -ex.sizeBytes, -1); err != nil {
			return err
		}
		return addTraceUsage(ctx, tx, newSvc, newEnv, newSize, 1)
	}
	if insertedBytes > 0 {
		return addTraceUsage(ctx, tx, newSvc, newEnv, insertedBytes, 0)
	}
	return nil
}

func insertSpans(ctx context.Context, tx *sql.Tx, traceRowID int64, tb otelwire.TraceBundle, fallbackStartNS int64) (inserted []otelwire.SpanWire, errSpans int, bytesAdded int64, err error) {
	for _, sp := range tb.Spans {
		spanID := strings.ToLower(strings.TrimSpace(sp.SpanID))
		if spanID == "" {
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

		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO trace_spans (
			trace_row_id, trace_id, span_id, parent_span_id,
			service_id, service_name, environment_id,
			name, kind, start_ns, duration_us, status, status_message,
			attrs_json, events_json, size_bytes
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			traceRowID, tb.TraceID, spanID, parentID,
			svcID, svcName, envID,
			sp.Name, sp.Kind, sp.StartUnixNS, max(sp.DurationUS, 0), st, stMsg,
			attrsJSON, eventsJSON, spanSize,
		)
		if err != nil {
			return inserted, errSpans, bytesAdded, err
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			inserted = append(inserted, sp)
			bytesAdded += spanSize
			if st == "error" {
				errSpans++
			}
		}
	}
	return inserted, errSpans, bytesAdded, nil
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
