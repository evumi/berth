package otelstore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// ArchivedTraceRow is one flattened OTel trace record (summary + spans JSON)
// exported to daily cold Parquet archives before hot pruning.
type ArchivedTraceRow struct {
	OrgID          string `parquet:"org_id" json:"-"`
	TraceID        string `parquet:"trace_id" json:"trace_id"`
	RequestID      string `parquet:"request_id" json:"request_id,omitempty"`
	ServiceID      string `parquet:"service_id" json:"service_id"`
	ServiceName    string `parquet:"service_name" json:"service_name,omitempty"`
	EnvironmentID  string `parquet:"environment_id" json:"environment_id"`
	DeploymentID   string `parquet:"deployment_id" json:"deployment_id,omitempty"`
	InstanceID     string `parquet:"instance_id" json:"instance_id,omitempty"`
	RootSpanName   string `parquet:"root_span_name" json:"root_span_name"`
	RootKind       string `parquet:"root_kind" json:"root_kind,omitempty"`
	HTTPMethod     string `parquet:"http_method" json:"http_method,omitempty"`
	HTTPRoute      string `parquet:"http_route" json:"http_route,omitempty"`
	HTTPStatus     int32  `parquet:"http_status" json:"http_status,omitempty"`
	Status         string `parquet:"status" json:"status"`
	StartedAtNS    int64  `parquet:"started_at_ns" json:"started_at_ns"`
	EndedAtNS      int64  `parquet:"ended_at_ns" json:"ended_at_ns"`
	DurationUS     int64  `parquet:"duration_us" json:"duration_us"`
	SpanCount      int32  `parquet:"span_count" json:"span_count"`
	ErrorSpanCount int32  `parquet:"error_span_count" json:"error_span_count"`
	ErrorType      string `parquet:"error_type" json:"error_type,omitempty"`
	ErrorMessage   string `parquet:"error_message" json:"error_message,omitempty"`
	SpansJSON      string `parquet:"spans_json" json:"spans_json,omitempty"`
}

type archivedSpan struct {
	SpanID        string          `json:"span_id"`
	ParentSpanID  string          `json:"parent_span_id,omitempty"`
	ServiceID     string          `json:"service_id"`
	ServiceName   string          `json:"service_name,omitempty"`
	EnvironmentID string          `json:"environment_id"`
	Name          string          `json:"name"`
	Kind          string          `json:"kind,omitempty"`
	StartNS       int64           `json:"start_ns"`
	DurationUS    int64           `json:"duration_us"`
	Status        string          `json:"status"`
	StatusMessage string          `json:"status_message,omitempty"`
	Attrs         json.RawMessage `json:"attrs,omitempty"`
	Events        json.RawMessage `json:"events,omitempty"`
}

// TraceDaysBefore returns sorted UTC day-start seconds present in hot traces.db
// within [minDaySec, beforeDaySec).
func (s *Store) TraceDaysBefore(ctx context.Context, orgID, orgSlug string, minDaySec, beforeDaySec int64) ([]int64, error) {
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil || h == nil {
		return nil, err
	}
	defer release()

	h.writeMu.RLock()
	defer h.writeMu.RUnlock()

	tdb, err := h.getTracesReadDB(ctx, s.now())
	if err != nil || tdb == nil {
		return nil, err
	}
	rows, err := tdb.QueryContext(ctx, `SELECT DISTINCT (started_at_ns / 86400000000000) * 86400
		FROM trace_summaries
		WHERE started_at_ns >= ? AND started_at_ns < ?
		ORDER BY 1 ASC`, minDaySec*1e9, beforeDaySec*1e9)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var days []int64
	for rows.Next() {
		var d int64
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		days = append(days, d)
	}
	return days, rows.Err()
}

