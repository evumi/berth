package otel

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/moehooks"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/otelstore"
)

// Compile-time check: *otelstore.Store satisfies TelemetryStore directly.
var _ TelemetryStore = (*otelstore.Store)(nil)

type fakeBox struct{}

func (fakeBox) SealOrgSecret(_ context.Context, org, purpose, id string, v []byte) ([]byte, []byte, error) {
	return append([]byte(org+"|"+purpose+"|"+id+"|"), v...), []byte("nonce"), nil
}

func (fakeBox) OpenOrgSecret(_ context.Context, org, purpose, id string, c, _ []byte) ([]byte, error) {
	p := []byte(org + "|" + purpose + "|" + id + "|")
	if !bytes.HasPrefix(c, p) {
		return nil, errors.New("aad mismatch")
	}
	return c[len(p):], nil
}

type fakeAgents struct {
	mu        sync.Mutex
	connected map[string]bool
	hb        map[string]*agentpb.Heartbeat
	sent      map[string][]*agentpb.PanelMessage
}

func newFakeAgents() *fakeAgents {
	return &fakeAgents{
		connected: map[string]bool{},
		hb:        map[string]*agentpb.Heartbeat{},
		sent:      map[string][]*agentpb.PanelMessage{},
	}
}

func (f *fakeAgents) Connected(node string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[node]
}

func (f *fakeAgents) Send(_ context.Context, node string, msg *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent[node] = append(f.sent[node], msg)
	return &agentpb.CommandResult{RequestId: msg.GetRequestId(), Ok: true}, nil
}

func (f *fakeAgents) LastHeartbeat(node string) (*agentpb.Heartbeat, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hb[node]
	return h, ok
}

type fakeTelemetry struct {
	mu              sync.Mutex
	ingestedSlug    map[string]string
	buckets         []otelwire.REDBucket
	traces          []otelwire.TraceBundle
	totalBytes      int64
	totalBytesByOrg map[string]int64
	redBySvc        map[string]*core.OTelREDSummary
	detailByID      map[string]*core.OTelTraceDetail
	pruned          []string
	deleted         []string
}

func newFakeTelemetry() *fakeTelemetry {
	return &fakeTelemetry{
		ingestedSlug:    map[string]string{},
		totalBytesByOrg: map[string]int64{},
		redBySvc:        map[string]*core.OTelREDSummary{},
		detailByID:      map[string]*core.OTelTraceDetail{},
	}
}

func (f *fakeTelemetry) IngestBatch(_ context.Context, orgID, orgSlug, _ string, buckets []otelwire.REDBucket, traces []otelwire.TraceBundle, _ time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ingestedSlug[orgID] = orgSlug
	f.buckets = append(f.buckets, buckets...)
	f.traces = append(f.traces, traces...)
	return 0, nil
}

func (f *fakeTelemetry) QueryRED(_ context.Context, _, _, serviceID, envID string, from, to time.Time) (*core.OTelREDSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.redBySvc[serviceID+":"+envID]; ok {
		return s, nil
	}
	return &core.OTelREDSummary{From: from, To: to, Series: []core.OTelREDPoint{}, Operations: []core.OTelOperationStats{}}, nil
}

func (f *fakeTelemetry) QueryTraces(_ context.Context, _, _ string, _ TraceFilter) ([]core.OTelTraceSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]core.OTelTraceSummary, 0, len(f.traces))
	for _, tr := range f.traces {
		out = append(out, core.OTelTraceSummary{
			TraceID: tr.TraceID, ServiceID: tr.ServiceID, EnvironmentID: tr.EnvironmentID,
			RootSpanName: tr.RootSpanName, Status: tr.Status, ErrorType: tr.ErrorType, ErrorMessage: tr.ErrorMessage,
		})
	}
	return out, nil
}

func (f *fakeTelemetry) GetTrace(_ context.Context, _, _, traceID string) (*core.OTelTraceDetail, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.detailByID[traceID]
	if !ok {
		return nil, core.ErrNotFound
	}
	cp := *d
	return &cp, nil
}

func (f *fakeTelemetry) QueryServiceMap(_ context.Context, _, _ string, _ []string, _ string, _, _ time.Time) ([]core.OTelServiceMapEdge, error) {
	return []core.OTelServiceMapEdge{{SourceServiceID: "svc_web", TargetServiceID: "svc_api", Calls: 42}}, nil
}

func (f *fakeTelemetry) QueryErrors(_ context.Context, _, _ string, _ ErrorFilter) (*core.OTelErrorIssueList, error) {
	return &core.OTelErrorIssueList{Items: []core.OTelErrorIssue{}}, nil
}

func (f *fakeTelemetry) GetErrorIssue(_ context.Context, _, _, _ string) (*core.OTelErrorIssueDetail, error) {
	return nil, core.ErrNotFound
}

func (f *fakeTelemetry) UpdateErrorIssue(_ context.Context, _, _, _ string, _ ErrorUpdate) (*core.OTelErrorIssueDetail, error) {
	return nil, core.ErrNotFound
}

func (f *fakeTelemetry) DeleteErrorIssue(_ context.Context, _, _, _ string) (string, error) {
	return "", core.ErrNotFound
}

func (f *fakeTelemetry) QueryRecentNewErrors(_ context.Context, _, _, _, _ string, _ time.Time) ([]otelstore.RecentErrorIssue, error) {
	return nil, nil
}

func (f *fakeTelemetry) QueryErrorIssuesByIDs(_ context.Context, _, _ string, _ []string) (map[string]otelstore.RecentErrorIssue, error) {
	return map[string]otelstore.RecentErrorIssue{}, nil
}

func (f *fakeTelemetry) QueryErrorSpike(_ context.Context, _, _, _, _ string, _, _ time.Time) (otelstore.ErrorSpikeSummary, error) {
	return otelstore.ErrorSpikeSummary{}, nil
}

func (f *fakeTelemetry) IngestExternalErrors(_ context.Context, _, _ string, events []otelstore.ExternalErrorInput, _ time.Time) (int, error) {
	return len(events), nil
}

func (f *fakeTelemetry) PutSourceMap(_ context.Context, _, _, serviceID, release, deploymentID, filePath, uploadedBy string, rawMap []byte, now time.Time) (*core.OTelSourceMapMeta, error) {
	return &core.OTelSourceMapMeta{ID: "smap_fake", ServiceID: serviceID, Release: release, DeploymentID: deploymentID, FilePath: filePath, SizeBytes: int64(len(rawMap)), UploadedBy: uploadedBy, CreatedAt: now}, nil
}

func (f *fakeTelemetry) ListSourceMaps(_ context.Context, _, _, _, _ string) ([]core.OTelSourceMapMeta, error) {
	return []core.OTelSourceMapMeta{}, nil
}

func (f *fakeTelemetry) DeleteSourceMap(_ context.Context, _, _, _, _ string) error {
	return nil
}

func (f *fakeTelemetry) LookupSourceMap(_ context.Context, _, _, _ string, _ []string, _ string) (*otelstore.SourceMap, error) {
	return nil, nil
}

func (f *fakeTelemetry) OrgUsage(_ context.Context, orgID, orgSlug string, maxBytes int64, retentionDays int) (core.OTelOrgStorageUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := f.totalBytes
	if v, ok := f.totalBytesByOrg[orgID]; ok {
		total = v
	}
	return core.OTelOrgStorageUsage{OrgID: orgID, OrgSlug: orgSlug, TotalBytes: total, MaxBytes: maxBytes, RetentionDays: retentionDays}, nil
}

