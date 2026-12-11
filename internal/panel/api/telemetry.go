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

// ColdArchiveManager serves org-scoped cold Parquet partition listing, decrypted export, and
// single-day trace/request lookup (*coldarchive.Manager). Nil: 503.
type ColdArchiveManager interface {
	ListOrgPartitions(ctx context.Context, orgID, orgSlug, dataset string) ([]core.ColdArchivePartition, error)
	ExportPartitionToFile(ctx context.Context, orgID, orgSlug, dataset, dayUTC, partName string, decrypt bool) (filename, tmpPath string, size int64, cleanup func(), err error)
	LookupTrace(ctx context.Context, orgID, orgSlug, dayUTC, traceID, requestID string) ([]coldarchive.OTelTraceRow, error)
	LookupWAFRequest(ctx context.Context, orgID, orgSlug, dayUTC, requestID string) ([]coldarchive.WAFEventRow, error)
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
	writeJSON(w, http.StatusOK, v)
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
		"metrics_1h_days":      updated.Metrics1hDays,
		"metrics_warm_days":    updated.MetricsWarmDays,
		"otel_warm_days":       updated.OTelWarmDays,
		"waf_warm_days":        updated.WAFWarmDays,
		"warm_max_mb_per_org":  updated.WarmMaxMBPerOrg,
		"cold_archive_mode":    updated.ColdArchive.Mode,
		"cold_retention_days":  updated.ColdArchive.RetentionDays,
		"cold_encryption":      updated.ColdArchive.Encryption,
		"cold_overflow_policy": updated.ColdArchive.OverflowPolicy,
	})
	s.getPlatformTelemetry(w, r)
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
			s.writeError(w, r, invalid("dataset", "dataset must be otel-traces or waf-events"))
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
		s.writeError(w, r, invalid("dataset", "dataset must be otel-traces or waf-events"))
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
		if req.Dataset == core.ColdDatasetWAFEvents && strings.TrimSpace(req.RequestID) == "" {
			s.writeError(w, r, invalid("request_id", "request_id is required for waf-events lookup"))
			return
		}
		s.audit(r, orgStore, "org.telemetry.archive_lookup", "org:"+orgStore.OrgID(), map[string]any{
			"dataset": req.Dataset,
			"day_utc": req.DayUTC,
		})
		if req.Dataset == core.ColdDatasetOTelTraces {
			rows, err := s.d.ColdArchive.LookupTrace(r.Context(), orgStore.OrgID(), org.Slug, req.DayUTC, req.TraceID, req.RequestID)
			if err != nil {
				s.writeError(w, r, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"dataset": req.Dataset, "day_utc": req.DayUTC, "items": rows})
			return
		}
		rows, err := s.d.ColdArchive.LookupWAFRequest(r.Context(), orgStore.OrgID(), org.Slug, req.DayUTC, req.RequestID)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"dataset": req.Dataset, "day_utc": req.DayUTC, "items": rows})
		return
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
