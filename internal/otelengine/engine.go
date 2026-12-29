// Package otelengine implements the isolated OpenTelemetry ingestion, sanitization,
// redaction, RED aggregation, smart trace retention and bounded egress batching engine.
//
// This package is linked ONLY into cmd/berth-otel and MUST NEVER be imported by berth-agent.
package otelengine

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
)

const (
	maxDecompressedBytes = 1 << 20 // 1 MiB anti-gzip-bomb limit
	maxConfigBodyBytes   = 8 << 20 // 8 MiB max /config payload
	maxAnyValueDepth     = 8
	maxRequestItems      = 2048
	maxAttrBytes         = 16 << 10 // 16 KiB per attribute before truncation
	defaultEgressURL     = "http://egress/send"
	defaultDrainBudget   = 1 << 20
)

var (
	errTooLarge  = errors.New("payload exceeds 1 MiB limit")
	errBadDepth  = errors.New("attribute nesting depth exceeds limit")
	errTooMany   = errors.New("request item count exceeds limit")
	errBadEncode = errors.New("invalid OTLP payload")
)

// Config tunes an Engine.
type Config struct {
	Version             string
	EgressClient        *http.Client
	EgressURL           string // default http://egress/send
	HealthCheck         func() error
	Now                 func() time.Time
	FlushInterval       time.Duration // default 2s
	BackoffBase         time.Duration // default 500ms
	BackoffMax          time.Duration // default 30s
	MaxEgressQueueBytes int64         // default 8 MiB per destination
	BatchSize           int           // default 512
}

type verifiedIdentity struct {
	OrgID        string
	OrgSlug      string
	ProjectID    string
	ProjectSlug  string
	EnvID        string
	EnvName      string
	EnvKind      string
	ServiceID    string
	ServiceSlug  string
	ServiceName  string
	DeploymentID string
	InstanceID   string
	Version      string
	NodeID       string
	RequestID    string
	BerthID      string
}

type svcKey struct {
	orgID     string
	serviceID string
	envID     string
}

type engineState struct {
	nodeID        string
	orgSlugs      map[string]string
	policies      map[svcKey]otelwire.ServicePolicy
	redactors     map[string]*redact.Redactor // instanceID -> redactor
	redactorsByFP map[[32]byte]*redact.Redactor
	edgeRoutes    map[string]otelwire.EdgeRoute
}

// Engine is the isolated OTLP processor served inside berth-otel.
type Engine struct {
	cfg Config
	ctx context.Context

	stateMu sync.RWMutex
	state   engineState

	agg    *aggregator
	egress *egressPool

	spansIn   atomic.Uint64
	metricsIn atomic.Uint64
	logsIn    atomic.Uint64
	dropped   atomic.Uint64
}

// New creates an Engine. Call Close to stop background egress workers.
func New(ctx context.Context, cfg Config) *Engine {
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.EgressURL == "" {
		cfg.EgressURL = defaultEgressURL
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 2 * time.Second
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = 500 * time.Millisecond
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = 30 * time.Second
	}
	if cfg.MaxEgressQueueBytes <= 0 {
		cfg.MaxEgressQueueBytes = 8 << 20
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 512
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e := &Engine{
		cfg: cfg,
		ctx: ctx,
		state: engineState{
			orgSlugs:      map[string]string{},
			policies:      map[svcKey]otelwire.ServicePolicy{},
			redactors:     map[string]*redact.Redactor{},
			redactorsByFP: map[[32]byte]*redact.Redactor{},
			edgeRoutes:    map[string]otelwire.EdgeRoute{},
		},
		agg: newAggregator(cfg.Now),
	}
	e.egress = newEgressPool(ctx, cfg)
	return e
}

// Close shuts down egress workers cleanly.
func (e *Engine) Close() {
	e.egress.Close()
}

// Handler returns the HTTP handler mounted on --listen-fd 3 (otel.sock).
func (e *Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", e.handleHealth)
	mux.HandleFunc("POST /config", e.handleConfig)
	mux.HandleFunc("POST /v1/traces", func(w http.ResponseWriter, r *http.Request) { e.handleIngest(w, r, core.OTelSignalTraces, false) })
	mux.HandleFunc("POST /v1/metrics", func(w http.ResponseWriter, r *http.Request) { e.handleIngest(w, r, core.OTelSignalMetrics, false) })
	mux.HandleFunc("POST /v1/logs", func(w http.ResponseWriter, r *http.Request) { e.handleIngest(w, r, core.OTelSignalLogs, false) })
	mux.HandleFunc("POST /grpc/traces", func(w http.ResponseWriter, r *http.Request) { e.handleIngest(w, r, core.OTelSignalTraces, true) })
	mux.HandleFunc("POST /grpc/metrics", func(w http.ResponseWriter, r *http.Request) { e.handleIngest(w, r, core.OTelSignalMetrics, true) })
	mux.HandleFunc("POST /grpc/logs", func(w http.ResponseWriter, r *http.Request) { e.handleIngest(w, r, core.OTelSignalLogs, true) })
	mux.HandleFunc("POST /edge/v1/traces", e.handleEdgeTraces)
	mux.HandleFunc("GET /status", e.handleStatus)
	mux.HandleFunc("POST /drain-batch", e.handleDrainBatch)
	return mux
}

func (e *Engine) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if e.cfg.HealthCheck != nil {
		if err := e.cfg.HealthCheck(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"version": e.cfg.Version})
}

