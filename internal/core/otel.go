package core

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
)

// OTel destination protocols, target types, signal names and service modes.
const (
	OTelProtocolHTTP     = "http"
	OTelProtocolGRPC     = "grpc"
	OTelSDKProtocolHTTP  = "http/protobuf"
	OTelSDKProtocolGRPC  = "grpc"
	OTelTargetExternal   = "external"
	OTelTargetService    = "service"
	OTelSignalTraces     = "traces"
	OTelSignalMetrics    = "metrics"
	OTelSignalLogs       = "logs"
	OTelModeAuto         = "auto"
	OTelModeOn           = "on"
	OTelModeOff          = "off"
	OTelDefaultRetainDay = 90
	OTelDefaultMaxMB     = 100
	OTelMaxStorageMB     = 102400 // 100 GB per organization
	OTelDefaultSlowMS    = 500
)

// OTelSignals lists all valid OTLP signal names in canonical order.
var OTelSignals = []string{OTelSignalTraces, OTelSignalMetrics, OTelSignalLogs}

// OTelPlatform is the platform-wide configuration of the optional berth-otel plugin.
type OTelPlatform struct {
	Enabled            bool `json:"enabled"`
	CPU                int  `json:"cpu_limit"`
	MemoryMB           int  `json:"memory_limit_mb"`
	RetentionDays      int  `json:"retention_days"`
	WarmRetentionDays  int  `json:"warm_retention_days,omitempty"`
	MaxStorageMBPerOrg int  `json:"max_storage_mb_per_org"`
	GRPCPort           int  `json:"grpc_port"`
}

// DefaultOTelPlatform returns the safe default settings (disabled, 1 CPU, 128 MiB, 90d hot / 365d warm / 100 MB per org).
func DefaultOTelPlatform() OTelPlatform {
	return OTelPlatform{
		Enabled:            false,
		CPU:                1,
		MemoryMB:           128,
		RetentionDays:      OTelDefaultRetainDay,
		WarmRetentionDays:  TelemetryDefaultWarmDays,
		MaxStorageMBPerOrg: OTelDefaultMaxMB,
		GRPCPort:           7303,
	}
}

// NormalizeOTelPlatform clamps or validates platform settings.
func NormalizeOTelPlatform(p OTelPlatform) (OTelPlatform, error) {
	if p.CPU == 0 {
		p.CPU = 1
	}
	if p.MemoryMB == 0 {
		p.MemoryMB = 128
	}
	if p.RetentionDays == 0 {
		p.RetentionDays = OTelDefaultRetainDay
	}
	if p.WarmRetentionDays == 0 {
		p.WarmRetentionDays = TelemetryDefaultWarmDays
	}
	if p.MaxStorageMBPerOrg == 0 {
		p.MaxStorageMBPerOrg = OTelDefaultMaxMB
	}
	if p.CPU < 1 || p.CPU > 16 {
		return p, fmt.Errorf("cpu_limit must be 1 to 16: %w", ErrInvalid)
	}
	if p.MemoryMB < 64 || p.MemoryMB > 4096 {
		return p, fmt.Errorf("memory_limit_mb must be 64 to 4096: %w", ErrInvalid)
	}
	if p.RetentionDays < 1 || p.RetentionDays > 90 {
		return p, fmt.Errorf("retention_days must be 1 to 90: %w", ErrInvalid)
	}
	if p.WarmRetentionDays < TelemetryMinWarmDays || p.WarmRetentionDays > TelemetryMaxRetentionDays {
		return p, fmt.Errorf("warm_retention_days must be %d to %d: %w", TelemetryMinWarmDays, TelemetryMaxRetentionDays, ErrInvalid)
	}
	if p.MaxStorageMBPerOrg < 32 || p.MaxStorageMBPerOrg > OTelMaxStorageMB {
		return p, fmt.Errorf("max_storage_mb_per_org must be 32 to %d: %w", OTelMaxStorageMB, ErrInvalid)
	}
	if p.GRPCPort < 0 || p.GRPCPort > 65535 {
		return p, fmt.Errorf("grpc_port must be 0 or 1..65535: %w", ErrInvalid)
	}
	return p, nil
}