func (f *fakeTelemetry) AllOrgUsage(_ context.Context, _ map[string]string, maxBytes int64, retentionDays int) ([]core.OTelOrgStorageUsage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []core.OTelOrgStorageUsage{{OrgID: "org_a", OrgSlug: "acmeinc", TotalBytes: f.totalBytes, MaxBytes: maxBytes, RetentionDays: retentionDays}}, nil
}

func (f *fakeTelemetry) PruneOrg(_ context.Context, _, orgSlug string, _ int, _ int64, _ time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruned = append(f.pruned, orgSlug)
	return 0, nil
}

func (f *fakeTelemetry) DeleteOrg(_ context.Context, orgSlug string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, orgSlug)
	return nil
}

type fakeMoe struct {
	fn func(ctx context.Context, kind, source string, input json.RawMessage) (json.RawMessage, error)
}

func (f fakeMoe) Execute(ctx context.Context, kind, source string, input json.RawMessage) (json.RawMessage, error) {
	return f.fn(ctx, kind, source, input)
}

type testFixture struct {
	st   *memstore.Store
	ag   *fakeAgents
	tel  *fakeTelemetry
	now  time.Time
	orgA string
	orgB string
	prjA string
	envA string
	svcA *core.Service
	svcB *core.Service
}

func newFixture(t *testing.T) *testFixture {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "acmeinc", Name: "Acme"}, "usr_a", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org_b", Slug: "betaorg", Name: "Beta"}, "usr_b", nil); err != nil {
		t.Fatal(err)
	}
	envA, err := st.Org("org_a").CreateProject(ctx, &core.Project{ID: "prj_a", Slug: "shop", Name: "Shop"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Org("org_a").SetProjectCapability(ctx, "prj_a", core.CapabilityOTel, true, "usr_a", now); err != nil {
		t.Fatal(err)
	}
	svcA := &core.Service{ID: "svc_a", ProjectID: "prj_a", Slug: "api", Name: "API", Port: 8080, Source: core.Source{Type: core.SourceImage, Image: "app:1"}}
	if err := st.Org("org_a").CreateService(ctx, svcA); err != nil {
		t.Fatal(err)
	}
	envB, err := st.Org("org_b").CreateProject(ctx, &core.Project{ID: "prj_b", Slug: "bprj", Name: "BPrj"})
	if err != nil {
		t.Fatal(err)
	}
	_ = envB
	svcB := &core.Service{ID: "svc_b", ProjectID: "prj_b", Slug: "collector", Name: "Collector", Port: 4318, Source: core.Source{Type: core.SourceImage, Image: "otel:1"}}
	if err := st.Org("org_b").CreateService(ctx, svcB); err != nil {
		t.Fatal(err)
	}

	return &testFixture{
		st:   st,
		ag:   newFakeAgents(),
		tel:  newFakeTelemetry(),
		now:  now,
		orgA: "org_a",
		orgB: "org_b",
		prjA: "prj_a",
		envA: envA.ID,
		svcA: svcA,
		svcB: svcB,
	}
}

func TestDestinationCRUDValidationSSRFAndSameOriginGuard(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)

	// Fake DNS resolver: public.example -> 93.184.216.34; private.example -> 10.0.0.5; other.example -> 93.184.216.35.
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		switch host {
		case "public.example", "otlp.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		case "other.example":
			return []netip.Addr{netip.MustParseAddr("93.184.216.35")}, nil
		case "private.example":
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		case "mesh.example":
			return []netip.Addr{netip.MustParseAddr("100.64.0.10")}, nil
		default:
			return nil, errors.New("nxdomain")
		}
	}

	m := New(Config{
		Store:      fx.st,
		Telemetry:  fx.tel,
		Agents:     fx.ag,
		Box:        fakeBox{},
		LookupIP:   lookup,
		LocalAddrs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("198.51.100.9")} },
		Now:        func() time.Time { return fx.now },
		Log:        slog.New(slog.DiscardHandler),
	})
	osA := fx.st.Org(fx.orgA)

	// Reject trailing /v1/traces, non-https, SSRF private/mesh IPs, bad trace_url_template.
	badCases := []struct {
		name  string
		in    DestinationInput
		field string
		substr string
	}{
		{
			name:   "trailing v1/traces",
			in:     DestinationInput{Name: "d", Endpoint: "https://public.example/v1/traces"},
			field:  "endpoint",
			substr: "/v1/traces",
		},
		{
			name:   "http scheme",
			in:     DestinationInput{Name: "d", Endpoint: "http://public.example"},
			field:  "endpoint",
			substr: "https://",
		},
		{
			name:   "private ip ssrf",
			in:     DestinationInput{Name: "d", Endpoint: "https://private.example"},
			field:  "endpoint",
			substr: "private",
		},
		{
			name:   "mesh ip ssrf",
			in:     DestinationInput{Name: "d", Endpoint: "https://mesh.example"},
			field:  "endpoint",
			substr: "mesh",
		},
		{
			name:   "javascript trace template",
			in:     DestinationInput{Name: "d", Endpoint: "https://public.example", TraceURLTemplate: "javascript:alert(1)"},
			field:  "trace_url_template",
			substr: "https://",
		},
		{
			name:   "reserved header",
			in:     DestinationInput{Name: "d", Endpoint: "https://public.example", Headers: []HeaderInput{{Name: "X-Berth-Org", Value: new("hack")}}},
			field:  "headers[0].name",
			substr: "reserved",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.Create(ctx, osA, tc.in, "usr_a")
			var ie *InputError
			if !errors.As(err, &ie) || ie.Field != tc.field || !strings.Contains(ie.Message, tc.substr) {
				t.Fatalf("got %v, want InputError(%s, %q)", err, tc.field, tc.substr)
			}
		})
	}

	// Cross-org service destination returns ErrNotFound (Hard Rule #2).
	if _, err := m.Create(ctx, osA, DestinationInput{
		Name:            "hijack",
		TargetType:      core.OTelTargetService,
		TargetServiceID: fx.svcB.ID,
		TargetPort:      4318,
	}, "usr_a"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org target_service_id: got %v, want ErrNotFound", err)
	}

	// Create valid external destination with secret header & trace_url_template.
	created, err := m.Create(ctx, osA, DestinationInput{
		Name:             "Axiom",
		TargetType:       core.OTelTargetExternal,
		Protocol:         core.OTelProtocolHTTP,
		Endpoint:         "https://public.example/otlp",
		Headers:          []HeaderInput{{Name: "Authorization", Value: new("Bearer super-secret-token-1234")}},
		Signals:          []string{"traces", "metrics"},
		ProjectIDs:       []string{fx.prjA},
		TraceURLTemplate: "https://app.axiom.co/traces/{{trace_id}}",
	}, "usr_a")
	if err != nil {
		t.Fatal(err)
	}
	if len(created.Headers) != 1 || created.Headers[0].Last4 != "1234" {
		t.Fatalf("headers metadata = %+v", created.Headers)
	}

	// Same-origin update keeping Value==nil succeeds and preserves secret.
	updated, err := m.Update(ctx, osA, created.ID, DestinationInput{
		Name:             "Axiom Prod",
		TargetType:       core.OTelTargetExternal,
		Protocol:         core.OTelProtocolHTTP,
		Endpoint:         "https://public.example/otlp-v2",
		Headers:          []HeaderInput{{Name: "Authorization", Value: nil}},
		Signals:          []string{"traces"},
		ProjectIDs:       []string{fx.prjA},
		TraceURLTemplate: "https://app.axiom.co/traces/{{trace_id}}",
	})
	if err != nil {
		t.Fatalf("same-origin update failed: %v", err)
	}
	if updated.Name != "Axiom Prod" || len(updated.Headers) != 1 || updated.Headers[0].Last4 != "1234" {
		t.Fatalf("updated = %+v", updated)
	}

	// Changing host with Value==nil MUST be refused with 422!
	_, err = m.Update(ctx, osA, created.ID, DestinationInput{
		Name:       "Axiom Prod",
		TargetType: core.OTelTargetExternal,
		Protocol:   core.OTelProtocolHTTP,
		Endpoint:   "https://other.example/otlp",
		Headers:    []HeaderInput{{Name: "Authorization", Value: nil}},
		Signals:    []string{"traces"},
	})
	var ie *InputError
	if !errors.As(err, &ie) || !strings.Contains(ie.Message, "re-enter header values") {
		t.Fatalf("changed host with nil header value: got %v", err)
	}

	// Changing protocol with Value==nil MUST also be refused!
	_, err = m.Update(ctx, osA, created.ID, DestinationInput{
		Name:       "Axiom Prod",
		TargetType: core.OTelTargetExternal,
		Protocol:   core.OTelProtocolGRPC,
		Endpoint:   "https://public.example:443",
		Headers:    []HeaderInput{{Name: "Authorization", Value: nil}},
		Signals:    []string{"traces"},
	})
	if !errors.As(err, &ie) || !strings.Contains(ie.Message, "re-enter header values") {
		t.Fatalf("changed protocol with nil header value: got %v", err)
	}

	// Same-org service destination validation (C1): only primary port or ExtraPorts allowed;
	// arbitrary unexposed ports and platform services are rejected!
	svcLGTM := &core.Service{
		ID: "svc_lgtm", ProjectID: fx.prjA, Slug: "otel-lgtm", Name: "LGTM",
		Port: 3000, ExtraPorts: []int{4317, 4318},
		Source: core.Source{Type: core.SourceImage, Image: "grafana/otel-lgtm:0.11.4"},
	}
	if err := osA.CreateService(ctx, svcLGTM); err != nil {
		t.Fatal(err)
	}
	svcPlatform := &core.Service{
		ID: "svc_plat", ProjectID: fx.prjA, Slug: "valkey", Name: "Valkey", Platform: "valkey",
		Port: 6379, Source: core.Source{Type: core.SourceImage, Image: "valkey:8"},
	}
	if err := osA.CreateService(ctx, svcPlatform); err != nil {
		t.Fatal(err)
	}

	// Platform service rejected with ErrNotFound.
	if _, err := m.Create(ctx, osA, DestinationInput{
		Name: "Platform", TargetType: core.OTelTargetService, TargetServiceID: svcPlatform.ID, TargetPort: 6379,
	}, "usr_a"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("platform target_service_id: got %v, want ErrNotFound", err)
	}
	// Arbitrary unexposed port rejected on Create with InputError("target_port").
	if _, err := m.Create(ctx, osA, DestinationInput{
		Name: "Unexposed", TargetType: core.OTelTargetService, TargetServiceID: svcLGTM.ID, TargetPort: 9999,
	}, "usr_a"); !errors.As(err, &ie) || ie.Field != "target_port" {
		t.Fatalf("unexposed port on Create: got %v, want InputError(target_port)", err)
	}

	// Valid exposed extra port succeeds, and changing to another exposed port with nil header is refused by credential guard.
	svcDest, err := m.Create(ctx, osA, DestinationInput{
		Name:            "Local LGTM",
		TargetType:      core.OTelTargetService,
		Protocol:        core.OTelProtocolHTTP,
		TargetServiceID: svcLGTM.ID,
		TargetPort:      4318,
		Headers:         []HeaderInput{{Name: "X-Token", Value: new("secret-9999")}},
	}, "usr_a")
	if err != nil {
		t.Fatal(err)
	}
	// Unexposed port rejected on Update too.
	if _, err := m.Update(ctx, osA, svcDest.ID, DestinationInput{
		Name:            "Local LGTM",
		TargetType:      core.OTelTargetService,
		Protocol:        core.OTelProtocolHTTP,
		TargetServiceID: svcLGTM.ID,
		TargetPort:      4319,
		Headers:         []HeaderInput{{Name: "X-Token", Value: new("secret-9999")}},
	}); !errors.As(err, &ie) || ie.Field != "target_port" {
		t.Fatalf("unexposed port on Update: got %v, want InputError(target_port)", err)
	}
	// Changing to another exposed port (4317) with nil header is refused by same-destination guard.
	_, err = m.Update(ctx, osA, svcDest.ID, DestinationInput{
		Name:            "Local LGTM",
		TargetType:      core.OTelTargetService,
		Protocol:        core.OTelProtocolHTTP,
		TargetServiceID: svcLGTM.ID,
		TargetPort:      4317,
		Headers:         []HeaderInput{{Name: "X-Token", Value: nil}},
	})
	if !errors.As(err, &ie) || !strings.Contains(ie.Message, "re-enter header values") {
		t.Fatalf("changed service port with nil header value: got %v", err)
	}

	// TraceDetail populates ExternalURL from matching destination's trace_url_template.
	tid := "0123456789abcdef0123456789abcdef"
	fx.tel.detailByID[tid] = &core.OTelTraceDetail{
		TraceID: tid,
		Spans:   []core.OTelSpan{{TraceID: tid, SpanID: "0123456789abcdef", ServiceID: fx.svcA.ID}},
	}
	det, err := m.TraceDetail(ctx, fx.orgA, tid)
	if err != nil {
		t.Fatal(err)
	}
	if det.ExternalURL != "https://app.axiom.co/traces/"+tid {
		t.Fatalf("ExternalURL = %q", det.ExternalURL)
	}
}