func redactFingerprint(vals []string) [32]byte {
	sorted := vals
	if len(vals) > 1 {
		sorted = slices.Clone(vals)
		slices.Sort(sorted)
	}
	h := sha256.New()
	var lenBuf [8]byte
	prev := ""
	hasPrev := false
	for _, v := range sorted {
		if hasPrev && v == prev {
			continue
		}
		prev = v
		hasPrev = true
		n := len(v)
		lenBuf[0] = byte(n >> 56)
		lenBuf[1] = byte(n >> 48)
		lenBuf[2] = byte(n >> 40)
		lenBuf[3] = byte(n >> 32)
		lenBuf[4] = byte(n >> 24)
		lenBuf[5] = byte(n >> 16)
		lenBuf[6] = byte(n >> 8)
		lenBuf[7] = byte(n)
		h.Write(lenBuf[:])
		h.Write([]byte(v))
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// ApplyConfig replaces active destinations, service policies, redactors and edge routes.
func (e *Engine) ApplyConfig(cfg otelwire.PluginConfig) {
	// Snapshot previous compiled redactors by secret-set fingerprint so unchanged containers
	// reuse their immutable Aho-Corasick DFA instead of recompiling on every container churn.
	e.stateMu.RLock()
	prevByFP := e.state.redactorsByFP
	e.stateMu.RUnlock()

	nextByFP := make(map[[32]byte]*redact.Redactor, len(cfg.RedactByInst))
	st := engineState{
		nodeID:        cfg.NodeID,
		orgSlugs:      make(map[string]string, len(cfg.Orgs)),
		policies:      map[svcKey]otelwire.ServicePolicy{},
		redactors:     make(map[string]*redact.Redactor, len(cfg.RedactByInst)),
		redactorsByFP: nextByFP,
		edgeRoutes:    make(map[string]otelwire.EdgeRoute, len(cfg.EdgeRoutes)),
	}
	for _, org := range cfg.Orgs {
		if org.OrgID != "" && org.OrgSlug != "" {
			st.orgSlugs[org.OrgID] = org.OrgSlug
		}
		for _, p := range org.Services {
			st.policies[svcKey{orgID: org.OrgID, serviceID: p.ServiceID, envID: p.EnvironmentID}] = p
		}
	}
	for instID, vals := range cfg.RedactByInst {
		if instID != "" {
			if len(vals) > 0 {
				fp := redactFingerprint(vals)
				red := nextByFP[fp]
				if red == nil {
					if cached := prevByFP[fp]; cached != nil {
						red = cached
					} else {
						red = redact.New(vals)
					}
					nextByFP[fp] = red
				}
				st.redactors[instID] = red
			} else {
				// Key presence marks a synced container with 0 private secrets.
				st.redactors[instID] = nil
			}
		}
	}
	for _, er := range cfg.EdgeRoutes {
		if er.Router != "" {
			st.edgeRoutes[er.Router] = er
			if base, _, ok := strings.Cut(er.Router, "@"); ok && base != "" {
				if _, exists := st.edgeRoutes[base]; !exists {
					st.edgeRoutes[base] = er
				}
			}
		}
	}

	e.stateMu.Lock()
	e.state = st
	e.stateMu.Unlock()

	e.egress.Reconcile(cfg.Orgs)
}

func (e *Engine) handleConfig(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxConfigBodyBytes+1))
	if err != nil {
		http.Error(w, "read config failed", http.StatusBadRequest)
		return
	}
	if len(body) > maxConfigBodyBytes {
		http.Error(w, "config too large", http.StatusRequestEntityTooLarge)
		return
	}
	var cfg otelwire.PluginConfig
	if err := json.Unmarshal(body, &cfg); err != nil {
		http.Error(w, "invalid config JSON", http.StatusBadRequest)
		return
	}
	e.ApplyConfig(cfg)
	w.WriteHeader(http.StatusNoContent)
}

// Status returns a snapshot of the engine's counters and per-destination/service stats.
func (e *Engine) Status() core.OTelPluginStatus {
	e.stateMu.RLock()
	edgeActive := len(e.state.edgeRoutes) > 0
	e.stateMu.RUnlock()
	st := core.OTelPluginStatus{
		State:        "running",
		Version:      e.cfg.Version,
		EdgeTracing:  edgeActive,
		SpansIn:      e.spansIn.Load(),
		MetricsIn:    e.metricsIn.Load(),
		LogsIn:       e.logsIn.Load(),
		Dropped:      e.dropped.Load() + e.agg.Dropped(),
		Destinations: e.egress.Stats(),
		Services:     e.agg.ServiceStats(),
	}
	return st
}

func (e *Engine) handleStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(e.Status())
}

// DrainBatch atomically drains aggregated RED buckets and retained traces up to maxBytes.
func (e *Engine) DrainBatch(maxBytes int) otelwire.UplinkBatch {
	if maxBytes <= 0 {
		maxBytes = defaultDrainBudget
	}
	e.stateMu.RLock()
	nodeID := e.state.nodeID
	e.stateMu.RUnlock()
	return e.agg.Drain(nodeID, maxBytes)
}