// OTelPluginStatus is reported by each node agent in Heartbeat.otel_status_json.
type OTelPluginStatus struct {
	State          string                        `json:"state"`
	Version        string                        `json:"version"`
	Error          string                        `json:"error,omitempty"`
	RSSBytes       uint64                        `json:"rss_bytes"`
	Isolated       bool                          `json:"isolated"`
	GRPCPort       int                           `json:"grpc_port,omitempty"`
	EdgeTracing    bool                          `json:"edge_tracing,omitempty"`
	SpansIn        uint64                        `json:"spans_in"`
	MetricsIn      uint64                        `json:"metrics_in"`
	LogsIn         uint64                        `json:"logs_in"`
	Dropped        uint64                        `json:"dropped"`
	RateLimited    uint64                        `json:"rate_limited"`
	BatchesSent    uint64                        `json:"batches_sent"`
	BatchesFailed  uint64                        `json:"batches_failed"`
	Destinations   map[string]OTelDestNodeStats  `json:"destinations,omitempty"`
	Services       map[string]OTelSvcNodeStats   `json:"services,omitempty"` // key: serviceID + ":" + envID
}

// OTelDestNodeStats holds per-destination delivery counters from one node.
type OTelDestNodeStats struct {
	TracesSent     int64  `json:"traces_sent"`
	MetricsSent    int64  `json:"metrics_sent"`
	LogsSent       int64  `json:"logs_sent"`
	Dropped        int64  `json:"dropped"`
	Failed         int64  `json:"failed"`
	Queued         int    `json:"queued"`
	LastSuccessAt  int64  `json:"last_success_unix,omitempty"`
	LastErrorAt    int64  `json:"last_error_unix,omitempty"`
	LastErrorClass string `json:"last_error_class,omitempty"`
}

// OTelSvcNodeStats reports ingestion liveness per (service, environment) from one node.
type OTelSvcNodeStats struct {
	LastReceivedUnix int64  `json:"last_received_unix"`
	ReceivedLastMin  uint64 `json:"received_last_min"`
	RateLimited      uint64 `json:"rate_limited"`
}

// ServiceOTel configures OpenTelemetry ingestion and injection for one service.
type ServiceOTel struct {
	Mode               string   `json:"mode,omitempty"` // auto (default) | on | off
	ServiceName        string   `json:"service_name,omitempty"`
	Protocol           string   `json:"protocol,omitempty"` // http/protobuf (default) | grpc
	TracesSamplerRatio *float64 `json:"traces_sampler_ratio,omitempty"`
	SlowThresholdMS    int      `json:"slow_threshold_ms,omitempty"`
	StoreNormalRatio   *float64 `json:"store_normal_ratio,omitempty"`
	Signals               []string `json:"signals,omitempty"`
	IncludePreviews       bool     `json:"include_previews,omitempty"`
	EdgeTracing           bool     `json:"edge_tracing,omitempty"`
	// BrowserRUM enables the first-party edge OTLP/HTTP trace ingestion endpoint
	// (/_berth/otel/v1/traces) on this service's bound domains with strict Origin allowlist
	// checking and anonymous per-IP/per-host rate limiting.
	BrowserRUM            bool     `json:"browser_rum,omitempty"`
	BrowserAllowedOrigins []string `json:"browser_allowed_origins,omitempty"`
	// Optional moejs hook sources (require berth-moe plugin; fallback to static values on error).
	SamplingScript   string `json:"sampling_script,omitempty"`
	AlertScript      string `json:"alert_script,omitempty"`
	ErrorGroupScript string `json:"error_group_script,omitempty"`
}

// OTelRUMProfile carries the edge proxy's verified Browser RUM and/or Edge Tracing metadata
// for one tenant domain (encoded in EdgeHost.otel_rum_json).
type OTelRUMProfile struct {
	OrgID           string   `json:"org_id"`
	OrgSlug         string   `json:"org_slug,omitempty"`
	ProjectID       string   `json:"project_id"`
	ProjectSlug     string   `json:"project_slug,omitempty"`
	EnvironmentID   string   `json:"environment_id"`
	Environment     string   `json:"environment,omitempty"`
	EnvironmentKind string   `json:"environment_kind,omitempty"`
	ServiceID       string   `json:"service_id"`
	ServiceSlug     string   `json:"service_slug,omitempty"`
	ServiceName     string   `json:"service_name"`
	DeploymentID    string   `json:"deployment_id,omitempty"`
	BrowserRUM         bool     `json:"browser_rum,omitempty"`
	EdgeTracing        bool     `json:"edge_tracing,omitempty"`
	TracesSamplerRatio *float64 `json:"traces_sampler_ratio,omitempty"`
	AllowedOrigins     []string `json:"allowed_origins,omitempty"`
}

