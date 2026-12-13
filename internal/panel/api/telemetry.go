package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/coldarchive"
	"github.com/evumi/berth/internal/panel/duckquery"
	"github.com/evumi/berth/internal/panel/telemetry"
)

// TelemetryManager is the control-plane tiered telemetry storage & retention manager
// (*telemetry.Manager). Nil in minimal unit tests: handlers fall back to Store directly.
type TelemetryManager interface {
	Settings(ctx context.Context) (core.TelemetryPlatform, error)
	PutSettings(ctx context.Context, in telemetry.PlatformSettingsInput) (core.TelemetryPlatform, error)
	View(ctx context.Context) (*telemetry.PlatformView, error)
	TelemetryStore() *telemetry.Store
	IsMigrated() bool
	DeleteOrg(ctx context.Context, orgSlug string) error
	PurgeService(ctx context.Context, orgID, serviceID string) error
	PurgeProject(ctx context.Context, orgID, projectID string, serviceIDs []string) error
}

// ColdArchiveManager serves org-scoped cold Parquet partition listing, decrypted export,
// single-day trace/request lookup, and compaction (*coldarchive.Manager). Nil: 503.
type ColdArchiveManager interface {
	ListOrgPartitions(ctx context.Context, orgID, orgSlug, dataset string) ([]core.ColdArchivePartition, error)
	ExportPartitionToFile(ctx context.Context, orgID, orgSlug, dataset, dayUTC, partName string, decrypt bool) (filename, tmpPath string, size int64, cleanup func(), err error)
	LookupTrace(ctx context.Context, orgID, orgSlug, dayUTC, traceID, requestID string) ([]coldarchive.OTelTraceRow, error)
	LookupWAFRequest(ctx context.Context, orgID, orgSlug, dayUTC, requestID string) ([]coldarchive.WAFEventRow, error)
	LookupEdgeRequest(ctx context.Context, orgID, orgSlug, dayUTC, requestID string) ([]coldarchive.EdgeEventRow, error)
	CompactOrg(ctx context.Context, orgID, orgSlug string, force bool) (coldarchive.CompactionReport, error)
}

// DuckDBQuerier runs optional isolated read-only DuckDB analytical queries over an org's cold
// Parquet archive partitions (*duckquery.Manager). Nil: 503.
type DuckDBQuerier interface {
	Status() duckquery.BinaryStatus
	Install(ctx context.Context) (duckquery.BinaryStatus, error)
	Query(ctx context.Context, orgID, orgSlug string, req duckquery.QueryRequest) (*duckquery.QueryResult, error)
}

type platformTelemetryResponse struct {
	*telemetry.PlatformView
	DuckDB *duckquery.BinaryStatus `json:"duckdb,omitempty"`
}

func (s *server) telemetryAvailable(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.Telemetry == nil {
		s.writeError(w, r, unavailable("telemetry storage"))
		return false
	}
	return true
}

func (s *server) getPlatformTelemetry(w http.ResponseWriter, r *http.Request) {
	if !s.telemetryAvailable(w, r) {
		return
	}
	v, err := s.d.Telemetry.View(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	resp := platformTelemetryResponse{PlatformView: v}
	if s.d.DuckQuery != nil {
		st := s.d.DuckQuery.Status()
		resp.DuckDB = &st
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) putPlatformTelemetry(w http.ResponseWriter, r *http.Request) {
	if !s.telemetryAvailable(w, r) {
		return
	}
	var req telemetry.PlatformSettingsInput
	if err := decode(w, r, &req, 8192); err != nil {
		s.writeError(w, r, err)
		return
	}
	updated, err := s.d.Telemetry.PutSettings(r.Context(), req)
	if err != nil {
		if errors.Is(err, core.ErrInvalid) {
			msg := strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error())
			s.writeError(w, r, invalid("", msg))
			return
		}
		s.writeError(w, r, err)
		return
	}
	// Never audit secret credential values (Hard Rule 3).
	s.auditPlatform(r, "platform.telemetry.update", map[string]any{
		"edge_hot_days":        updated.EdgeHotDays,
		"edge_warm_days":       updated.EdgeWarmDays,
		"edge_hll_precision":   updated.EdgeHLLPrecision,
		"metrics_1h_days":      updated.Metrics1hDays,
		"metrics_warm_days":    updated.MetricsWarmDays,
		"otel_warm_days":       updated.OTelWarmDays,
		"waf_warm_days":        updated.WAFWarmDays,
		"warm_max_mb_per_org":  updated.WarmMaxMBPerOrg,
		"cold_archive_mode":    updated.ColdArchive.Mode,
		"cold_retention_days":  updated.ColdArchive.RetentionDays,
		"cold_encryption":      updated.ColdArchive.Encryption,
		"cold_overflow_policy": updated.ColdArchive.OverflowPolicy,
		"raw_ingest_enabled":   updated.RawIngest.Enabled,
		"compaction_enabled":   updated.RawIngest.CompactionEnabled,
		"duckdb_enabled":       updated.DuckDBQuery.Enabled,
	})
	s.getPlatformTelemetry(w, r)
}

func (s *server) installPlatformDuckDB(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.d.DuckQuery == nil {
		s.writeError(w, r, unavailable("DuckDB query plugin"))
		return
	}
	st, err := s.d.DuckQuery.Install(r.Context())
	if err != nil {
		if errors.Is(err, core.ErrInvalid) {
			msg := strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error())
			s.writeError(w, r, invalid("", msg))
			return
		}
		s.writeError(w, r, err)
		return
	}
	s.auditPlatform(r, "platform.telemetry.duckdb_install", map[string]any{
		"version":  st.Version,
		"source":   st.Source,
		"platform": st.Platform,
	})
	writeJSON(w, http.StatusOK, st)
}