func (e *Engine) handleDrainBatch(w http.ResponseWriter, r *http.Request) {
	budget := defaultDrainBudget
	if raw := r.URL.Query().Get("max_bytes"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			budget = min(n, 4<<20)
		}
	}
	batch := e.DrainBatch(budget)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(batch)
}

func (e *Engine) readIdentity(r *http.Request) verifiedIdentity {
	id := verifiedIdentity{
		OrgID:        r.Header.Get(otelwire.HeaderOrgID),
		OrgSlug:      r.Header.Get(otelwire.HeaderOrgSlug),
		ProjectID:    r.Header.Get(otelwire.HeaderProjectID),
		ProjectSlug:  r.Header.Get(otelwire.HeaderProjectSlug),
		EnvID:        r.Header.Get(otelwire.HeaderEnvID),
		EnvName:      r.Header.Get(otelwire.HeaderEnvName),
		EnvKind:      r.Header.Get(otelwire.HeaderEnvKind),
		ServiceID:    r.Header.Get(otelwire.HeaderServiceID),
		ServiceSlug:  r.Header.Get(otelwire.HeaderServiceSlug),
		ServiceName:  r.Header.Get(otelwire.HeaderServiceName),
		DeploymentID: r.Header.Get(otelwire.HeaderDeploymentID),
		InstanceID:   r.Header.Get(otelwire.HeaderInstanceID),
		Version:      r.Header.Get(otelwire.HeaderVersion),
		NodeID:       r.Header.Get(otelwire.HeaderNodeID),
	}
	if id.InstanceID == "berth-edge" {
		id.RequestID = strings.TrimSpace(r.Header.Get(otelwire.HeaderRequestID))
		id.BerthID = strings.TrimSpace(r.Header.Get(otelwire.HeaderBerthID))
	}
	e.stateMu.RLock()
	if id.NodeID == "" {
		id.NodeID = e.state.nodeID
	}
	if id.OrgSlug == "" && id.OrgID != "" {
		id.OrgSlug = e.state.orgSlugs[id.OrgID]
	}
	e.stateMu.RUnlock()
	return id
}

func (e *Engine) lookupPolicy(id verifiedIdentity) (otelwire.ServicePolicy, bool, *redact.Redactor, bool) {
	e.stateMu.RLock()
	defer e.stateMu.RUnlock()
	pol, ok := e.state.policies[svcKey{orgID: id.OrgID, serviceID: id.ServiceID, envID: id.EnvID}]
	if !ok {
		pol, ok = e.state.policies[svcKey{orgID: id.OrgID, serviceID: id.ServiceID, envID: ""}]
	}
	red, hasRed := e.state.redactors[id.InstanceID]
	return pol, ok, red, hasRed
}

func readOTLPBody(r *http.Request) ([]byte, bool, error) {
	isJSON := false
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	switch ct {
	case "", "application/x-protobuf", "application/protobuf":
		isJSON = false
	case "application/json":
		isJSON = true
	default:
		return nil, false, fmt.Errorf("%w: unsupported content-type %q", errBadEncode, ct)
	}

	var reader io.Reader = r.Body
	ce := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	switch ce {
	case "", "identity":
		reader = io.LimitReader(r.Body, maxDecompressedBytes+1)
	case "gzip":
		// Cap compressed read as well so a malformed stream cannot hold sockets forever,
		// and strictly enforce 1 MiB decompressed cap to defeat gzip bombs.
		gz, err := gzip.NewReader(io.LimitReader(r.Body, maxDecompressedBytes*2+1))
		if err != nil {
			return nil, isJSON, fmt.Errorf("%w: invalid gzip header", errBadEncode)
		}
		defer gz.Close()
		reader = io.LimitReader(gz, maxDecompressedBytes+1)
	default:
		return nil, isJSON, fmt.Errorf("%w: unsupported content-encoding %q", errBadEncode, ce)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, isJSON, fmt.Errorf("%w: read body failed", errBadEncode)
	}
	if len(data) > maxDecompressedBytes {
		return nil, isJSON, errTooLarge
	}
	return data, isJSON, nil
}

func decodeOTLPMessage(data []byte, isJSON bool, msg proto.Message) error {
	if !isJSON {
		if err := proto.Unmarshal(data, msg); err != nil {
			return fmt.Errorf("%w: %v", errBadEncode, err)
		}
		return nil
	}
	norm := normalizeOTLPJSONHexIDs(data)
	opts := protojson.UnmarshalOptions{DiscardUnknown: true}
	if err := opts.Unmarshal(norm, msg); err != nil {
		return fmt.Errorf("%w: %v", errBadEncode, err)
	}
	return nil
}

