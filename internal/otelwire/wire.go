// Package otelwire defines the small, OTLP-free wire contract shared between
// berth-agent, the isolated berth-otel plugin process, and berth-panel.
// Keeping this package free of go.opentelemetry.io/proto/otlp ensures berth-agent
// links zero OTLP dependencies while still authenticating, rate-limiting and
// relaying telemetry and egress batches.
package otelwire

import "github.com/evumi/berth/internal/core"

// Internal HTTP headers passed from berth-agent to berth-otel over the private
// Unix domain socket (--listen-fd 3). Untrusted client headers with these names
// are stripped by the agent before forwarding.
const (
	HeaderOrgID        = "X-Berth-Org"
	HeaderOrgSlug      = "X-Berth-Org-Slug"
	HeaderProjectID    = "X-Berth-Project"
	HeaderProjectSlug  = "X-Berth-Project-Slug"
	HeaderEnvID        = "X-Berth-Env"
	HeaderEnvName      = "X-Berth-Env-Name"
	HeaderEnvKind      = "X-Berth-Env-Kind"
	HeaderServiceID    = "X-Berth-Service"
	HeaderServiceSlug  = "X-Berth-Service-Slug"
	HeaderServiceName  = "X-Berth-Service-Name"
	HeaderDeploymentID = "X-Berth-Deployment"
	HeaderInstanceID   = "X-Berth-Instance"
	HeaderVersion      = "X-Berth-Version"
	HeaderNodeID       = "X-Berth-Node"
	HeaderEdgeRouter   = "X-Berth-Edge-Router"
	HeaderRequestID    = "X-Berth-Request-Id"
	HeaderBerthID      = "X-Berth-Id"

	// Outbound egress relay headers (berth-otel -> berth-agent over --egress-fd 4).
	HeaderDestID   = "X-Berth-Dest-ID"
	HeaderSignal   = "X-Berth-Signal"
	HeaderEncoding = "X-Berth-Encoding"

	EncodingProtobufGzip = "protobuf-gzip"
	EncodingGRPCFrame    = "grpc-frame"
)

// PluginConfig is pushed from berth-agent to berth-otel over POST /config on otel.sock.
// Destination credentials NEVER travel here; they stay in berth-agent's egress relay.
type PluginConfig struct {
	NodeID       string                       `json:"node_id"`
	Orgs         []OrgConfig                  `json:"orgs"`
	EdgeRoutes   []EdgeRoute                  `json:"edge_routes,omitempty"`
	RedactByInst map[string][]string          `json:"redact_by_inst,omitempty"` // instanceID -> secret values
}

type OrgConfig struct {
	OrgID        string          `json:"org_id"`
	OrgSlug      string          `json:"org_slug"`
	Destinations []DestConfig    `json:"destinations,omitempty"`
	Services     []ServicePolicy `json:"services,omitempty"`
}

// DestConfig describes one export destination for batching inside berth-otel.
// Endpoint URLs and secret headers stay inside berth-agent's egress relay.
type DestConfig struct {
	ID              string   `json:"id"`
	Protocol        string   `json:"protocol"` // "http" | "grpc"
	Signals         []string `json:"signals"`
	ProjectIDs      []string `json:"project_ids,omitempty"`
	IncludePreviews bool     `json:"include_previews"`
	Enabled         bool     `json:"enabled"`
}

type ServicePolicy struct {
	ServiceID          string   `json:"service_id"`
	EnvironmentID      string   `json:"environment_id"`
	ServiceName        string   `json:"service_name"`
	TracesSamplerRatio float64  `json:"traces_sampler_ratio"`
	SlowThresholdMS    int      `json:"slow_threshold_ms"`
	StoreNormalRatio   float64  `json:"store_normal_ratio"`
	Signals            []string `json:"signals,omitempty"`
	Enabled            bool     `json:"enabled"`
}

type EdgeRoute struct {
	Router          string `json:"router"`
	OrgID           string `json:"org_id"`
	OrgSlug         string `json:"org_slug,omitempty"`
	ProjectID       string `json:"project_id"`
	ProjectSlug     string `json:"project_slug"`
	EnvironmentID   string `json:"environment_id"`
	EnvironmentName string `json:"environment_name"`
	EnvironmentKind string `json:"environment_kind,omitempty"`
	ServiceID       string `json:"service_id"`
	ServiceName     string `json:"service_name"`
}