func (s *server) listOrgTelemetryArchives(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.isProjectScoped(r) {
		s.writeError(w, r, forbidden("project-scoped tokens cannot access org-wide telemetry archives"))
		return
	}
	if s.d.ColdArchive == nil {
		writeJSON(w, http.StatusOK, map[string]any{"items": []core.ColdArchivePartition{}})
		return
	}
	os := s.org(r)
	org, err := os.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	dataset := strings.TrimSpace(r.URL.Query().Get("dataset"))
	if dataset != "" {
		if err := coldarchive.ValidateDataset(dataset); err != nil {
			s.writeError(w, r, invalid("dataset", "dataset must be otel-traces, waf-events, or edge-events"))
			return
		}
	}
	parts, err := s.d.ColdArchive.ListOrgPartitions(r.Context(), os.OrgID(), org.Slug, dataset)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": parts})
}

func (s *server) exportOrgTelemetryArchive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.isProjectScoped(r) {
		s.writeError(w, r, forbidden("project-scoped tokens cannot export org-wide telemetry archives"))
		return
	}
	if s.d.ColdArchive == nil {
		s.writeError(w, r, unavailable("cold telemetry archive"))
		return
	}
	if ok, wait := s.archiveExports.allow("user:"+s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", max(1, int(wait.Seconds()))))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many archive export requests"})
		return
	}
	select {
	case s.archiveSem <- struct{}{}:
		defer func() { <-s.archiveSem }()
	default:
		w.Header().Set("Retry-After", "5")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "archive export concurrency limit reached; try again shortly"})
		return
	}
	orgStore := s.org(r)
	org, err := orgStore.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req struct {
		Dataset   string `json:"dataset"`
		DayUTC    string `json:"day_utc"`
		Part      string `json:"part,omitempty"`
		TraceID   string `json:"trace_id,omitempty"`
		RequestID string `json:"request_id,omitempty"`
	}
	if err := decode(w, r, &req, 4096); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := coldarchive.ValidateDataset(req.Dataset); err != nil {
		s.writeError(w, r, invalid("dataset", "dataset must be otel-traces, waf-events, or edge-events"))
		return
	}
	if _, err := coldarchive.ValidateDayUTC(req.DayUTC); err != nil {
		s.writeError(w, r, invalid("day_utc", "day_utc must be YYYY-MM-DD"))
		return
	}
	if req.Part != "" {
		if err := coldarchive.ValidatePartName(req.Part); err != nil {
			s.writeError(w, r, invalid("part", "invalid archive part filename"))
			return
		}
	}

	// Single-day lookup mode when trace_id or request_id is supplied.
	if strings.TrimSpace(req.TraceID) != "" || strings.TrimSpace(req.RequestID) != "" {
		if (req.Dataset == core.ColdDatasetWAFEvents || req.Dataset == core.ColdDatasetEdgeEvents) && strings.TrimSpace(req.RequestID) == "" {
			s.writeError(w, r, invalid("request_id", "request_id is required for "+req.Dataset+" lookup"))
			return
		}
		s.audit(r, orgStore, "org.telemetry.archive_lookup", "org:"+orgStore.OrgID(), map[string]any{
			"dataset": req.Dataset,
			"day_utc": req.DayUTC,
		})
		switch req.Dataset {
		case core.ColdDatasetOTelTraces:
			rows, err := s.d.ColdArchive.LookupTrace(r.Context(), orgStore.OrgID(), org.Slug, req.DayUTC, req.TraceID, req.RequestID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"dataset": req.Dataset, "day_utc": req.DayUTC, "items": rows})
			return
		case core.ColdDatasetEdgeEvents:
			rows, err := s.d.ColdArchive.LookupEdgeRequest(r.Context(), orgStore.OrgID(), org.Slug, req.DayUTC, req.RequestID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"dataset": req.Dataset, "day_utc": req.DayUTC, "items": rows})
			return
		default:
			rows, err := s.d.ColdArchive.LookupWAFRequest(r.Context(), orgStore.OrgID(), org.Slug, req.DayUTC, req.RequestID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"dataset": req.Dataset, "day_utc": req.DayUTC, "items": rows})
			return
		}
	}

	// Full partition download mode: verify/decrypt into private temp file before committing
	// response headers, then stream via io.Copy so panel memory stays bounded.
	filename, tmpPath, size, cleanup, err := s.d.ColdArchive.ExportPartitionToFile(r.Context(), orgStore.OrgID(), org.Slug, req.Dataset, req.DayUTC, req.Part, true)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	defer cleanup()

	f, err := os.Open(tmpPath)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	defer f.Close()

	s.audit(r, orgStore, "org.telemetry.archive_export", "org:"+orgStore.OrgID(), map[string]any{
		"dataset": req.Dataset,
		"day_utc": req.DayUTC,
		"bytes":   size,
	})
	w.Header().Set("Content-Type", "application/vnd.apache.parquet")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func (s *server) queryOrgTelemetry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.isProjectScoped(r) {
		s.writeError(w, r, forbidden("project-scoped tokens cannot query org-wide telemetry archives"))
		return
	}
	if s.d.DuckQuery == nil {
		s.writeError(w, r, unavailable("DuckDB query plugin"))
		return
	}
	if ok, wait := s.duckQueries.allow("user:"+s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", max(1, int(wait.Seconds()))))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many DuckDB analytical queries"})
		return
	}
	orgStore := s.org(r)
	org, err := orgStore.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req duckquery.QueryRequest
	if err := decode(w, r, &req, 8192); err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.d.DuckQuery.Query(r.Context(), orgStore.OrgID(), org.Slug, req)
	if err != nil {
		if errors.Is(err, core.ErrInvalid) {
			msg := strings.TrimSuffix(err.Error(), ": "+core.ErrInvalid.Error())
			s.writeError(w, r, invalid("", msg))
			return
		}
		if errors.Is(err, core.ErrConflict) {
			msg := strings.TrimSuffix(err.Error(), ": "+core.ErrConflict.Error())
			s.writeError(w, r, conflict(msg))
			return
		}
		s.writeError(w, r, err)
		return
	}
	s.audit(r, orgStore, "org.telemetry.duckdb_query", "org:"+orgStore.OrgID(), map[string]any{
		"dataset":            res.Dataset,
		"mode":               res.Mode,
		"partitions_scanned": res.Partitions,
		"bytes_scanned":      res.BytesScanned,
		"execution_ms":       res.ExecutionMS,
	})
	writeJSON(w, http.StatusOK, res)
}