// normalizeOTLPJSONHexIDs converts OTLP/JSON hex traceId/spanId/parentSpanId fields into
// base64 in a single pass over the raw JSON bytes so standard protojson.Unmarshal accepts
// both OTLP/JSON spec payloads (hex) and protojson.Marshal payloads (base64) without a full
// json.Decode + json.Marshal round-trip. Hex lengths (32/16) never collide with base64 (24/12).
func normalizeOTLPJSONHexIDs(data []byte) []byte {
	if !bytes.Contains(data, []byte("Id")) && !bytes.Contains(data, []byte("_id")) {
		return data
	}

	var out []byte
	lastCopied := 0
	var rawBuf [16]byte
	var b64Buf [24]byte

	n := len(data)
	for i := 0; i < n; {
		if data[i] != '"' {
			i++
			continue
		}
		// Parse JSON string token data[keyStart:keyEnd].
		keyStart := i + 1
		keyEnd, hasEsc, ok := scanJSONStringEnd(data, keyStart)
		if !ok {
			return data
		}
		i = keyEnd + 1 // past closing '"'

		wantHexLen := 0
		if !hasEsc {
			wantHexLen = otlpHexIDFieldLen(data[keyStart:keyEnd])
		}
		if wantHexLen == 0 {
			continue
		}

		// Only match JSON object property keys (followed by optional whitespace and ':').
		j := skipJSONWS(data, i)
		if j >= n || data[j] != ':' {
			continue
		}
		j = skipJSONWS(data, j+1)
		if j >= n || data[j] != '"' {
			continue
		}
		valStart := j + 1
		valEnd, valEsc, ok := scanJSONStringEnd(data, valStart)
		if !ok {
			return data
		}
		i = valEnd + 1 // advance past value string
		if valEsc || valEnd-valStart != wantHexLen {
			continue
		}
		valBytes := data[valStart:valEnd]
		decodedLen, err := hex.Decode(rawBuf[:wantHexLen/2], valBytes)
		if err != nil || decodedLen != wantHexLen/2 {
			continue
		}
		b64Len := base64.StdEncoding.EncodedLen(decodedLen)
		base64.StdEncoding.Encode(b64Buf[:b64Len], rawBuf[:decodedLen])
		if out == nil {
			out = make([]byte, 0, len(data))
		}
		out = append(out, data[lastCopied:valStart]...)
		out = append(out, b64Buf[:b64Len]...)
		lastCopied = valEnd
	}
	if out == nil {
		return data
	}
	out = append(out, data[lastCopied:]...)
	return out
}

func scanJSONStringEnd(data []byte, start int) (end int, hasEsc bool, ok bool) {
	for i := start; i < len(data); i++ {
		c := data[i]
		if c == '"' {
			return i, hasEsc, true
		}
		if c == '\\' {
			hasEsc = true
			i++ // skip escaped byte
			if i >= len(data) {
				return 0, true, false
			}
		}
	}
	return 0, hasEsc, false
}

func skipJSONWS(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}
	return i
}

func otlpHexIDFieldLen(key []byte) int {
	switch len(key) {
	case 6:
		if string(key) == "spanId" {
			return 16
		}
	case 7:
		switch string(key) {
		case "traceId":
			return 32
		case "span_id":
			return 16
		}
	case 8:
		if string(key) == "trace_id" {
			return 32
		}
	case 12:
		if string(key) == "parentSpanId" {
			return 16
		}
	case 14:
		if string(key) == "parent_span_id" {
			return 16
		}
	}
	return 0
}