// ExportTracesInRange streams hot traces with started_at_ns in [fromSec*1e9, toSec*1e9)
// in bounded chunks of 256 traces so cold archival keeps memory low. Each chunk is read from
// the query_only reader pool under a brief writeMu.RLock() which is released BEFORE JSON
// marshaling and invoking fn, so Parquet/Zstd/encryption I/O never stalls trace ingestion.
func (s *Store) ExportTracesInRange(ctx context.Context, orgID, orgSlug string, fromSec, toSec int64, fn func(ArchivedTraceRow) error) error {
	h, release, err := s.acquireFor(ctx, orgID, orgSlug, false, dbTraces)
	if err != nil || h == nil {
		return err
	}
	defer release()

	const batchSize = 256
	type pending struct {
		rowID int64
		row   ArchivedTraceRow
		spans []archivedSpan
	}
	var lastID int64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		batch, err := func() ([]pending, error) {
			h.writeMu.RLock()
			defer h.writeMu.RUnlock()

			tdb, err := h.getTracesReadDB(ctx, s.now())
			if err != nil || tdb == nil {
				return nil, err
			}
			rows, err := tdb.QueryContext(ctx, `SELECT
					id, trace_id, request_id, service_id, service_name, environment_id,
					deployment_id, instance_id, root_span_name, root_kind,
					http_method, http_route, http_status, status,
					started_at_ns, ended_at_ns, duration_us, span_count, error_span_count,
					error_type, error_message
				FROM trace_summaries
				WHERE started_at_ns >= ? AND started_at_ns < ? AND id > ?
				ORDER BY id ASC
				LIMIT ?`, fromSec*1e9, toSec*1e9, lastID, batchSize)
			if err != nil {
				return nil, err
			}
			out := make([]pending, 0, batchSize)
			for rows.Next() {
				var p pending
				p.row.OrgID = orgID
				if err := rows.Scan(
					&p.rowID, &p.row.TraceID, &p.row.RequestID, &p.row.ServiceID, &p.row.ServiceName, &p.row.EnvironmentID,
					&p.row.DeploymentID, &p.row.InstanceID, &p.row.RootSpanName, &p.row.RootKind,
					&p.row.HTTPMethod, &p.row.HTTPRoute, &p.row.HTTPStatus, &p.row.Status,
					&p.row.StartedAtNS, &p.row.EndedAtNS, &p.row.DurationUS, &p.row.SpanCount, &p.row.ErrorSpanCount,
					&p.row.ErrorType, &p.row.ErrorMessage,
				); err != nil {
					_ = rows.Close()
					return nil, err
				}
				lastID = p.rowID
				out = append(out, p)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, err
			}
			_ = rows.Close()
			if len(out) == 0 {
				return nil, nil
			}

			// Load child spans for this batch in a single parameterized query.
			ph := make([]string, len(out))
			args := make([]any, len(out))
			idxByRow := make(map[int64]int, len(out))
			for i, p := range out {
				ph[i] = "?"
				args[i] = p.rowID
				idxByRow[p.rowID] = i
			}
			sRows, err := tdb.QueryContext(ctx, fmt.Sprintf(`SELECT
					trace_row_id, span_id, parent_span_id, service_id, service_name, environment_id,
					name, kind, start_ns, duration_us, status, status_message, attrs_json, events_json
				FROM trace_spans
				WHERE trace_row_id IN (%s)
				ORDER BY trace_row_id ASC, start_ns ASC`, strings.Join(ph, ",")), args...)
			if err != nil {
				return nil, err
			}
			for sRows.Next() {
				var rowID int64
				var sp archivedSpan
				var attrsStr, eventsStr string
				if err := sRows.Scan(
					&rowID, &sp.SpanID, &sp.ParentSpanID, &sp.ServiceID, &sp.ServiceName, &sp.EnvironmentID,
					&sp.Name, &sp.Kind, &sp.StartNS, &sp.DurationUS, &sp.Status, &sp.StatusMessage,
					&attrsStr, &eventsStr,
				); err != nil {
					_ = sRows.Close()
					return nil, err
				}
				if attrsStr != "" && attrsStr != "{}" {
					sp.Attrs = json.RawMessage(attrsStr)
				}
				if eventsStr != "" && eventsStr != "[]" {
					sp.Events = json.RawMessage(eventsStr)
				}
				if idx, ok := idxByRow[rowID]; ok {
					out[idx].spans = append(out[idx].spans, sp)
				}
			}
			if err := sRows.Err(); err != nil {
				_ = sRows.Close()
				return nil, err
			}
			_ = sRows.Close()
			return out, nil
		}()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}

		for i := range batch {
			if len(batch[i].spans) > 0 {
				if raw, err := json.Marshal(batch[i].spans); err == nil {
					batch[i].row.SpansJSON = string(raw)
				}
			} else {
				batch[i].row.SpansJSON = "[]"
			}
			if err := fn(batch[i].row); err != nil {
				return err
			}
		}
		if len(batch) < batchSize {
			return nil
		}
	}
}
