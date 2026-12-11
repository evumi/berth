package api

import (
	"context"
	"net/http"

	"github.com/evumi/berth/internal/core"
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