func writeOTLPResponse(w http.ResponseWriter, isJSON bool, msg proto.Message) {
	if isJSON {
		b, _ := protojson.Marshal(msg)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
		return
	}
	b, _ := proto.Marshal(msg)
	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (e *Engine) handleIngest(w http.ResponseWriter, r *http.Request, signal string, forceProto bool) {
	data, isJSON, err := readOTLPBody(r)
	if forceProto {
		isJSON = false
	}
	if err != nil {
		if errors.Is(err, errTooLarge) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	id := e.readIdentity(r)
	pol, hasPol, red, hasRed := e.lookupPolicy(id)
	if hasPol && !pol.Enabled {
		e.dropped.Add(1)
		http.Error(w, "otel disabled for service", http.StatusForbidden)
		return
	}
	if id.InstanceID != "" && id.InstanceID != "browser-rum" && id.InstanceID != "berth-edge" && !hasRed {
		http.Error(w, "redactor not synced yet", http.StatusServiceUnavailable)
		return
	}

	switch signal {
	case core.OTelSignalTraces:
		var req coltracepb.ExportTraceServiceRequest
		if err := decodeOTLPMessage(data, isJSON, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		count, err := validateTraceRequest(&req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		e.processTraces(&req, id, pol, hasPol, red)
		e.spansIn.Add(uint64(count))
		e.agg.RecordLiveness(id.ServiceID, id.EnvID, uint64(count))
		writeOTLPResponse(w, isJSON, &coltracepb.ExportTraceServiceResponse{})

	case core.OTelSignalMetrics:
		var req colmetricspb.ExportMetricsServiceRequest
		if err := decodeOTLPMessage(data, isJSON, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		count, err := validateMetricsRequest(&req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		e.processMetrics(&req, id, pol, red)
		e.metricsIn.Add(uint64(count))
		e.agg.RecordLiveness(id.ServiceID, id.EnvID, uint64(count))
		writeOTLPResponse(w, isJSON, &colmetricspb.ExportMetricsServiceResponse{})

	case core.OTelSignalLogs:
		var req collogspb.ExportLogsServiceRequest
		if err := decodeOTLPMessage(data, isJSON, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		count, err := validateLogsRequest(&req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		e.processLogs(&req, id, pol, red)
		e.logsIn.Add(uint64(count))
		e.agg.RecordLiveness(id.ServiceID, id.EnvID, uint64(count))
		writeOTLPResponse(w, isJSON, &collogspb.ExportLogsServiceResponse{})

	default:
		http.NotFound(w, r)
	}
}

func (e *Engine) processTraces(req *coltracepb.ExportTraceServiceRequest, id verifiedIdentity, pol otelwire.ServicePolicy, hasPol bool, red *redact.Redactor) {
	lockedSvcName := effectiveServiceName(id, pol)
	for _, rs := range req.GetResourceSpans() {
		if rs.Resource == nil {
			rs.Resource = &resourcepb.Resource{}
		}
		sanitizeResource(rs.Resource, id, lockedSvcName, red)
		for _, ss := range rs.GetScopeSpans() {
			sanitizeScope(ss.Scope, red)
			for _, sp := range ss.GetSpans() {
				// A batch from the edge names each span's request in its attributes, which
				// sanitizing removes. Only the agent sets this instance id: a container's own
				// berth.* attributes are never read.
				reqID, berthID := id.RequestID, id.BerthID
				if id.InstanceID == "berth-edge" {
					if reqID == "" {
						reqID = stringAttr(sp.GetAttributes(), "berth.request_id")
					}
					if berthID == "" {
						berthID = stringAttr(sp.GetAttributes(), "berth.id")
					}
				}
				sanitizeSpan(sp, red)
				if id.InstanceID == "berth-edge" {
					sp.Attributes = upsertBoolAttr(sp.Attributes, "berth.edge", true)
					if reqID != "" {
						sp.Attributes = upsertStringAttr(sp.Attributes, "berth.request_id", reqID)
					}
					if berthID != "" {
						sp.Attributes = upsertStringAttr(sp.Attributes, "berth.id", berthID)
					}
				}
			}
		}
	}
	e.agg.IngestTraces(req, id, pol, hasPol, lockedSvcName)
	e.egress.EnqueueTraces(id, req.GetResourceSpans())
}

func (e *Engine) processMetrics(req *colmetricspb.ExportMetricsServiceRequest, id verifiedIdentity, pol otelwire.ServicePolicy, red *redact.Redactor) {
	lockedSvcName := effectiveServiceName(id, pol)
	for _, rm := range req.GetResourceMetrics() {
		if rm.Resource == nil {
			rm.Resource = &resourcepb.Resource{}
		}
		sanitizeResource(rm.Resource, id, lockedSvcName, red)
		for _, sm := range rm.GetScopeMetrics() {
			sanitizeScope(sm.Scope, red)
			for _, m := range sm.GetMetrics() {
				sanitizeMetric(m, red)
			}
		}
	}
	e.egress.EnqueueMetrics(id, req.GetResourceMetrics())
}

func (e *Engine) processLogs(req *collogspb.ExportLogsServiceRequest, id verifiedIdentity, pol otelwire.ServicePolicy, red *redact.Redactor) {
	lockedSvcName := effectiveServiceName(id, pol)
	for _, rl := range req.GetResourceLogs() {
		if rl.Resource == nil {
			rl.Resource = &resourcepb.Resource{}
		}
		sanitizeResource(rl.Resource, id, lockedSvcName, red)
		for _, sl := range rl.GetScopeLogs() {
			sanitizeScope(sl.Scope, red)
			for _, lr := range sl.GetLogRecords() {
				sanitizeLogRecord(lr, red)
			}
		}
	}
	e.egress.EnqueueLogs(id, req.GetResourceLogs())
}

func effectiveServiceName(id verifiedIdentity, pol otelwire.ServicePolicy) string {
	if pol.ServiceName != "" {
		return pol.ServiceName
	}
	return id.ServiceName
}

// ---------- Validation (depth <= 8, total items <= 2048) ----------

func validateAnyValueDepth(v *commonpb.AnyValue, depth int) error {
	if v == nil {
		return nil
	}
	if depth > maxAnyValueDepth {
		return errBadDepth
	}
	switch x := v.Value.(type) {
	case *commonpb.AnyValue_ArrayValue:
		if x.ArrayValue == nil {
			return nil
		}
		for _, item := range x.ArrayValue.GetValues() {
			if err := validateAnyValueDepth(item, depth+1); err != nil {
				return err
			}
		}
	case *commonpb.AnyValue_KvlistValue:
		if x.KvlistValue == nil {
			return nil
		}
		for _, kv := range x.KvlistValue.GetValues() {
			if err := validateAnyValueDepth(kv.GetValue(), depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateKeyValues(kvs []*commonpb.KeyValue) error {
	for _, kv := range kvs {
		if err := validateAnyValueDepth(kv.GetValue(), 1); err != nil {
			return err
		}
	}
	return nil
}

func validateTraceRequest(req *coltracepb.ExportTraceServiceRequest) (int, error) {
	total := 0
	for _, rs := range req.GetResourceSpans() {
		if err := validateKeyValues(rs.GetResource().GetAttributes()); err != nil {
			return 0, err
		}
		for _, ss := range rs.GetScopeSpans() {
			if err := validateKeyValues(ss.GetScope().GetAttributes()); err != nil {
				return 0, err
			}
			for _, sp := range ss.GetSpans() {
				total++
				if total > maxRequestItems {
					return 0, errTooMany
				}
				if err := validateKeyValues(sp.GetAttributes()); err != nil {
					return 0, err
				}
				for _, ev := range sp.GetEvents() {
					if err := validateKeyValues(ev.GetAttributes()); err != nil {
						return 0, err
					}
				}
				for _, ln := range sp.GetLinks() {
					if err := validateKeyValues(ln.GetAttributes()); err != nil {
						return 0, err
					}
				}
			}
		}
	}
	return total, nil
}

func validateMetricsRequest(req *colmetricspb.ExportMetricsServiceRequest) (int, error) {
	total := 0
	checkExemplars := func(exs []*metricspb.Exemplar) error {
		for _, ex := range exs {
			if err := validateKeyValues(ex.GetFilteredAttributes()); err != nil {
				return err
			}
		}
		return nil
	}
	for _, rm := range req.GetResourceMetrics() {
		if err := validateKeyValues(rm.GetResource().GetAttributes()); err != nil {
			return 0, err
		}
		for _, sm := range rm.GetScopeMetrics() {
			if err := validateKeyValues(sm.GetScope().GetAttributes()); err != nil {
				return 0, err
			}
			for _, m := range sm.GetMetrics() {
				if err := validateKeyValues(m.GetMetadata()); err != nil {
					return 0, err
				}
				switch d := m.Data.(type) {
				case *metricspb.Metric_Gauge:
					for _, dp := range d.Gauge.GetDataPoints() {
						total++
						if total > maxRequestItems {
							return 0, errTooMany
						}
						if err := validateKeyValues(dp.GetAttributes()); err != nil {
							return 0, err
						}
						if err := checkExemplars(dp.GetExemplars()); err != nil {
							return 0, err
						}
					}
				case *metricspb.Metric_Sum:
					for _, dp := range d.Sum.GetDataPoints() {
						total++
						if total > maxRequestItems {
							return 0, errTooMany
						}
						if err := validateKeyValues(dp.GetAttributes()); err != nil {
							return 0, err
						}
						if err := checkExemplars(dp.GetExemplars()); err != nil {
							return 0, err
						}
					}
				case *metricspb.Metric_Histogram:
					for _, dp := range d.Histogram.GetDataPoints() {
						total++
						if total > maxRequestItems {
							return 0, errTooMany
						}
						if err := validateKeyValues(dp.GetAttributes()); err != nil {
							return 0, err
						}
						if err := checkExemplars(dp.GetExemplars()); err != nil {
							return 0, err
						}
					}
				case *metricspb.Metric_ExponentialHistogram:
					for _, dp := range d.ExponentialHistogram.GetDataPoints() {
						total++
						if total > maxRequestItems {
							return 0, errTooMany
						}
						if err := validateKeyValues(dp.GetAttributes()); err != nil {
							return 0, err
						}
						if err := checkExemplars(dp.GetExemplars()); err != nil {
							return 0, err
						}
					}
				case *metricspb.Metric_Summary:
					for _, dp := range d.Summary.GetDataPoints() {
						total++
						if total > maxRequestItems {
							return 0, errTooMany
						}
						if err := validateKeyValues(dp.GetAttributes()); err != nil {
							return 0, err
						}
					}
				}
			}
		}
	}
	return total, nil
}

func validateLogsRequest(req *collogspb.ExportLogsServiceRequest) (int, error) {
	total := 0
	for _, rl := range req.GetResourceLogs() {
		if err := validateKeyValues(rl.GetResource().GetAttributes()); err != nil {
			return 0, err
		}
		for _, sl := range rl.GetScopeLogs() {
			if err := validateKeyValues(sl.GetScope().GetAttributes()); err != nil {
				return 0, err
			}
			for _, lr := range sl.GetLogRecords() {
				total++
				if total > maxRequestItems {
					return 0, errTooMany
				}
				if err := validateAnyValueDepth(lr.GetBody(), 1); err != nil {
					return 0, err
				}
				if err := validateKeyValues(lr.GetAttributes()); err != nil {
					return 0, err
				}
			}
		}
	}
	return total, nil
}

// ---------- Attribute locking & recursive redaction ----------

// truncateUTF8 trims s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	// A slice would keep the whole original alive for as long as the span is retained.
	return strings.Clone(s[:i])
}

func isPythonTraceback(s string) bool {
	return strings.Contains(s, "Traceback (") || strings.Contains(s, `File "`)
}

// truncateTailUTF8 trims s to its final maxBytes without splitting a multi-byte UTF-8 rune.
func truncateTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	i := len(s) - maxBytes
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return strings.Clone(s[i:])
}

// truncateStacktraceUTF8 preserves the tail for Python tracebacks (where innermost raising frames
// appear at the bottom) and the prefix for top-first stack formats (Go, JS, Java).
func truncateStacktraceUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if isPythonTraceback(s) {
		return truncateTailUTF8(s, maxBytes)
	}
	return truncateUTF8(s, maxBytes)
}

func redactString(s string, red *redact.Redactor) (string, bool) {
	if s != "" && red != nil {
		s = red.String(s)
	}
	if len(s) > maxAttrBytes {
		return truncateUTF8(s, maxAttrBytes), true
	}
	return s, false
}

func redactStacktraceString(s string, red *redact.Redactor) (string, bool) {
	if s != "" && red != nil {
		s = red.String(s)
	}
	if len(s) > maxAttrBytes {
		return truncateStacktraceUTF8(s, maxAttrBytes), true
	}
	return s, false
}

func sanitizeAnyValue(v *commonpb.AnyValue, red *redact.Redactor) bool {
	if v == nil {
		return false
	}
	truncated := false
	switch x := v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		s, tr := redactString(x.StringValue, red)
		x.StringValue = s
		truncated = tr
	case *commonpb.AnyValue_IntValue:
		if red != nil {
			raw := strconv.FormatInt(x.IntValue, 10)
			if masked := red.String(raw); masked != raw {
				v.Value = &commonpb.AnyValue_StringValue{StringValue: masked}
			}
		}
	case *commonpb.AnyValue_DoubleValue:
		if red != nil {
			rawG := strconv.FormatFloat(x.DoubleValue, 'g', -1, 64)
			if masked := red.String(rawG); masked != rawG {
				v.Value = &commonpb.AnyValue_StringValue{StringValue: masked}
			} else if rawF := strconv.FormatFloat(x.DoubleValue, 'f', -1, 64); rawF != rawG {
				if masked := red.String(rawF); masked != rawF {
					v.Value = &commonpb.AnyValue_StringValue{StringValue: masked}
				}
			}
		}
	case *commonpb.AnyValue_BytesValue:
		b := x.BytesValue
		if len(b) > 0 && red != nil {
			b = red.Redact(b)
		}
		if len(b) > maxAttrBytes {
			b = b[:maxAttrBytes]
			truncated = true
		}
		x.BytesValue = b
	case *commonpb.AnyValue_ArrayValue:
		if x.ArrayValue != nil {
			for _, item := range x.ArrayValue.GetValues() {
				if sanitizeAnyValue(item, red) {
					truncated = true
				}
			}
		}
	case *commonpb.AnyValue_KvlistValue:
		if x.KvlistValue != nil {
			for _, kv := range x.KvlistValue.GetValues() {
				if kv == nil {
					continue
				}
				if kv.Key != "" {
					k, tr := redactString(kv.Key, red)
					kv.Key = k
					if tr {
						truncated = true
					}
				}
				if sanitizeAnyValue(kv.GetValue(), red) {
					truncated = true
				}
			}
		}
	}
	return truncated
}

func isReservedBerthKey(k string) bool {
	return len(k) >= 6 && strings.EqualFold(k[:6], "berth.")
}

func sanitizeKeyValues(kvs []*commonpb.KeyValue, red *redact.Redactor) ([]*commonpb.KeyValue, bool) {
	truncated := false
	filtered := make([]*commonpb.KeyValue, 0, len(kvs))
	for _, kv := range kvs {
		if kv == nil {
			continue
		}
		if isReservedBerthKey(kv.Key) {
			continue
		}
		if kv.Key != "" {
			k, tr := redactString(kv.Key, red)
			if isReservedBerthKey(k) {
				continue
			}
			kv.Key = k
			if tr {
				truncated = true
			}
		}
		if kv.Key == "exception.stacktrace" {
			if sv, ok := kv.GetValue().GetValue().(*commonpb.AnyValue_StringValue); ok {
				s, tr := redactStacktraceString(sv.StringValue, red)
				sv.StringValue = s
				if tr {
					truncated = true
				}
				filtered = append(filtered, kv)
				continue
			}
		}
		if sanitizeAnyValue(kv.Value, red) {
			truncated = true
		}
		filtered = append(filtered, kv)
	}
	if truncated {
		filtered = upsertBoolAttr(filtered, "berth.truncated", true)
	}
	return filtered, truncated
}

func stringAttr(kvs []*commonpb.KeyValue, key string) string {
	for _, kv := range kvs {
		if kv.GetKey() == key {
			return strings.TrimSpace(kv.GetValue().GetStringValue())
		}
	}
	return ""
}

func upsertStringAttr(kvs []*commonpb.KeyValue, key, val string) []*commonpb.KeyValue {
	for _, kv := range kvs {
		if kv.GetKey() == key {
			kv.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: val}}
			return kvs
		}
	}
	return append(kvs, &commonpb.KeyValue{
		Key:   key,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: val}},
	})
}

func upsertBoolAttr(kvs []*commonpb.KeyValue, key string, val bool) []*commonpb.KeyValue {
	for _, kv := range kvs {
		if kv.GetKey() == key {
			kv.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: val}}
			return kvs
		}
	}
	return append(kvs, &commonpb.KeyValue{
		Key:   key,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: val}},
	})
}