func TestDestinationTestProbe(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)

	var gotPath, gotAuth string
	var gotReq coltracepb.ExportTraceServiceRequest
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		raw, _ := io.ReadAll(zr)
		_ = proto.Unmarshal(raw, &gotReq)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())

	m := New(Config{
		Store:        fx.st,
		Box:          fakeBox{},
		AllowPrivate: true,
		RootCAs:      pool,
		Now:          func() time.Time { return fx.now },
		Log:          slog.New(slog.DiscardHandler),
	})
	osA := fx.st.Org(fx.orgA)
	v, err := m.Create(ctx, osA, DestinationInput{
		Name:     "Probe",
		Endpoint: srv.URL,
		Headers:  []HeaderInput{{Name: "Authorization", Value: new("Bearer probe-key")}},
		Signals:  []string{"traces"},
	}, "usr_a")
	if err != nil {
		t.Fatal(err)
	}
	res, err := m.Test(ctx, osA, v.ID)
	if err != nil || !res.OK || res.StatusCode != 200 {
		t.Fatalf("Test = %+v %v", res, err)
	}
	if gotPath != "/v1/traces" || gotAuth != "Bearer probe-key" || len(gotReq.ResourceSpans) != 1 {
		t.Fatalf("probe received path=%q auth=%q spans=%d", gotPath, gotAuth, len(gotReq.ResourceSpans))
	}
}

func makeTestScript(id, projectID, kind, name, source string) *core.ScriptVersion {
	sum := sha256.Sum256([]byte(source))
	return &core.ScriptVersion{
		ID:        id,
		ProjectID: projectID,
		Kind:      kind,
		Name:      name,
		Source:    source,
		SHA256:    hex.EncodeToString(sum[:]),
	}
}