func (s *server) compactOrgTelemetry(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.isProjectScoped(r) {
		s.writeError(w, r, forbidden("project-scoped tokens cannot compact org-wide telemetry archives"))
		return
	}
	if s.d.ColdArchive == nil {
		s.writeError(w, r, unavailable("cold telemetry archive"))
		return
	}
	if ok, wait := s.archiveExports.allow("user:"+s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", max(1, int(wait.Seconds()))))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many archive compaction requests"})
		return
	}
	select {
	case s.archiveSem <- struct{}{}:
		defer func() { <-s.archiveSem }()
	default:
		w.Header().Set("Retry-After", "5")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "archive compaction concurrency limit reached; try again shortly"})
		return
	}
	orgStore := s.org(r)
	org, err := orgStore.Get(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	rep, err := s.d.ColdArchive.CompactOrg(r.Context(), orgStore.OrgID(), org.Slug, true)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.audit(r, orgStore, "org.telemetry.archive_compact", "org:"+orgStore.OrgID(), map[string]any{
		"groups_compacted":        rep.GroupsCompacted,
		"source_parts_merged":     rep.SourcePartsMerged,
		"compacted_parts_written": rep.CompactedPartsWritten,
		"rows_compacted":          rep.RowsCompacted,
	})
	writeJSON(w, http.StatusOK, rep)
}