func sanitizeResource(res *resourcepb.Resource, id verifiedIdentity, lockedSvcName string, red *redact.Redactor) {
	// Strip any client-supplied berth.* attributes before writing verified identity,
	// preventing compromised containers from spoofing org/project/service/deployment metadata.
	filtered := make([]*commonpb.KeyValue, 0, len(res.Attributes)+12)
	for _, kv := range res.Attributes {
		if kv == nil {
			continue
		}
		if isReservedBerthKey(kv.Key) {
			continue
		}
		if kv.Key == "service.instance.id" && id.InstanceID != "" {
			continue
		}
		if kv.Key == "service.name" && lockedSvcName != "" {
			continue
		}
		filtered = append(filtered, kv)
	}
	filtered, _ = sanitizeKeyValues(filtered, red)

	setIf := func(k, v string) {
		if v != "" {
			filtered = upsertStringAttr(filtered, k, v)
		}
	}
	setIf("berth.org", id.OrgID)
	setIf("berth.org.slug", id.OrgSlug)
	setIf("berth.project", id.ProjectID)
	setIf("berth.project.name", id.ProjectSlug)
	setIf("berth.environment", id.EnvID)
	setIf("berth.environment.name", id.EnvName)
	setIf("berth.service", id.ServiceID)
	setIf("berth.deployment", id.DeploymentID)
	setIf("berth.instance", id.InstanceID)
	setIf("berth.node", id.NodeID)
	setIf("service.instance.id", id.InstanceID)
	if lockedSvcName != "" {
		filtered = upsertStringAttr(filtered, "service.name", lockedSvcName)
	}
	res.Attributes = filtered
}