func TestHandleBatchClockSkewCanonicalSlugAndCap(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	fx.tel.totalBytesByOrg[fx.orgA] = 95 << 20 // >= 90% triggers async prune, still under 100 MB cap

	m := New(Config{
		Store:     fx.st,
		Telemetry: fx.tel,
		Now:       func() time.Time { return fx.now },
		Log:       slog.New(slog.DiscardHandler),
	})

	compress := func(v any) []byte {
		b, _ := json.Marshal(v)
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(b)
		_ = zw.Close()
		return buf.Bytes()
	}

	// Build a batch containing:
	// - one valid bucket with FORGED org_slug "../etc"
	// - one bucket 10 minutes in the future (dropped by clock skew guard)
	// - one bucket 120 days old (dropped by 90d retention guard)
	// - one valid trace
	// - one future trace (dropped)
	ub := otelwire.UplinkBatch{
		Version:         1,
		NodeID:          "nod_1",
		GeneratedAtUnix: fx.now.Unix(),
		REDBuckets: []otelwire.REDBucket{
			{OrgID: fx.orgA, OrgSlug: "../etc", ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, BucketUnix: fx.now.Add(-time.Minute).Unix(), Operation: "GET /ok", Requests: 10},
			{OrgID: fx.orgA, OrgSlug: "acmeinc", ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, BucketUnix: fx.now.Add(10 * time.Minute).Unix(), Operation: "FUTURE", Requests: 1},
			{OrgID: fx.orgA, OrgSlug: "acmeinc", ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, BucketUnix: fx.now.Add(-120 * 24 * time.Hour).Unix(), Operation: "ANCIENT", Requests: 1},
		},
		Traces: []otelwire.TraceBundle{
			{OrgID: fx.orgA, OrgSlug: "../evil", ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, TraceID: "0123456789abcdef0123456789abcdef", StartedAtNS: fx.now.Add(-time.Second).UnixNano(), RootSpanName: "GET /ok", Status: "ok"},
			{OrgID: fx.orgA, OrgSlug: "acmeinc", ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, TraceID: "abcdef0123456789abcdef0123456789", StartedAtNS: fx.now.Add(10 * time.Minute).UnixNano(), RootSpanName: "FUTURE", Status: "ok"},
		},
	}
	ack := m.HandleBatch(ctx, "nod_1", &agentpb.OtelTelemetryBatch{
		BatchId:     "nod_1:1",
		NodeId:      "nod_1",
		GzipPayload: compress(ub),
	})
	if !ack.GetAccepted() || ack.GetBatchId() != "nod_1:1" || ack.GetThrottleMs() != 0 {
		t.Fatalf("ack = %+v", ack)
	}
	if fx.tel.ingestedSlug[fx.orgA] != "acmeinc" {
		t.Fatalf("canonical slug not enforced: %q", fx.tel.ingestedSlug[fx.orgA])
	}
	if len(fx.tel.buckets) != 1 || fx.tel.buckets[0].Operation != "GET /ok" || fx.tel.buckets[0].OrgSlug != "acmeinc" {
		t.Fatalf("buckets = %+v", fx.tel.buckets)
	}
	if len(fx.tel.traces) != 1 || fx.tel.traces[0].RootSpanName != "GET /ok" || fx.tel.traces[0].OrgSlug != "acmeinc" {
		t.Fatalf("traces = %+v", fx.tel.traces)
	}
	// Async prune was scheduled for orgA (>= 90%).
	select {
	case req := <-m.pruneCh:
		if req.orgID != fx.orgA {
			t.Fatalf("unexpected prune req = %+v", req)
		}
	default:
		t.Fatal("expected async prune scheduled at 95 MB")
	}

	// Per-org storage cap: orgA over 100 MB cap drops ONLY orgA's traces & schedules prune,
	// while orgB in the same batch is ingested normally with Accepted=true and ThrottleMs=0!
	fx.tel.totalBytesByOrg[fx.orgA] = 105 << 20
	fx.tel.totalBytesByOrg[fx.orgB] = 10 << 20
	ubMulti := otelwire.UplinkBatch{
		Version:         1,
		NodeID:          "nod_1",
		GeneratedAtUnix: fx.now.Unix(),
		REDBuckets: []otelwire.REDBucket{
			{OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, BucketUnix: fx.now.Unix(), Operation: "DROPPED_A", Requests: 99},
			{OrgID: fx.orgB, ServiceID: fx.svcB.ID, EnvironmentID: "env_b", BucketUnix: fx.now.Unix(), Operation: "KEPT_B", Requests: 5},
		},
		Traces: []otelwire.TraceBundle{
			{OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, TraceID: "11111111111111111111111111111111", StartedAtNS: fx.now.UnixNano(), RootSpanName: "DROPPED_A", Status: "ok"},
			{OrgID: fx.orgB, ServiceID: fx.svcB.ID, EnvironmentID: "env_b", TraceID: "22222222222222222222222222222222", StartedAtNS: fx.now.UnixNano(), RootSpanName: "KEPT_B", Status: "ok"},
		},
	}
	ackMulti := m.HandleBatch(ctx, "nod_1", &agentpb.OtelTelemetryBatch{
		BatchId:     "nod_1:2",
		NodeId:      "nod_1",
		GzipPayload: compress(ubMulti),
	})
	if !ackMulti.GetAccepted() || ackMulti.GetThrottleMs() != 0 {
		t.Fatalf("over-cap multi-org ack = %+v, want Accepted=true ThrottleMs=0", ackMulti)
	}
	ops := map[string]string{}
	for _, b := range fx.tel.buckets[1:] {
		ops[b.Operation] = b.OrgSlug
	}
	if len(ops) != 2 || ops["KEPT_B"] != "betaorg" || ops["DROPPED_A"] != "acmeinc" {
		t.Fatalf("expected RED of both orgs: buckets = %+v", fx.tel.buckets)
	}
	if len(fx.tel.traces) != 2 || fx.tel.traces[1].RootSpanName != "KEPT_B" {
		t.Fatalf("expected only orgB trace ingested: traces = %+v", fx.tel.traces)
	}
	select {
	case req := <-m.pruneCh:
		if req.orgID != fx.orgA {
			t.Fatalf("unexpected prune req = %+v", req)
		}
	default:
		t.Fatal("expected async prune scheduled for over-cap orgA")
	}

	// Verify 4 MiB decompressed bomb cap is rejected without crashing or ingesting.
	var bomb bytes.Buffer
	zw := gzip.NewWriter(&bomb)
	_, _ = zw.Write(bytes.Repeat([]byte("A"), maxDecompressedBatchBytes+1024))
	_ = zw.Close()
	ackBomb := m.HandleBatch(ctx, "nod_1", &agentpb.OtelTelemetryBatch{BatchId: "nod_1:bomb", GzipPayload: bomb.Bytes()})
	if !ackBomb.GetAccepted() || len(fx.tel.buckets) != 3 {
		t.Fatalf("bomb handling: ack=%+v buckets=%d", ackBomb, len(fx.tel.buckets))
	}
}

