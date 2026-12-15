// Package otel coordinates the optional berth-otel node plugin, per-org OTLP export
// destinations, batched telemetry ingestion, dynamic moejs sampling, and built-in
// Trace / RED / Service Map queries.
package otel

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/otelstore"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
)

// Constants shared across destination CRUD, ingestion and deploy injection.
const (
	HeaderPurpose  = "otel-destination-headers"
	MaxHeaders     = 16
	maxHeaderValue = 4096

	// GatewayPlaceholderHTTP and GatewayPlaceholderGRPC are injected by the panel into
	// RunContainer.Env; berth-agent rewrites them to the environment's bridge gateway IP
	// and attaches the per-instance HMAC bearer token before starting the container.
	GatewayPlaceholderHTTP = "http://berth-otel-gateway.invalid/v1/otel"
	GatewayPlaceholderGRPC = "http://berth-otel-gateway.invalid:7303"

	maxDecompressedBatchBytes = 4 << 20 // 4 MiB hard cap on decompressed OtelTelemetryBatch
	clockSkewFutureGrace      = 5 * time.Minute
)

// Agents is the subset of agentsrv.Registry used to push plugin/config commands and read heartbeats.
type Agents interface {
	Connected(nodeID string) bool
	Send(ctx context.Context, nodeID string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	LastHeartbeat(nodeID string) (*agentpb.Heartbeat, bool)
}

// Box seals and opens org-scoped destination header secrets (satisfied by *secrets.Box).
type Box interface {
	SealOrgSecret(ctx context.Context, orgID, purpose, id string, value []byte) (cipher, nonce []byte, err error)
	OpenOrgSecret(ctx context.Context, orgID, purpose, id string, cipher, nonce []byte) ([]byte, error)
}

// MoeRunner executes low-frequency moejs hooks (satisfied by *moe.Manager).
type MoeRunner interface {
	Execute(ctx context.Context, kind, source string, input json.RawMessage) (json.RawMessage, error)
}

// BackendResolver resolves a same-org in-Berth OTel service destination to a panel-verified
// internal host:port address. Optional; when nil, Manager falls back to live production instances.
type BackendResolver interface {
	ResolveOTelBackend(ctx context.Context, orgID, serviceID string, port int) (string, error)
}

// TraceFilter constrains built-in trace listing queries (aliased to otelstore.TraceFilter
// so *otelstore.Store satisfies TelemetryStore directly without an adapter).
type TraceFilter = otelstore.TraceFilter

// ErrorFilter constrains built-in error issue listing queries.
type ErrorFilter = otelstore.ErrorFilter

// ErrorUpdate modifies workflow state on an error issue.
type ErrorUpdate = otelstore.ErrorUpdate

// TelemetryStore is the consumer-defined interface satisfied directly by *otelstore.Store
// (<DataDir>/otel/<org-slug>/{traces,metrics}.db).
type TelemetryStore interface {
	IngestBatch(ctx context.Context, orgID, orgSlug, batchID string, red []otelwire.REDBucket, traces []otelwire.TraceBundle, now time.Time) (int, error)
	QueryRED(ctx context.Context, orgID, orgSlug, serviceID, envID string, from, to time.Time) (*core.OTelREDSummary, error)
	QueryTraces(ctx context.Context, orgID, orgSlug string, f TraceFilter) ([]core.OTelTraceSummary, error)
	GetTrace(ctx context.Context, orgID, orgSlug, traceID string) (*core.OTelTraceDetail, error)
	QueryServiceMap(ctx context.Context, orgID, orgSlug string, serviceIDs []string, envID string, from, to time.Time) ([]core.OTelServiceMapEdge, error)
	QueryErrors(ctx context.Context, orgID, orgSlug string, f ErrorFilter) (*core.OTelErrorIssueList, error)
	GetErrorIssue(ctx context.Context, orgID, orgSlug, issueID string) (*core.OTelErrorIssueDetail, error)
	UpdateErrorIssue(ctx context.Context, orgID, orgSlug, issueID string, u ErrorUpdate) (*core.OTelErrorIssueDetail, error)
	DeleteErrorIssue(ctx context.Context, orgID, orgSlug, issueID string) (string, error)
	QueryRecentNewErrors(ctx context.Context, orgID, orgSlug, serviceID, envID string, since time.Time) ([]otelstore.RecentErrorIssue, error)
	QueryErrorIssuesByIDs(ctx context.Context, orgID, orgSlug string, issueIDs []string) (map[string]otelstore.RecentErrorIssue, error)
	QueryErrorSpike(ctx context.Context, orgID, orgSlug, serviceID, envID string, since, until time.Time) (otelstore.ErrorSpikeSummary, error)
	IngestExternalErrors(ctx context.Context, orgID, orgSlug string, events []otelstore.ExternalErrorInput, now time.Time) (int, error)
	PutSourceMap(ctx context.Context, orgID, orgSlug, serviceID, release, deploymentID, filePath, uploadedBy string, rawMap []byte, now time.Time) (*core.OTelSourceMapMeta, error)
	ListSourceMaps(ctx context.Context, orgID, orgSlug, serviceID, release string) ([]core.OTelSourceMapMeta, error)
	DeleteSourceMap(ctx context.Context, orgID, orgSlug, serviceID, id string) error
	LookupSourceMap(ctx context.Context, orgID, orgSlug, serviceID string, releases []string, filePath string) (*otelstore.SourceMap, error)
	OrgUsage(ctx context.Context, orgID, orgSlug string, maxBytes int64, retentionDays int) (core.OTelOrgStorageUsage, error)
	AllOrgUsage(ctx context.Context, orgs map[string]string, maxBytes int64, retentionDays int) ([]core.OTelOrgStorageUsage, error)
	PruneOrg(ctx context.Context, orgID, orgSlug string, retentionDays int, maxBytes int64, now time.Time) (int64, error)
	DeleteOrg(ctx context.Context, orgSlug string) error
}

// ErrorUpdateInput is the PATCH payload for updating an error issue's workflow state or assignee.
type ErrorUpdateInput struct {
	Status     *string `json:"status"`
	AssignedTo *string `json:"assigned_to"`
}

// Config configures the OTel plugin & telemetry manager.
type Config struct {
	Store           store.Store
	Telemetry       TelemetryStore
	Agents          Agents
	Box             Box
	Moe             MoeRunner
	BackendResolver BackendResolver
	Routes          core.RouteRefresher
	Edge            routing.EdgeSource

	Version    string
	DataDir    string
	BundledDir string
	ReleaseURL string
	PanelURL   func() string
	HTTP       *http.Client
	PublicKey  string

	// Test / SSRF controls.
	AllowPrivate bool
	RootCAs      *x509.CertPool
	LookupIP     func(ctx context.Context, host string) ([]netip.Addr, error)
	LocalAddrs   func() []netip.Addr
	TestTimeout  time.Duration

	Now func() time.Time
	Log *slog.Logger
}

// InputError is a validation error safe to surface as HTTP 422.
type InputError struct {
	Field   string
	Message string
}

func (e *InputError) Error() string { return e.Message }
func (e *InputError) Unwrap() error { return core.ErrInvalid }

// NodeStatus pairs a node ID/name with its reported OTel plugin state.
type NodeStatus struct {
	Node string `json:"node"`
	Name string `json:"name,omitempty"`
	core.OTelPluginStatus
}

// PlatformView is returned by GET /api/v1/plugins/otel.
type PlatformView struct {
	Settings core.OTelPlatform          `json:"settings"`
	Nodes    []NodeStatus               `json:"nodes"`
	Storage  []core.OTelOrgStorageUsage `json:"storage"`
}

// HeaderInput is one custom header on Create/Update. A nil Value on Update retains the
// saved header value only while the destination target/origin and protocol stay unchanged.
type HeaderInput struct {
	Name  string  `json:"name"`
	Value *string `json:"value"`
}

// DestinationInput creates or updates an org-scoped OTel export destination.
type DestinationInput struct {
	Name             string        `json:"name"`
	TargetType       string        `json:"target_type"`
	Protocol         string        `json:"protocol"`
	Endpoint         string        `json:"endpoint,omitempty"`
	TargetServiceID  string        `json:"target_service_id,omitempty"`
	TargetPort       int           `json:"target_port,omitempty"`
	Headers          []HeaderInput `json:"headers"`
	Signals          []string      `json:"signals"`
	ProjectIDs       []string      `json:"project_ids"`
	IncludePreviews  bool          `json:"include_previews"`
	TraceURLTemplate string        `json:"trace_url_template,omitempty"`
	Enabled          *bool         `json:"enabled"`
}

// DestinationView is one OTel destination with aggregated delivery counters across nodes.
type DestinationView struct {
	core.OTelDestination
	Status core.OTelDestinationStatus `json:"status"`
}

// EnvPreview shows the effective OTEL_* variables injected into a service container (with
// bearer token masked) for the Service Settings OTEL tab.
type EnvPreview struct {
	Active    bool              `json:"active"`
	Reason    string            `json:"reason,omitempty"`
	Variables map[string]string `json:"variables"`
}