func sanitizeScope(sc *commonpb.InstrumentationScope, red *redact.Redactor) {
	if sc == nil {
		return
	}
	if sc.Name != "" {
		sc.Name, _ = redactString(sc.Name, red)
	}
	if sc.Version != "" {
		sc.Version, _ = redactString(sc.Version, red)
	}
	sc.Attributes, _ = sanitizeKeyValues(sc.Attributes, red)
}

func sanitizeSpan(sp *tracepb.Span, red *redact.Redactor) {
	if sp == nil {
		return
	}
	truncated := false
	if sp.Name != "" {
		name, tr := redactString(sp.Name, red)
		sp.Name = name
		if tr {
			truncated = true
		}
	}
	if sp.TraceState != "" {
		ts, tr := redactString(sp.TraceState, red)
		sp.TraceState = ts
		if tr {
			truncated = true
		}
	}
	var attrTrunc bool
	sp.Attributes, attrTrunc = sanitizeKeyValues(sp.Attributes, red)
	if attrTrunc {
		truncated = true
	}
	if sp.Status != nil && sp.Status.Message != "" {
		msg, tr := redactString(sp.Status.Message, red)
		sp.Status.Message = msg
		if tr {
			truncated = true
		}
	}
	if truncated {
		sp.Attributes = upsertBoolAttr(sp.Attributes, "berth.truncated", true)
	}
	for _, ev := range sp.Events {
		if ev == nil {
			continue
		}
		if ev.Name != "" {
			ev.Name, _ = redactString(ev.Name, red)
		}
		ev.Attributes, _ = sanitizeKeyValues(ev.Attributes, red)
	}
	for _, ln := range sp.Links {
		if ln == nil {
			continue
		}
		if ln.TraceState != "" {
			ln.TraceState, _ = redactString(ln.TraceState, red)
		}
		ln.Attributes, _ = sanitizeKeyValues(ln.Attributes, red)
	}
}