func TestDynamicSamplingFallbackAndOverview(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)

	// Create real ScriptVersion entries (valid + wrong-kind + wrong-project) for C4.
	const sampleSrc = `export default function(in) { return { traces_sampler_ratio: 0.42, slow_threshold_ms: 250, store_normal_ratio: 0.5 }; }`
	const errGroupSrc = `export default function(in) { return { fingerprint: "fp-1", label: "Timeout" }; }`
	if err := fx.st.Org(fx.orgA).CreateScriptVersion(ctx, makeTestScript("jsv_samp_1", fx.prjA, "otel_sampling", "samp", sampleSrc)); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.Org(fx.orgA).CreateScriptVersion(ctx, makeTestScript("jsv_eg_1", fx.prjA, "otel_error_group", "eg", errGroupSrc)); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.Org(fx.orgA).CreateScriptVersion(ctx, makeTestScript("jsv_wrong_kind", fx.prjA, "otel_alert", "wrong", `export default () => ({})`)); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.Org(fx.orgA).CreateProject(ctx, &core.Project{ID: "prj_other", Slug: "other", Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.Org(fx.orgA).CreateScriptVersion(ctx, makeTestScript("jsv_wrong_proj", "prj_other", "otel_sampling", "other-proj", sampleSrc)); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.Org(fx.orgA).CreateScriptVersion(ctx, makeTestScript("jsv_eg_wrong_proj", "prj_other", "otel_error_group", "other-eg", errGroupSrc)); err != nil {
		t.Fatal(err)
	}

	// Also add a database service to prjA to verify ProjectOverview skips core.SourceDatabase!
	svcDB := &core.Service{
		ID: "svc_pg", ProjectID: fx.prjA, Slug: "postgres", Name: "Postgres", Port: 5432,
		Source: core.Source{Type: core.SourceDatabase},
	}
	if err := fx.st.Org(fx.orgA).CreateService(ctx, svcDB); err != nil {
		t.Fatal(err)
	}

	// Enable service sampling script using ScriptVersion ID.
	fx.svcA.OTel = &core.ServiceOTel{
		Mode:             core.OTelModeAuto,
		SamplingScript:   "jsv_samp_1",
		ErrorGroupScript: "jsv_eg_1",
	}
	if err := fx.st.Org(fx.orgA).UpdateService(ctx, fx.svcA); err != nil {
		t.Fatal(err)
	}

	shouldFail := false
	var lastSource string
	moe := fakeMoe{fn: func(_ context.Context, kind, source string, _ json.RawMessage) (json.RawMessage, error) {
		if kind != "otel_sampling" {
			return nil, errors.New("unexpected kind")
		}
		lastSource = source
		if shouldFail {
			return nil, errors.New("timeout")
		}
		return json.RawMessage(`{"traces_sampler_ratio":0.42,"slow_threshold_ms":250,"store_normal_ratio":0.5}`), nil
	}}

	m := New(Config{
		Store:     fx.st,
		Telemetry: fx.tel,
		Agents:    fx.ag,
		Box:       fakeBox{},
		Moe:       moe,
		Now:       func() time.Time { return fx.now },
		Log:       slog.New(slog.DiscardHandler),
	})
	p := core.DefaultOTelPlatform()
	p.Enabled = true
	if err := m.PutSettings(ctx, p); err != nil {
		t.Fatal(err)
	}

	m.RefreshDynamicSampling(ctx)
	if lastSource != sampleSrc {
		t.Fatalf("RefreshDynamicSampling passed source %q, want %q", lastSource, sampleSrc)
	}
	env, _ := fx.st.Org(fx.orgA).Environment(ctx, fx.envA)
	spec, envVars, err := m.DeployOTel(ctx, fx.st.Org(fx.orgA), fx.svcA, env)
	if err != nil || spec == nil {
		t.Fatalf("DeployOTel = %+v %v", spec, err)
	}
	if spec.TracesSamplerRatio != 0.42 || spec.SlowThresholdMs != 250 || spec.StoreNormalRatio != 0.5 {
		t.Fatalf("dynamic override not applied: %+v", spec)
	}
	if envVars["OTEL_TRACES_SAMPLER_ARG"] != "0.42" || envVars["OTEL_EXPORTER_OTLP_ENDPOINT"] != GatewayPlaceholderHTTP {
		t.Fatalf("envVars = %+v", envVars)
	}

	// Wrong-kind and wrong-project SamplingScript IDs are rejected and clear overrides cleanly.
	for _, badID := range []string{"jsv_wrong_kind", "jsv_wrong_proj"} {
		lastSource = ""
		fx.svcA.OTel.SamplingScript = badID
		if err := fx.st.Org(fx.orgA).UpdateService(ctx, fx.svcA); err != nil {
			t.Fatal(err)
		}
		m.RefreshDynamicSampling(ctx)
		if lastSource != "" {
			t.Fatalf("bad sampling script %s was executed!", badID)
		}
		sp, _, _ := m.DeployOTel(ctx, fx.st.Org(fx.orgA), fx.svcA, env)
		if sp.TracesSamplerRatio != 0.1 {
			t.Fatalf("override not cleared for %s: %+v", badID, sp)
		}
	}

	// Restore valid sampling script & test runtime hook failure fallback.
	fx.svcA.OTel.SamplingScript = "jsv_samp_1"
	_ = fx.st.Org(fx.orgA).UpdateService(ctx, fx.svcA)
	m.RefreshDynamicSampling(ctx)
	shouldFail = true
	m.RefreshDynamicSampling(ctx)
	spec2, _, err := m.DeployOTel(ctx, fx.st.Org(fx.orgA), fx.svcA, env)
	if err != nil || spec2 == nil || spec2.TracesSamplerRatio != 0.1 || spec2.SlowThresholdMs != 500 || spec2.StoreNormalRatio != 0.1 {
		t.Fatalf("fallback failed: %+v %v", spec2, err)
	}

	// EffectiveEnvPreview masks bearer token.
	prev, err := m.EffectiveEnvPreview(ctx, fx.orgA, fx.svcA, env)
	if err != nil || !prev.Active || !strings.Contains(prev.Variables["OTEL_EXPORTER_OTLP_HEADERS"], "botel_••") {
		t.Fatalf("preview = %+v %v", prev, err)
	}

	// ProjectOverview skips SourceDatabase services and combines node heartbeat liveness + 1h RED.
	if err := fx.st.System().UpsertNode(ctx, &core.Node{ID: "nod_1", Name: "w1", Worker: true, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.System().UpsertNode(ctx, &core.Node{ID: "nod_2", Name: "w2", Worker: true, Status: core.NodeOnline}); err != nil {
		t.Fatal(err)
	}
	fx.ag.connected["nod_1"] = true
	fx.ag.connected["nod_2"] = true
	hbStatus, _ := json.Marshal(core.OTelPluginStatus{
		State: "running",
		Services: map[string]core.OTelSvcNodeStats{
			fx.svcA.ID + ":" + fx.envA: {LastReceivedUnix: fx.now.Add(-time.Minute).Unix(), ReceivedLastMin: 50},
		},
	})
	fx.ag.hb["nod_1"] = &agentpb.Heartbeat{OtelStatusJson: hbStatus}
	fx.tel.redBySvc[fx.svcA.ID+":"+fx.envA] = &core.OTelREDSummary{TotalRequests: 300, ErrorRate: 0.02, P95MS: 120.5}

	ov, err := m.ProjectOverview(ctx, fx.orgA, fx.prjA, fx.envA)
	if err != nil || len(ov) != 1 || ov[0].ServiceID != fx.svcA.ID {
		t.Fatalf("overview = %+v %v (expected only svc_a, skipping SourceDatabase)", ov, err)
	}
	if ov[0].DataStatus != "receiving" || ov[0].Requests1h != 300 || ov[0].P95MS1h != 120.5 || !ov[0].Active {
		t.Fatalf("overview row = %+v", ov[0])
	}

	// QueryAlertDropped returns per-node cumulative map[nodeID]uint64 across connected running nodes.
	hbStatus1, _ := json.Marshal(core.OTelPluginStatus{
		State: "running",
		Services: map[string]core.OTelSvcNodeStats{
			fx.svcA.ID + ":" + fx.envA: {LastReceivedUnix: fx.now.Add(-time.Minute).Unix(), RateLimited: 17},
		},
	})
	hbStatus2, _ := json.Marshal(core.OTelPluginStatus{
		State: "running",
		Services: map[string]core.OTelSvcNodeStats{
			fx.svcA.ID + ":" + fx.envA: {LastReceivedUnix: fx.now.Add(-time.Minute).Unix(), RateLimited: 4},
		},
	})
	fx.ag.hb["nod_1"] = &agentpb.Heartbeat{OtelStatusJson: hbStatus1}
	fx.ag.hb["nod_2"] = &agentpb.Heartbeat{OtelStatusJson: hbStatus2}
	byNode, okDrop := m.QueryAlertDropped(ctx, fx.orgA, fx.svcA.ID, fx.envA)
	if !okDrop || len(byNode) != 2 || byNode["nod_1"] != 17 || byNode["nod_2"] != 4 {
		t.Fatalf("QueryAlertDropped = %v, %v; want map[nod_1:17 nod_2:4], true", byNode, okDrop)
	}

	// Error group classification resolves ScriptVersion ID, rejects wrong-kind/wrong-project,
	// caches & memoizes across BOTH ServiceTraces and ProjectTraces, and caps executions.
	egCalls := 0
	var egGotSrc string
	m.cfg.Moe = fakeMoe{fn: func(_ context.Context, kind, source string, _ json.RawMessage) (json.RawMessage, error) {
		if kind != "otel_error_group" {
			return nil, errors.New("bad kind")
		}
		egCalls++
		egGotSrc = source
		return json.RawMessage(`{"fingerprint":"fp-1","label":"Timeout"}`), nil
	}}
	res1, ok := m.ClassifyErrorGroup(ctx, fx.orgA, fx.svcA.ID, "jsv_eg_1", moehooks.OTelErrorGroupInput{Service: "api", ErrorType: "Timeout"})
	res2, ok2 := m.ClassifyErrorGroup(ctx, fx.orgA, fx.svcA.ID, "jsv_eg_1", moehooks.OTelErrorGroupInput{Service: "api", ErrorType: "Timeout"})
	if !ok || !ok2 || res1.Fingerprint != "fp-1" || res2.Fingerprint != "fp-1" || egCalls != 1 || egGotSrc != errGroupSrc {
		t.Fatalf("error group cache: ok=%v/%v calls=%d src=%q res=%+v", ok, ok2, egCalls, egGotSrc, res1)
	}
	if _, okWrong := m.ClassifyErrorGroup(ctx, fx.orgA, fx.svcA.ID, "jsv_wrong_kind", moehooks.OTelErrorGroupInput{Service: "api", ErrorType: "X"}); okWrong {
		t.Fatal("wrong-kind error_group script should be rejected")
	}
	if _, okProj := m.ClassifyErrorGroup(ctx, fx.orgA, fx.svcA.ID, "jsv_eg_wrong_proj", moehooks.OTelErrorGroupInput{Service: "api", ErrorType: "X"}); okProj {
		t.Fatal("wrong-project error_group script should be rejected")
	}

	// Verify BOTH ServiceTraces AND ProjectTraces classify error groups, memoizing duplicate
	// error patterns within one request and capping hook executions.
	egCalls = 0
	fx.tel.traces = nil
	for i := 0; i < 30; i++ {
		fx.tel.traces = append(fx.tel.traces, otelwire.TraceBundle{
			OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA,
			TraceID: fmt.Sprintf("%032x", i+1), RootSpanName: "POST /checkout",
			Status: "error", ErrorType: "TimeoutError", ErrorMessage: "upstream deadline exceeded",
		})
	}
	// Add 25 unique error patterns across 3 services to test the 20-execs-per-request cap.
	for sIdx := 1; sIdx <= 3; sIdx++ {
		sid := fmt.Sprintf("svc_cap_%d", sIdx)
		sc := &core.Service{
			ID: sid, ProjectID: fx.prjA, Slug: fmt.Sprintf("cap-%d", sIdx), Name: sid, Port: 8080,
			Source: core.Source{Type: core.SourceImage, Image: "app:1"},
			OTel:   &core.ServiceOTel{Mode: core.OTelModeOn, ErrorGroupScript: "jsv_eg_1"},
		}
		if err := fx.st.Org(fx.orgA).CreateService(ctx, sc); err != nil {
			t.Fatal(err)
		}
		for u := 0; u < 10; u++ {
			fx.tel.traces = append(fx.tel.traces, otelwire.TraceBundle{
				OrgID: fx.orgA, ServiceID: sid, EnvironmentID: fx.envA,
				TraceID: fmt.Sprintf("aa%02x%028x", sIdx, u+1), RootSpanName: fmt.Sprintf("GET /u/%d", u),
				Status: "error", ErrorType: fmt.Sprintf("Err_%d_%d", sIdx, u), ErrorMessage: "boom",
			})
		}
	}
	svcList, err := m.ServiceTraces(ctx, fx.orgA, fx.svcA.ID, fx.envA, TraceFilter{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if svcList[0].ErrorGroup != "fp-1" || svcList[29].ErrorGroup != "fp-1" {
		t.Fatalf("ServiceTraces did not annotate memoized error group: %+v", svcList[0])
	}
	// Reset cache & verify ProjectTraces also classifies and caps uncached execs at <= 20!
	m.errGroupMu.Lock()
	m.errGroupCache = map[string]errorGroupEntry{}
	m.errGroupRate = map[string]svcRateWindow{}
	m.errGroupMu.Unlock()
	egCalls = 0
	prjList, err := m.ProjectTraces(ctx, fx.orgA, fx.prjA, fx.envA, TraceFilter{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if prjList[0].ErrorGroup != "fp-1" || prjList[29].ErrorGroup != "fp-1" {
		t.Fatalf("ProjectTraces did not classify error groups: %+v", prjList[0])
	}
	if egCalls > maxErrorGroupExecsPerRequest {
		t.Fatalf("ProjectTraces executed %d hooks in one request, want <= %d", egCalls, maxErrorGroupExecsPerRequest)
	}
	if egCalls != maxErrorGroupExecsPerRequest {
		t.Fatalf("expected cap of %d unique executions (1 for svcA + 19 across svc_cap_*), got %d", maxErrorGroupExecsPerRequest, egCalls)
	}
}

func TestSyncLeastPrivilegePerNodeConfig(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)

	// Two worker nodes: nod_a runs org_a instance, nod_b runs nothing from org_a.
	for _, n := range []*core.Node{
		{ID: "nod_a", Name: "a", Worker: true, Ingress: true, Arch: "amd64", Version: "dev", Status: core.NodeOnline},
		{ID: "nod_b", Name: "b", Worker: true, Arch: "amd64", Version: "dev", Status: core.NodeOnline},
	} {
		if err := fx.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		fx.ag.connected[n.ID] = true
	}
	if err := fx.st.Org(fx.orgA).CreateInstance(ctx, &core.Instance{
		ID: "ins_a", OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, NodeID: "nod_a", State: core.InstanceHealthy,
	}); err != nil {
		t.Fatal(err)
	}
	fx.svcA.OTel = &core.ServiceOTel{Mode: core.OTelModeOn, EdgeTracing: true}
	if err := fx.st.Org(fx.orgA).UpdateService(ctx, fx.svcA); err != nil {
		t.Fatal(err)
	}
	if err := fx.st.Org(fx.orgA).CreateDomain(ctx, &core.Domain{
		ID: "dom_1", OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, Hostname: "api.example.com",
	}); err != nil {
		t.Fatal(err)
	}

	m := New(Config{
		Store:        fx.st,
		Telemetry:    fx.tel,
		Agents:       fx.ag,
		Box:          fakeBox{},
		AllowPrivate: true,
		Now:          func() time.Time { return fx.now },
		Log:          slog.New(slog.DiscardHandler),
	})
	if _, err := m.Create(ctx, fx.st.Org(fx.orgA), DestinationInput{
		Name:     "Ext",
		Endpoint: "https://collector.example.com",
		Headers:  []HeaderInput{{Name: "Authorization", Value: new("Bearer org-a-secret")}},
	}, "usr_a"); err != nil {
		t.Fatal(err)
	}

	p := core.DefaultOTelPlatform()
	p.Enabled = true
	if err := m.PutSettings(ctx, p); err != nil {
		t.Fatal(err)
	}
	// Mark plugin already installed on nodes so Sync directly tests SetOtelConfig distribution.
	m.installed["nod_a"] = "true:dev:1:128:7303"
	m.installed["nod_b"] = "true:dev:1:128:7303"

	m.Sync(ctx)

	lastConfig := func(node string) *agentpb.SetOtelConfig {
		var last *agentpb.SetOtelConfig
		for _, msg := range fx.ag.sent[node] {
			if cfg := msg.GetOtelConfig(); cfg != nil {
				last = cfg
			}
		}
		return last
	}
	cfgA := lastConfig("nod_a")
	cfgB := lastConfig("nod_b")
	if cfgA == nil || len(cfgA.Orgs) != 1 || cfgA.Orgs[0].OrgId != fx.orgA || len(cfgA.Orgs[0].Destinations) != 1 || cfgA.Orgs[0].Destinations[0].Headers["Authorization"] != "Bearer org-a-secret" {
		t.Fatalf("nod_a config = %+v", cfgA)
	}
	if len(cfgA.EdgeRoutes) != 1 || cfgA.EdgeRoutes[0].Router != "dom-dom_1@file" || cfgA.EdgeRoutes[0].EnvironmentKind != string(core.EnvProduction) {
		t.Fatalf("nod_a edge routes = %+v", cfgA.EdgeRoutes)
	}
	if cfgB == nil || len(cfgB.Orgs) != 0 || len(cfgB.EdgeRoutes) != 0 {
		t.Fatalf("nod_b received org_a secrets/routes: %+v", cfgB)
	}

	// Switching running service to mode="off" MUST emit an explicit Enabled:false policy
	// in SetOtelConfig so berth-otel rejects telemetry from the container's still-valid token!
	fx.svcA.OTel = &core.ServiceOTel{Mode: core.OTelModeOff}
	if err := fx.st.Org(fx.orgA).UpdateService(ctx, fx.svcA); err != nil {
		t.Fatal(err)
	}
	m.NotifyConfigChanged()
	m.Sync(ctx)

	cfgAOff := lastConfig("nod_a")
	if cfgAOff == nil || len(cfgAOff.Orgs) != 1 || len(cfgAOff.Orgs[0].Services) != 1 {
		t.Fatalf("nod_a after mode=off: %+v", cfgAOff)
	}
	pol := cfgAOff.Orgs[0].Services[0]
	if pol.ServiceId != fx.svcA.ID || pol.EnvironmentId != fx.envA || pol.Enabled {
		t.Fatalf("expected explicit Enabled=false policy for disabled running service, got %+v", pol)
	}
	if len(cfgAOff.Orgs[0].Destinations) != 0 || len(cfgAOff.EdgeRoutes) != 0 {
		t.Fatalf("disabled org should not keep destinations or edge routes: %+v", cfgAOff)
	}
}

func TestResolveServiceBackendStrictPortsAndLoopbackGuard(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	osA := fx.st.Org(fx.orgA)

	svcLGTM := &core.Service{
		ID: "svc_lgtm", ProjectID: fx.prjA, Slug: "lgtm", Name: "LGTM",
		Port: 3000, ExtraPorts: []int{4317, 4318},
		Source: core.Source{Type: core.SourceImage, Image: "grafana/otel-lgtm:0.11.4"},
	}
	if err := osA.CreateService(ctx, svcLGTM); err != nil {
		t.Fatal(err)
	}
	svcPlat := &core.Service{
		ID: "svc_plat", ProjectID: fx.prjA, Slug: "valkey", Name: "Valkey", Platform: "valkey",
		Port: 6379, Source: core.Source{Type: core.SourceImage, Image: "valkey:8"},
	}
	if err := osA.CreateService(ctx, svcPlat); err != nil {
		t.Fatal(err)
	}
	// Instance on nod_a with loopback backend & extra backend.
	if err := osA.CreateInstance(ctx, &core.Instance{
		ID: "ins_lgtm_a", OrgID: fx.orgA, ServiceID: svcLGTM.ID, EnvironmentID: fx.envA,
		NodeID: "nod_a", State: core.InstanceHealthy,
		BackendAddr:   "127.0.0.1:32000",
		ExtraBackends: map[int]string{4318: "127.0.0.1:32001", 4317: "100.64.0.10:32002"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := osA.CreateInstance(ctx, &core.Instance{
		ID: "ins_plat", OrgID: fx.orgA, ServiceID: svcPlat.ID, EnvironmentID: fx.envA,
		NodeID: "nod_a", State: core.InstanceHealthy, BackendAddr: "127.0.0.1:6379",
	}); err != nil {
		t.Fatal(err)
	}
	// Also put an active app instance on BOTH nod_a and nod_b to verify Sync config pushing!
	for _, n := range []*core.Node{
		{ID: "nod_a", Name: "a", Worker: true, Arch: "amd64", Version: "dev", Status: core.NodeOnline},
		{ID: "nod_b", Name: "b", Worker: true, Arch: "amd64", Version: "dev", Status: core.NodeOnline},
	} {
		if err := fx.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		fx.ag.connected[n.ID] = true
	}
	if err := osA.CreateInstance(ctx, &core.Instance{
		ID: "ins_app_a", OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, NodeID: "nod_a", State: core.InstanceHealthy,
	}); err != nil {
		t.Fatal(err)
	}
	if err := osA.CreateInstance(ctx, &core.Instance{
		ID: "ins_app_b", OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, NodeID: "nod_b", State: core.InstanceHealthy,
	}); err != nil {
		t.Fatal(err)
	}

	m := New(Config{
		Store:     fx.st,
		Telemetry: fx.tel,
		Agents:    fx.ag,
		Box:       fakeBox{},
		Now:       func() time.Time { return fx.now },
		Log:       slog.New(slog.DiscardHandler),
	})

	// Arbitrary unexposed port MUST be refused even though BackendAddr is set!
	if addr, err := m.resolveServiceBackend(ctx, fx.orgA, svcLGTM.ID, 9999, ""); !errors.Is(err, core.ErrNotFound) || addr != "" {
		t.Fatalf("arbitrary port 9999 resolved to %q, %v; want ErrNotFound", addr, err)
	}
	// Platform service MUST be refused!
	if addr, err := m.resolveServiceBackend(ctx, fx.orgA, svcPlat.ID, 6379, ""); !errors.Is(err, core.ErrNotFound) || addr != "" {
		t.Fatalf("platform service resolved to %q, %v; want ErrNotFound", addr, err)
	}
	// Primary port and ExtraBackends resolve on same node and for Panel Test (forNodeID == "").
	if addr, err := m.resolveServiceBackend(ctx, fx.orgA, svcLGTM.ID, 3000, ""); err != nil || addr != "127.0.0.1:32000" {
		t.Fatalf("primary port for panel test = %q, %v", addr, err)
	}
	if addr, err := m.resolveServiceBackend(ctx, fx.orgA, svcLGTM.ID, 4318, "nod_a"); err != nil || addr != "127.0.0.1:32001" {
		t.Fatalf("loopback extra port for same node = %q, %v", addr, err)
	}
	// Loopback address on nod_a MUST NOT resolve for remote nod_b!
	if addr, err := m.resolveServiceBackend(ctx, fx.orgA, svcLGTM.ID, 4318, "nod_b"); !errors.Is(err, core.ErrNotFound) || addr != "" {
		t.Fatalf("loopback port 4318 leaked to remote nod_b: %q, %v", addr, err)
	}
	// Non-loopback mesh address on nod_a DOES resolve for remote nod_b!
	if addr, err := m.resolveServiceBackend(ctx, fx.orgA, svcLGTM.ID, 4317, "nod_b"); err != nil || addr != "100.64.0.10:32002" {
		t.Fatalf("mesh port 4317 for remote nod_b = %q, %v", addr, err)
	}

	// End-to-end Sync check: loopback destination (4318) reaches nod_a ONLY, mesh destination (4317) reaches both nod_a and nod_b!
	if _, err := m.Create(ctx, osA, DestinationInput{
		Name: "Loopback HTTP", TargetType: core.OTelTargetService, Protocol: core.OTelProtocolHTTP,
		TargetServiceID: svcLGTM.ID, TargetPort: 4318,
	}, "usr_a"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(ctx, osA, DestinationInput{
		Name: "Mesh gRPC", TargetType: core.OTelTargetService, Protocol: core.OTelProtocolGRPC,
		TargetServiceID: svcLGTM.ID, TargetPort: 4317,
	}, "usr_a"); err != nil {
		t.Fatal(err)
	}
	p := core.DefaultOTelPlatform()
	p.Enabled = true
	_ = m.PutSettings(ctx, p)
	m.installed["nod_a"] = "true:dev:1:128:7303"
	m.installed["nod_b"] = "true:dev:1:128:7303"
	m.Sync(ctx)

	findLast := func(node string) *agentpb.SetOtelConfig {
		var last *agentpb.SetOtelConfig
		for _, msg := range fx.ag.sent[node] {
			if cfg := msg.GetOtelConfig(); cfg != nil {
				last = cfg
			}
		}
		return last
	}
	cfgA, cfgB := findLast("nod_a"), findLast("nod_b")
	if len(cfgA.Orgs[0].Destinations) != 2 {
		t.Fatalf("nod_a destinations = %+v, want 2 (loopback + mesh)", cfgA.Orgs[0].Destinations)
	}
	if len(cfgB.Orgs[0].Destinations) != 1 || cfgB.Orgs[0].Destinations[0].Endpoint != "100.64.0.10:32002" {
		t.Fatalf("nod_b destinations = %+v, want only mesh 100.64.0.10:32002 (no loopback!)", cfgB.Orgs[0].Destinations)
	}
}

func TestSyncBrowserRUMDedicatedAndPreparingIngressAndBerthJSON(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	osA := fx.st.Org(fx.orgA)

	// Dedicated ingress node + preparing ingress node (neither runs worker instances of orgA!).
	for _, n := range []*core.Node{
		{ID: "nod_ing", Name: "ing", Worker: false, Ingress: true, Arch: "amd64", Version: "dev", Status: core.NodeOnline},
		{ID: "nod_prep", Name: "prep", Worker: false, Ingress: false, IngressPhase: "preparing", Arch: "amd64", Version: "dev", Status: core.NodeOnline},
	} {
		if err := fx.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
		fx.ag.connected[n.ID] = true
	}

	// Disable project otel capability, clear svcA.OTel, and rely purely on live deployment berth.json (mode=on, browser_rum=true, edge_tracing=false)!
	if err := osA.SetProjectCapability(ctx, fx.prjA, core.CapabilityOTel, false, "usr_a", fx.now); err != nil {
		t.Fatal(err)
	}
	fx.svcA.OTel = nil
	if err := osA.UpdateService(ctx, fx.svcA); err != nil {
		t.Fatal(err)
	}
	dep := &core.Deployment{
		ID: "dep_live_bj", OrgID: fx.orgA, ProjectID: fx.prjA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA,
		Status: core.DeployLive, CreatedAt: fx.now,
	}
	if err := osA.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	if err := osA.SetDeploymentJobConfig(ctx, dep.ID, []byte(`{"otel":{"mode":"on","service_name":"bj-web","browser_rum":true,"sampling_script":"stripped"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := osA.CreateDomain(ctx, &core.Domain{
		ID: "dom_rum", OrgID: fx.orgA, ServiceID: fx.svcA.ID, EnvironmentID: fx.envA, Hostname: "rum.example.com",
	}); err != nil {
		t.Fatal(err)
	}

	m := New(Config{
		Store:        fx.st,
		Telemetry:    fx.tel,
		Agents:       fx.ag,
		Box:          fakeBox{},
		AllowPrivate: true,
		Now:          func() time.Time { return fx.now },
		Log:          slog.New(slog.DiscardHandler),
	})
	p := core.DefaultOTelPlatform()
	p.Enabled = true
	_ = m.PutSettings(ctx, p)
	m.installed["nod_ing"] = "true:dev:1:128:7303"
	m.installed["nod_prep"] = "true:dev:1:128:7303"

	// Verify EffectiveEnvPreview and ProjectOverview also see berth.json config!
	env, _ := osA.Environment(ctx, fx.envA)
	prev, err := m.EffectiveEnvPreview(ctx, fx.orgA, fx.svcA, env)
	if err != nil || !prev.Active || prev.Variables["OTEL_SERVICE_NAME"] != "bj-web" {
		t.Fatalf("EffectiveEnvPreview berth.json = %+v, %v", prev, err)
	}
	ov, err := m.ProjectOverview(ctx, fx.orgA, fx.prjA, fx.envA)
	if err != nil || len(ov) != 1 || !ov[0].Active || ov[0].ServiceName != "bj-web" || ov[0].Mode != core.OTelModeOn {
		t.Fatalf("ProjectOverview berth.json = %+v, %v", ov, err)
	}

	// Verify Sync pushes orgA config to BOTH nod_ing and nod_prep even though EdgeRoutes is empty!
	m.Sync(ctx)
	for _, nodeID := range []string{"nod_ing", "nod_prep"} {
		var cfg *agentpb.SetOtelConfig
		for _, msg := range fx.ag.sent[nodeID] {
			if c := msg.GetOtelConfig(); c != nil {
				cfg = c
			}
		}
		if cfg == nil || len(cfg.Orgs) != 1 || cfg.Orgs[0].OrgId != fx.orgA || len(cfg.Orgs[0].Services) != 1 || !cfg.Orgs[0].Services[0].Enabled || cfg.Orgs[0].Services[0].ServiceName != "bj-web" {
			t.Fatalf("%s did not receive Browser RUM org config: %+v", nodeID, cfg)
		}
	}
}