// EgressResponse is returned by berth-agent's --egress-fd 4 relay to berth-otel.
type EgressResponse struct {
	StatusCode    int    `json:"status_code"`
	ErrorClass    string `json:"error_class,omitempty"`
	RetryAfterSec int    `json:"retry_after_sec,omitempty"`
	RejectedCount int64  `json:"rejected_count,omitempty"`
	Retryable     bool   `json:"retryable,omitempty"`
}

// UplinkBatch is gzip-compressed inside agentpb.OtelTelemetryBatch.GzipPayload.
type UplinkBatch struct {
	Version         int           `json:"v"`
	NodeID          string        `json:"node_id"`
	GeneratedAtUnix int64         `json:"generated_at_unix"`
	REDBuckets      []REDBucket   `json:"red_buckets,omitempty"`
	Traces          []TraceBundle `json:"traces,omitempty"`
}

// REDBucket is one 1-minute aggregated RED + 40-bucket log histogram entry.
type REDBucket struct {
	OrgID         string   `json:"org_id"`
	OrgSlug       string   `json:"org_slug"`
	ServiceID     string   `json:"service_id"`
	EnvironmentID string   `json:"environment_id"`
	BucketUnix    int64    `json:"bucket_unix"` // UTC minute-aligned unix seconds
	Operation     string   `json:"operation"`
	Requests      int64    `json:"requests"`
	Errors        int64    `json:"errors"`
	DurationSumUS int64    `json:"duration_sum_us"`
	DurationMaxUS int64    `json:"duration_max_us"`
	Hist          []uint32 `json:"hist"` // length NumHistBuckets
}

// TraceBundle is one smart-retained trace summary + trimmed spans from a node.
type TraceBundle struct {
	OrgID          string     `json:"org_id"`
	OrgSlug        string     `json:"org_slug"`
	ProjectID      string     `json:"project_id,omitempty"`
	ServiceID      string     `json:"service_id"`
	ServiceName    string     `json:"service_name"`
	EnvironmentID         string     `json:"environment_id"`
	DeploymentID          string     `json:"deployment_id,omitempty"`
	DeploymentCreatedAtNS int64      `json:"deployment_created_at_ns,omitempty"`
	CommitSHA             string     `json:"commit_sha,omitempty"`
	InstanceID     string     `json:"instance_id,omitempty"`
	TraceID        string     `json:"trace_id"` // 32 lowercase hex chars
	RequestID      string     `json:"request_id,omitempty"`
	RootSpanName   string     `json:"root_span_name"`
	RootKind       string     `json:"root_kind"`
	HTTPMethod     string     `json:"http_method,omitempty"`
	HTTPRoute      string     `json:"http_route,omitempty"`
	HTTPStatus     int        `json:"http_status,omitempty"`
	Status         string     `json:"status"` // "unset" | "ok" | "error"
	StartedAtNS    int64      `json:"started_at_ns"`
	DurationUS     int64      `json:"duration_us"`
	SpanCount      int        `json:"span_count"`
	ErrorSpanCount int        `json:"error_span_count"`
	ErrorType      string     `json:"error_type,omitempty"`
	ErrorMessage   string     `json:"error_message,omitempty"`
	Spans          []SpanWire `json:"spans,omitempty"`
}

// SpanWire is one redacted, bounded span ready for per-org traces.db persistence.
type SpanWire struct {
	SpanID        string               `json:"span_id"` // 16 lowercase hex chars
	ParentSpanID  string               `json:"parent_span_id,omitempty"`
	ProjectID     string               `json:"project_id,omitempty"`
	ServiceID     string               `json:"service_id"`
	ServiceName   string               `json:"service_name"`
	EnvironmentID         string               `json:"environment_id"`
	DeploymentID          string               `json:"deployment_id,omitempty"`
	DeploymentCreatedAtNS int64                `json:"deployment_created_at_ns,omitempty"`
	CommitSHA             string               `json:"commit_sha,omitempty"`
	Name          string               `json:"name"`
	Kind          string               `json:"kind"`
	StartUnixNS   int64                `json:"start_unix_ns"`
	DurationUS    int64                `json:"duration_us"`
	Status        string               `json:"status"`
	StatusMessage string               `json:"status_message,omitempty"`
	Attributes    map[string]string    `json:"attributes,omitempty"`
	Events        []core.OTelSpanEvent `json:"events,omitempty"`
}