func sanitizeLogRecord(lr *logspb.LogRecord, red *redact.Redactor) {
	if lr == nil {
		return
	}
	if lr.SeverityText != "" {
		lr.SeverityText, _ = redactString(lr.SeverityText, red)
	}
	if lr.EventName != "" {
		lr.EventName, _ = redactString(lr.EventName, red)
	}
	bodyTrunc := sanitizeAnyValue(lr.Body, red)
	lr.Attributes, _ = sanitizeKeyValues(lr.Attributes, red)
	if bodyTrunc {
		lr.Attributes = upsertBoolAttr(lr.Attributes, "berth.truncated", true)
	}
}

func sanitizeMetric(m *metricspb.Metric, red *redact.Redactor) {
	if m == nil {
		return
	}
	if m.Name != "" {
		m.Name, _ = redactString(m.Name, red)
	}
	if m.Unit != "" {
		m.Unit, _ = redactString(m.Unit, red)
	}
	if m.Description != "" {
		m.Description, _ = redactString(m.Description, red)
	}
	m.Metadata, _ = sanitizeKeyValues(m.Metadata, red)
	sanitizeExemplars := func(exs []*metricspb.Exemplar) {
		for _, ex := range exs {
			if ex == nil {
				continue
			}
			ex.FilteredAttributes, _ = sanitizeKeyValues(ex.FilteredAttributes, red)
		}
	}
	switch d := m.Data.(type) {
	case *metricspb.Metric_Gauge:
		for _, dp := range d.Gauge.GetDataPoints() {
			dp.Attributes, _ = sanitizeKeyValues(dp.Attributes, red)
			sanitizeExemplars(dp.Exemplars)
		}
	case *metricspb.Metric_Sum:
		for _, dp := range d.Sum.GetDataPoints() {
			dp.Attributes, _ = sanitizeKeyValues(dp.Attributes, red)
			sanitizeExemplars(dp.Exemplars)
		}
	case *metricspb.Metric_Histogram:
		for _, dp := range d.Histogram.GetDataPoints() {
			dp.Attributes, _ = sanitizeKeyValues(dp.Attributes, red)
			sanitizeExemplars(dp.Exemplars)
		}
	case *metricspb.Metric_ExponentialHistogram:
		for _, dp := range d.ExponentialHistogram.GetDataPoints() {
			dp.Attributes, _ = sanitizeKeyValues(dp.Attributes, red)
			sanitizeExemplars(dp.Exemplars)
		}
	case *metricspb.Metric_Summary:
		for _, dp := range d.Summary.GetDataPoints() {
			dp.Attributes, _ = sanitizeKeyValues(dp.Attributes, red)
		}
	}
}