// NormalizeBrowserOrigin validates and normalizes an explicit browser Origin (no wildcards,
// no path/query/fragment, https:// or local dev http://localhost|127.0.0.1).
func NormalizeBrowserOrigin(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 256 {
		return "", fmt.Errorf("origin must be a non-empty URL of at most 256 characters: %w", ErrInvalid)
	}
	if strings.Contains(s, "*") {
		return "", fmt.Errorf("wildcard browser origins are not allowed: %w", ErrInvalid)
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Opaque != "" || u.User != nil {
		return "", fmt.Errorf("invalid browser origin %q: %w", raw, ErrInvalid)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.RawFragment != "" {
		return "", fmt.Errorf("browser origin %q must not include a path, query or fragment: %w", raw, ErrInvalid)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if host == "" {
		return "", fmt.Errorf("invalid browser origin host in %q: %w", raw, ErrInvalid)
	}
	switch scheme {
	case "https":
		if port == "443" {
			port = ""
		}
	case "http":
		if host != "localhost" && host != "127.0.0.1" {
			return "", fmt.Errorf("browser origin %q must use https (http is only allowed for localhost/127.0.0.1): %w", raw, ErrInvalid)
		}
		if port == "80" {
			port = ""
		}
	default:
		return "", fmt.Errorf("browser origin %q must use https: %w", raw, ErrInvalid)
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, nil
	}
	return scheme + "://" + host, nil
}

// NormalizeServiceOTel validates and canonicalizes s. Nil stays nil.
func NormalizeServiceOTel(s *ServiceOTel) (*ServiceOTel, error) {
	if s == nil {
		return nil, nil
	}
	out := *s
	out.Mode = strings.TrimSpace(strings.ToLower(out.Mode))
	if out.Mode == "" {
		out.Mode = OTelModeAuto
	}
	switch out.Mode {
	case OTelModeAuto, OTelModeOn, OTelModeOff:
	default:
		return nil, fmt.Errorf("otel.mode must be auto, on or off: %w", ErrInvalid)
	}
	out.ServiceName = strings.TrimSpace(out.ServiceName)
	if len(out.ServiceName) > 128 || strings.ContainsAny(out.ServiceName, ",=\r\n\t") || strings.ContainsFunc(out.ServiceName, unicode.IsControl) {
		return nil, fmt.Errorf("otel.service_name must be at most 128 printable characters without commas, '=' or control characters: %w", ErrInvalid)
	}
	out.Protocol = strings.TrimSpace(strings.ToLower(out.Protocol))
	if out.Protocol == "" {
		out.Protocol = OTelSDKProtocolHTTP
	}
	if out.Protocol != OTelSDKProtocolHTTP && out.Protocol != OTelSDKProtocolGRPC {
		return nil, fmt.Errorf("otel.protocol must be http/protobuf or grpc: %w", ErrInvalid)
	}
	if out.TracesSamplerRatio != nil {
		r := *out.TracesSamplerRatio
		if r < 0 || r > 1 {
			return nil, fmt.Errorf("otel.traces_sampler_ratio must be between 0 and 1: %w", ErrInvalid)
		}
		v := r
		out.TracesSamplerRatio = &v
	}
	if out.SlowThresholdMS < 0 || out.SlowThresholdMS > 60000 {
		return nil, fmt.Errorf("otel.slow_threshold_ms must be between 0 and 60000: %w", ErrInvalid)
	}
	if out.StoreNormalRatio != nil {
		r := *out.StoreNormalRatio
		if r < 0 || r > 1 {
			return nil, fmt.Errorf("otel.store_normal_ratio must be between 0 and 1: %w", ErrInvalid)
		}
		v := r
		out.StoreNormalRatio = &v
	}
	if len(out.Signals) > 0 {
		seen := map[string]bool{}
		var sigs []string
		for _, sig := range out.Signals {
			sig = strings.TrimSpace(strings.ToLower(sig))
			if !slices.Contains(OTelSignals, sig) {
				return nil, fmt.Errorf("otel.signals contains unknown signal %q: %w", sig, ErrInvalid)
			}
			if !seen[sig] {
				seen[sig] = true
				sigs = append(sigs, sig)
			}
		}
		out.Signals = sigs
	}
	if len(out.BrowserAllowedOrigins) > 16 {
		return nil, fmt.Errorf("otel.browser_allowed_origins supports at most 16 origins: %w", ErrInvalid)
	}
	if len(out.BrowserAllowedOrigins) > 0 {
		seen := map[string]bool{}
		var origins []string
		for _, raw := range out.BrowserAllowedOrigins {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			norm, err := NormalizeBrowserOrigin(raw)
			if err != nil {
				return nil, err
			}
			if !seen[norm] {
				seen[norm] = true
				origins = append(origins, norm)
			}
		}
		out.BrowserAllowedOrigins = origins
	}
	for name, src := range map[string]string{
		"sampling_script":    out.SamplingScript,
		"alert_script":       out.AlertScript,
		"error_group_script": out.ErrorGroupScript,
	} {
		if len(src) > 32<<10 {
			return nil, fmt.Errorf("otel.%s exceeds 32 KiB limit: %w", name, ErrInvalid)
		}
	}
	return &out, nil
}

// EffectiveSlowThresholdMS returns the configured threshold or default 500ms.
func (s *ServiceOTel) EffectiveSlowThresholdMS() int {
	if s != nil && s.SlowThresholdMS > 0 {
		return s.SlowThresholdMS
	}
	return OTelDefaultSlowMS
}

// EffectiveStoreNormalRatio returns the normal trace waterfall sample ratio (default 0.1).
func (s *ServiceOTel) EffectiveStoreNormalRatio() float64 {
	if s != nil && s.StoreNormalRatio != nil {
		return *s.StoreNormalRatio
	}
	return 0.1
}

// EffectiveTracesSamplerRatio returns the SDK head sampling ratio (default 0.1 for both
// production and previews; error and slow traces remain 100% retained by berth-otel).
func (s *ServiceOTel) EffectiveTracesSamplerRatio(kind EnvKind) float64 {
	if s != nil && s.TracesSamplerRatio != nil {
		return *s.TracesSamplerRatio
	}
	return 0.1
}

// OTelDestinationHeader is metadata for one custom header; values stay sealed.
type OTelDestinationHeader struct {
	Name  string `json:"name"`
	Last4 string `json:"last4"`
}

// OTelDestination exports an org's app-emitted OTLP signals to an external endpoint or an
// in-Berth target service of the same org.
type OTelDestination struct {
	ID               string                  `json:"id"`
	OrgID            string                  `json:"-"`
	Name             string                  `json:"name"`
	TargetType       string                  `json:"target_type"` // external | service
	Protocol         string                  `json:"protocol"`    // http | grpc
	Endpoint         string                  `json:"endpoint,omitempty"`
	TargetServiceID  string                  `json:"target_service_id,omitempty"`
	TargetPort       int                     `json:"target_port,omitempty"`
	Headers          []OTelDestinationHeader `json:"headers"`
	Signals          []string                `json:"signals"`
	ProjectIDs       []string                `json:"project_ids"`
	IncludePreviews  bool                    `json:"include_previews"`
	TraceURLTemplate string                  `json:"trace_url_template,omitempty"`
	Enabled          bool                    `json:"enabled"`
	CreatedBy        string                  `json:"created_by,omitempty"`
	CreatedAt        time.Time               `json:"created_at"`
	UpdatedAt        time.Time               `json:"updated_at"`
	LastSuccessAt    time.Time               `json:"-"`
	LastErrorAt      time.Time               `json:"-"`
	LastErrorClass   string                  `json:"-"`
}

// OTelDestinationStatus aggregates delivery metrics across nodes.
type OTelDestinationStatus struct {
	LastSuccessAt  time.Time `json:"last_success_at,omitzero"`
	LastErrorAt    time.Time `json:"last_error_at,omitzero"`
	LastErrorClass string    `json:"last_error_class"`
	TracesSent     int64     `json:"traces_sent"`
	MetricsSent    int64     `json:"metrics_sent"`
	LogsSent       int64     `json:"logs_sent"`
	Dropped        int64     `json:"dropped"`
	Failed         int64     `json:"failed"`
	Queued         int       `json:"queued"`
}

// OTelDestinationTestResult is the outcome of POST .../otel-destinations/{id}/test.
type OTelDestinationTestResult struct {
	OK         bool   `json:"ok"`
	ErrorClass string `json:"error_class,omitempty"`
	StatusCode int    `json:"status_code,omitempty"`
}

// ---------- Built-in Trace, RED Metrics & Service Map Views ----------

// OTelTraceSummary is one row in the Trace list (Axiom/Datadog style).
type OTelTraceSummary struct {
	ID             int64     `json:"id"`
	TraceID        string    `json:"trace_id"`
	RequestID      string    `json:"request_id,omitempty"`
	ServiceID      string    `json:"service_id"`
	ServiceName    string    `json:"service_name,omitempty"`
	EnvironmentID  string    `json:"environment_id"`
	DeploymentID   string    `json:"deployment_id,omitempty"`
	InstanceID     string    `json:"instance_id,omitempty"`
	RootSpanName   string    `json:"root_span_name"`
	RootKind       string    `json:"root_kind"`
	HTTPMethod     string    `json:"http_method,omitempty"`
	HTTPRoute      string    `json:"http_route,omitempty"`
	HTTPStatus     int       `json:"http_status,omitempty"`
	Status         string    `json:"status"` // ok | error | unset
	StartedAt      time.Time `json:"started_at"`
	DurationMS     float64   `json:"duration_ms"`
	SpanCount      int       `json:"span_count"`
	ErrorSpanCount int       `json:"error_span_count"`
	ErrorType      string    `json:"error_type,omitempty"`
	ErrorMessage   string    `json:"error_message,omitempty"`
	ErrorGroup     string    `json:"error_group,omitempty"`
}

// OTelSpanEvent is one event on a span (primarily exception events).
type OTelSpanEvent struct {
	Name       string            `json:"name"`
	TimeUnixNS int64             `json:"time_unix_ns"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// OTelSpan is one bar in the Span Waterfall.
type OTelSpan struct {
	TraceID       string            `json:"trace_id"`
	SpanID        string            `json:"span_id"`
	ParentSpanID  string            `json:"parent_span_id,omitempty"`
	ServiceID     string            `json:"service_id"`
	ServiceName   string            `json:"service_name"`
	EnvironmentID string            `json:"environment_id"`
	Name          string            `json:"name"`
	Kind          string            `json:"kind"`
	StartUnixNS   int64             `json:"start_unix_ns"`
	DurationMS    float64           `json:"duration_ms"`
	Status        string            `json:"status"`
	StatusMessage string            `json:"status_message,omitempty"`
	Attributes    map[string]string `json:"attributes,omitempty"`
	Events        []OTelSpanEvent   `json:"events,omitempty"`
}

// OTelTraceDetail is the full cross-service waterfall returned by GET /orgs/{org}/traces/{trace_id}.
type OTelTraceDetail struct {
	TraceID     string     `json:"trace_id"`
	RequestID   string     `json:"request_id,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	DurationMS  float64    `json:"duration_ms"`
	Status      string     `json:"status"`
	SpanCount   int        `json:"span_count"`
	ErrorCount  int        `json:"error_count"`
	Services    []string   `json:"services"`
	Spans       []OTelSpan `json:"spans"`
	ExternalURL string     `json:"external_url,omitempty"`
}

// OTelREDPoint is one time-bucket in the RED trend chart.
type OTelREDPoint struct {
	Bucket     time.Time `json:"bucket"`
	Requests   int64     `json:"requests"`
	Errors     int64     `json:"errors"`
	ErrorRate  float64   `json:"error_rate"`
	P50MS      float64   `json:"p50_ms"`
	P95MS      float64   `json:"p95_ms"`
	P99MS      float64   `json:"p99_ms"`
	AvgMS      float64   `json:"avg_ms"`
}

// OTelOperationStats is one row in the Datadog-style Top Operations table.
type OTelOperationStats struct {
	Operation   string  `json:"operation"`
	Requests    int64   `json:"requests"`
	Errors      int64   `json:"errors"`
	ErrorRate   float64 `json:"error_rate"`
	P50MS       float64 `json:"p50_ms"`
	P95MS       float64 `json:"p95_ms"`
	P99MS       float64 `json:"p99_ms"`
	AvgMS       float64 `json:"avg_ms"`
	TotalTimeMS float64 `json:"total_time_ms"`
	TimeShare   float64 `json:"time_share"`
}

// OTelREDSummary is returned by GET /orgs/{org}/services/{service}/otel/red.
type OTelREDSummary struct {
	From              time.Time            `json:"from"`
	To                time.Time            `json:"to"`
	ResolutionSeconds int                  `json:"resolution_seconds,omitempty"`
	TotalRequests     int64                `json:"total_requests"`
	TotalErrors       int64                `json:"total_errors"`
	ErrorRate         float64              `json:"error_rate"`
	P50MS             float64              `json:"p50_ms"`
	P95MS             float64              `json:"p95_ms"`
	P99MS             float64              `json:"p99_ms"`
	Series            []OTelREDPoint       `json:"series"`
	Operations        []OTelOperationStats `json:"operations"`
}

// OTelServiceOverview is one service row on the Project OTEL tab.
type OTelServiceOverview struct {
	ServiceID      string     `json:"service_id"`
	ServiceName    string     `json:"service_name"`
	ServiceSlug    string     `json:"service_slug"`
	Mode           string     `json:"mode"`
	Active         bool       `json:"active"`
	DataStatus     string     `json:"data_status"` // receiving | idle | never_received | rate_limited | plugin_offline | disabled
	LastReceivedAt *time.Time `json:"last_received_at,omitempty"`
	Requests1h     int64      `json:"requests_1h"`
	ErrorRate1h    float64    `json:"error_rate_1h"`
	P95MS1h        float64    `json:"p95_ms_1h"`
}

// OTelServiceMapEdge is one caller -> callee dependency derived from trace_spans (Phase 3).
type OTelServiceMapEdge struct {
	SourceServiceID   string  `json:"source_service_id"`
	SourceServiceName string  `json:"source_service_name"`
	TargetServiceID   string  `json:"target_service_id"`
	TargetServiceName string  `json:"target_service_name"`
	Calls             int64   `json:"calls"`
	Errors            int64   `json:"errors"`
	ErrorRate         float64 `json:"error_rate"`
	AvgMS             float64 `json:"avg_ms"`
}

// OTelOrgStorageUsage reports one org's isolated <DataDir>/otel/<org-slug>/ disk footprint.
type OTelOrgStorageUsage struct {
	OrgID             string     `json:"org_id"`
	OrgSlug           string     `json:"org_slug"`
	TracesBytes       int64      `json:"traces_bytes"`
	MetricsBytes      int64      `json:"metrics_bytes"`
	WarmBytes         int64      `json:"warm_bytes,omitempty"`
	TotalBytes        int64      `json:"total_bytes"`
	MaxBytes          int64      `json:"max_bytes"`
	RetentionDays     int        `json:"retention_days"`
	WarmRetentionDays int        `json:"warm_retention_days,omitempty"`
	TraceCount        int64      `json:"trace_count"`
	OldestTraceAt     *time.Time `json:"oldest_trace_at,omitempty"`
}

// ---------- Built-in Lightweight Error Tracking ----------

// Error tracking issue statuses.
const (
	ErrorStatusOpen      = "open"
	ErrorStatusResolved  = "resolved"
	ErrorStatusIgnored   = "ignored"
	ErrorStatusRegressed = "regressed"
)

// OTelErrorBucket is one 1-hour occurrence bucket for an error issue.
type OTelErrorBucket struct {
	Bucket time.Time `json:"bucket"`
	Count  int64     `json:"count"`
}

// OTelErrorAssignee identifies the organization member assigned to an error issue.
type OTelErrorAssignee struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// OTelErrorCounts summarizes issue counts by status for the active scope/filters.
type OTelErrorCounts struct {
	Open      int64 `json:"open"`
	Regressed int64 `json:"regressed"`
	Resolved  int64 `json:"resolved"`
	Ignored   int64 `json:"ignored"`
}

// OTelErrorIssue is one grouped exception issue returned by list endpoints.
type OTelErrorIssue struct {
	ID                     string             `json:"id"`
	OrgID                  string             `json:"org_id"`
	ProjectID              string             `json:"project_id"`
	ServiceID              string             `json:"service_id"`
	ServiceName            string             `json:"service_name,omitempty"`
	EnvironmentID          string             `json:"environment_id"`
	Fingerprint            string             `json:"fingerprint"`
	ErrorType              string             `json:"error_type"`
	Title                  string             `json:"title"`
	Culprit                string             `json:"culprit"`
	Status                 string             `json:"status"`
	AssignedTo             string             `json:"assigned_to"`
	Assignee               *OTelErrorAssignee `json:"assignee,omitempty"`
	ResolvedAt             *time.Time         `json:"resolved_at,omitempty"`
	ResolvedInDeploymentID string             `json:"resolved_in_deployment_id,omitempty"`
	RegressedAt            *time.Time         `json:"regressed_at,omitempty"`
	FirstSeenAt            time.Time          `json:"first_seen_at"`
	FirstDeploymentID      string             `json:"first_deployment_id,omitempty"`
	FirstCommitSHA         string             `json:"first_commit_sha,omitempty"`
	LastSeenAt             time.Time          `json:"last_seen_at"`
	LastDeploymentID       string             `json:"last_deployment_id,omitempty"`
	LastCommitSHA          string             `json:"last_commit_sha,omitempty"`
	TotalCount             int64              `json:"total_count"`
	SampleTraceID          string             `json:"sample_trace_id,omitempty"`
	SampleSpanID           string             `json:"sample_span_id,omitempty"`
	SampleRoute            string             `json:"sample_route,omitempty"`
	Buckets                []OTelErrorBucket  `json:"buckets"`
}

// OTelErrorIssueDetail is the full issue payload returned by GET /orgs/{org}/errors/{issue}.
type OTelErrorIssueDetail struct {
	OTelErrorIssue
	SampleMessage    string            `json:"sample_message"`
	SampleStacktrace string            `json:"sample_stacktrace"`
	SampleAttrs      map[string]string `json:"sample_attrs"`
	Buckets1h        []OTelErrorBucket `json:"buckets_1h"`
	Buckets1d        []OTelErrorBucket `json:"buckets_1d,omitempty"`
}

// OTelErrorIssueList is returned by project/service error listing endpoints.
type OTelErrorIssueList struct {
	Items  []OTelErrorIssue `json:"items"`
	Counts OTelErrorCounts  `json:"counts"`
	Next   string           `json:"next"`
}

// OTelSentryKey holds the Sentry-compatible ingestion credentials for one (service, environment).
// Official Sentry SDKs require a numeric project_id at the tail of the DSN path.
type OTelSentryKey struct {
	ProjectNum    int64     `json:"project_num"`
	OrgID         string    `json:"org_id"`
	ProjectID     string    `json:"project_id"`
	ServiceID     string    `json:"service_id"`
	EnvironmentID string    `json:"environment_id"`
	PublicKey     string    `json:"-"` // never serialized by default; exposed only in OTelSentryDSNView
	CreatedBy     string    `json:"created_by,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// OTelSentryDSNView is returned by the Sentry DSN management endpoints.
type OTelSentryDSNView struct {
	Enabled       bool       `json:"enabled"`
	ProjectNum    int64      `json:"project_num,omitempty"`
	DSN           string     `json:"dsn,omitempty"`
	DSNMasked     string     `json:"dsn_masked,omitempty"`
	KeyLast4      string     `json:"key_last4,omitempty"`
	IngestURL     string     `json:"ingest_url,omitempty"`
	EnvironmentID string     `json:"environment_id,omitempty"`
	CreatedAt     *time.Time `json:"created_at,omitempty"`
}

// OTelSourceMapMeta describes one uploaded Source Map v3 artifact stored in per-org otelstore.
type OTelSourceMapMeta struct {
	ID           string    `json:"id"`
	ServiceID    string    `json:"service_id"`
	Release      string    `json:"release"`
	DeploymentID string    `json:"deployment_id,omitempty"`
	FilePath     string    `json:"file_path"`
	SizeBytes    int64     `json:"size_bytes"`
	UploadedBy   string    `json:"uploaded_by,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}
