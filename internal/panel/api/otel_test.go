package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/otel"
	"github.com/evumi/berth/internal/panel/otelstore"
)

func TestOTelAPIEndToEndAndCrossTenant(t *testing.T) {
	ctx := context.Background()
	ts, err := otelstore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })

	var otelMgr *otel.Manager
	h := newHarness(t, func(d *Deps) {
		otelMgr = otel.New(otel.Config{
			Store:        d.Store,
			Telemetry:    ts,
			Box:          d.Secrets.(otel.Box),
			AllowPrivate: true,
			DataDir:      t.TempDir(),
		})
		d.OTel = otelMgr
		d.Capabilities = &capabilities.Manager{
			Store: d.Store,
			OTelAvailable: func(ctx context.Context) bool {
				st, err := otelMgr.Settings(ctx)
				return err == nil && st.Enabled
			},
		}
	})
	w := setupWorld(t, h)
	member := h.login("member@example.com", "member password")

	// 1. /me initially reports otel_plugin_enabled=false; non-admin cannot access /plugins/otel.
	var me map[string]any
	w.owner.must(200, "GET", "/me", nil, &me)
	if me["otel_plugin_enabled"] != false {
		t.Fatalf("expected otel_plugin_enabled=false, got %v", me["otel_plugin_enabled"])
	}
	member.must(403, "GET", "/plugins/otel", nil, nil)

	// Enabling project 'otel' capability while plugin is off fails with 409 plugin_disabled.
	w.owner.must(409, "PUT", "/orgs/"+w.orgA+"/projects/"+w.project+"/capabilities/otel", map[string]any{"enabled": true}, nil)

	// 2. Platform admin enables OTel plugin (90d / 100 MB per org).
	var pv struct {
		Settings   core.OTelPlatform          `json:"settings"`
		Nodes      []otel.NodeStatus          `json:"nodes"`
		OrgStorage []core.OTelOrgStorageUsage `json:"org_storage"`
	}
	w.owner.must(200, "PUT", "/plugins/otel", map[string]any{
		"enabled":                true,
		"cpu_limit":              1,
		"memory_limit_mb":        128,
		"retention_days":         90,
		"max_storage_mb_per_org": 100,
	}, &pv)
	if !pv.Settings.Enabled || pv.Settings.RetentionDays != 90 || pv.Settings.MaxStorageMBPerOrg != 100 {
		t.Fatalf("unexpected plugin settings: %+v", pv.Settings)
	}
	w.owner.must(200, "GET", "/me", nil, &me)
	if me["otel_plugin_enabled"] != true {
		t.Fatalf("expected otel_plugin_enabled=true, got %v", me["otel_plugin_enabled"])
	}

	// 3. Project enables 'otel' capability, service updates OTel settings, env preview masks bearer token.
	w.owner.must(200, "PUT", "/orgs/"+w.orgA+"/projects/"+w.project+"/capabilities/otel", map[string]any{"enabled": true}, nil)
	var patched core.Service
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
		"otel": map[string]any{
			"mode":               "on",
			"service_name":       "checkout-api",
			"slow_threshold_ms":  250,
			"traces_sampler_ratio": 0.5,
			"signals":            []string{"traces", "metrics"},
		},
	}, &patched)
	if patched.OTel == nil || patched.OTel.ServiceName != "checkout-api" || patched.OTel.SlowThresholdMS != 250 {
		t.Fatalf("patched service otel = %+v", patched.OTel)
	}

	var prev struct {
		Active    bool `json:"active"`
		Variables []struct {
			Key    string `json:"key"`
			Value  string `json:"value"`
			Masked bool   `json:"masked"`
		} `json:"variables"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/env-preview", nil, &prev)
	if !prev.Active || len(prev.Variables) == 0 {
		t.Fatalf("env preview = %+v", prev)
	}
	foundMasked := false
	for _, v := range prev.Variables {
		if v.Key == "OTEL_EXPORTER_OTLP_HEADERS" && v.Masked {
			foundMasked = true
		}
	}
	if !foundMasked {
		t.Fatalf("expected OTEL_EXPORTER_OTLP_HEADERS masked in preview: %+v", prev.Variables)
	}

	// 4. OTel destination CRUD + same-origin credential guard + test probe.
	probeSrv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusOK)
	}))
	defer probeSrv.Close()
	otelMgr = otel.New(otel.Config{
		Store:        h.db,
		Telemetry:    ts,
		Box:          h.box,
		AllowPrivate: true,
		RootCAs:      probeSrv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		DataDir:      t.TempDir(),
	})
	h.s.d.OTel = otelMgr

	var created otel.DestinationView
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/otel-destinations", map[string]any{
		"name":               "Axiom",
		"target_type":        "external",
		"protocol":           "http",
		"endpoint":           probeSrv.URL,
		"headers":            []map[string]any{{"name": "Authorization", "value": "Bearer xaat-secret-9999"}},
		"signals":            []string{"traces", "metrics"},
		"trace_url_template": "https://app.axiom.co/trace/{{trace_id}}",
		"enabled":            true,
	}, &created)
	if created.ID == "" || len(created.Headers) != 1 || created.Headers[0].Last4 != "9999" {
		t.Fatalf("created dest = %+v", created)
	}
	// Changing endpoint host without re-entering header value is refused with 422.
	w.owner.must(422, "PUT", "/orgs/"+w.orgA+"/otel-destinations/"+created.ID, map[string]any{
		"name":        "Axiom",
		"target_type": "external",
		"protocol":    "http",
		"endpoint":    "https://attacker.example",
		"headers":     []map[string]any{{"name": "Authorization"}},
		"signals":     []string{"traces"},
		"enabled":     true,
	}, nil)
	var testRes core.OTelDestinationTestResult
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/otel-destinations/"+created.ID+"/test", nil, &testRes)
	if !testRes.OK {
		t.Fatalf("test dest failed: %+v", testRes)
	}

	// 5. Ingest a batch via HandleBatch and query Overview, RED, Traces, Waterfall, and Service Map.
	now := time.Now().UTC().Truncate(time.Minute)
	hist := make([]uint32, otelwire.NumHistBuckets)
	hist[otelwire.HistBucketIndex(45_000)] = 9
	hist[otelwire.HistBucketIndex(620_000)] = 1
	traceHex := "0123456789abcdef0123456789abcdef"
	batch := otelwire.UplinkBatch{
		Version:         1,
		NodeID:          "nod_1",
		GeneratedAtUnix: now.Unix(),
		REDBuckets: []otelwire.REDBucket{{
			OrgID: w.orgA, ServiceID: w.svc, EnvironmentID: w.prod,
			BucketUnix: now.Unix(), Operation: "POST /checkout",
			Requests: 10, Errors: 1, DurationSumUS: 1_025_000, DurationMaxUS: 620_000, Hist: hist,
		}},
		Traces: []otelwire.TraceBundle{{
			OrgID: w.orgA, ServiceID: w.svc, ServiceName: "checkout-api", EnvironmentID: w.prod,
			TraceID: traceHex, RootSpanName: "POST /checkout", RootKind: "server",
			HTTPMethod: "POST", HTTPRoute: "/checkout", HTTPStatus: 500, Status: "error",
			StartedAtNS: now.UnixNano(), DurationUS: 620_000, SpanCount: 2, ErrorSpanCount: 1,
			ErrorType: "PaymentError", ErrorMessage: "gateway timeout",
			Spans: []otelwire.SpanWire{
				{SpanID: "1111111111111111", ServiceID: w.svc, ServiceName: "checkout-api", EnvironmentID: w.prod, Name: "POST /checkout", Kind: "server", StartUnixNS: now.UnixNano(), DurationUS: 620_000, Status: "error"},
				{SpanID: "2222222222222222", ParentSpanID: "1111111111111111", ServiceID: w.svc2, ServiceName: "payments", EnvironmentID: w.prod, Name: "charge", Kind: "server", StartUnixNS: now.UnixNano() + 10_000_000, DurationUS: 500_000, Status: "error"},
			},
		}},
	}
	raw, _ := json.Marshal(batch)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	ack := otelMgr.HandleBatch(ctx, "nod_1", &agentpb.OtelTelemetryBatch{BatchId: "nod_1:1", NodeId: "nod_1", GzipPayload: gz.Bytes()})
	if !ack.GetAccepted() {
		t.Fatalf("batch not accepted: %+v", ack)
	}

	var red core.OTelREDSummary
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/red", nil, &red)
	if red.TotalRequests != 10 || red.TotalErrors != 1 || len(red.Operations) != 1 {
		t.Fatalf("red = %+v", red)
	}
	var trList struct {
		Items []core.OTelTraceSummary `json:"items"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/otel/traces?status=error", nil, &trList)
	if len(trList.Items) != 1 || trList.Items[0].TraceID != traceHex {
		t.Fatalf("traces = %+v", trList.Items)
	}
	var detail core.OTelTraceDetail
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/traces/"+traceHex, nil, &detail)
	if len(detail.Spans) != 2 || !strings.Contains(detail.ExternalURL, traceHex) {
		t.Fatalf("trace detail = %+v", detail)
	}
	var smap struct {
		Edges []core.OTelServiceMapEdge `json:"edges"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/otel/service-map", nil, &smap)
	if len(smap.Edges) != 1 || smap.Edges[0].SourceServiceID != w.svc || smap.Edges[0].TargetServiceID != w.svc2 {
		t.Fatalf("service map = %+v", smap.Edges)
	}

	// Cross-tenant: org B cannot see org A's trace or destinations.
	var orgB core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	w.owner.must(404, "GET", "/orgs/"+orgB.ID+"/traces/"+traceHex, nil, nil)
	w.owner.must(404, "DELETE", "/orgs/"+orgB.ID+"/otel-destinations/"+created.ID, nil, nil)
}

type spyOTelManager struct {
	OTelManager
	notified atomic.Int32
}

func (m *spyOTelManager) NotifyConfigChanged() {
	m.notified.Add(1)
	if m.OTelManager != nil {
		m.OTelManager.NotifyConfigChanged()
	}
}

type otelHookMoe struct {
	MoeManager
}

func (m otelHookMoe) Execute(_ context.Context, kind, _ string, _ json.RawMessage) (json.RawMessage, error) {
	switch kind {
	case "otel_sampling":
		return json.RawMessage(`{"traces_sampler_ratio":0.25,"slow_threshold_ms":300,"store_normal_ratio":0.5}`), nil
	case "otel_alert":
		return json.RawMessage(`{"severity":"critical","title":"High errors","message":"Check logs"}`), nil
	case "otel_error_group":
		return json.RawMessage(`{"fingerprint":"payment_timeout","label":"Payment timeout"}`), nil
	default:
		return nil, core.ErrInvalid
	}
}

func TestServiceOTelAndExtraPortsValidation(t *testing.T) {
	h, w, _ := p2Harness(t)
	spy := &spyOTelManager{OTelManager: h.s.d.OTel}
	h.s.d.OTel = spy

	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"

	// Valid service with extra_ports (unsorted -> canonicalized ascending) and valid OTel config.
	var created core.Service
	w.owner.must(201, "POST", base, map[string]any{
		"name":        "collector",
		"source":      map[string]any{"type": "image", "image": "grafana/otel-lgtm:0.8.0"},
		"port":        3000,
		"extra_ports": []int{4318, 4317},
		"otel": map[string]any{
			"mode":               "on",
			"service_name":       "collector",
			"slow_threshold_ms":  400,
			"traces_sampler_ratio": 0.5,
		},
	}, &created)
	if !slices.Equal(created.ExtraPorts, []int{4317, 4318}) {
		t.Fatalf("extra_ports not canonicalized: %v", created.ExtraPorts)
	}
	if created.OTel == nil || created.OTel.Mode != core.OTelModeOn || created.OTel.Protocol != core.OTelSDKProtocolHTTP {
		t.Fatalf("unexpected otel: %+v", created.OTel)
	}
	if spy.notified.Load() != 1 {
		t.Fatalf("createService with otel notified %d times, want 1", spy.notified.Load())
	}

	// Invalid OTel fields on POST /services are rejected with 422.
	for _, bad := range []map[string]any{
		{"mode": "bogus"},
		{"protocol": "udp"},
		{"traces_sampler_ratio": 1.5},
		{"store_normal_ratio": -0.1},
		{"slow_threshold_ms": -5},
		{"signals": []string{"profiles"}},
		{"browser_allowed_origins": []string{"https://*.example.com"}},
	} {
		w.owner.must(422, "POST", base, map[string]any{
			"name":   "bad-otel",
			"source": map[string]any{"type": "image", "image": "nginx:1.27"},
			"port":   8080,
			"otel":   bad,
		}, nil)
	}

	// Invalid extra_ports on POST /services are rejected with 422.
	for _, body := range []map[string]any{
		{"name": "bg-extra", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "kind": "background", "port": 0, "extra_ports": []int{4317}},
		{"name": "dup-extra", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 8080, "extra_ports": []int{4317, 4317}},
		{"name": "same-as-port", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 8080, "extra_ports": []int{8080}},
		{"name": "too-many-extra", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 8080, "extra_ports": []int{1, 2, 3, 4, 5}},
		{"name": "zero-extra", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 8080, "extra_ports": []int{0}},
		{"name": "high-extra", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 8080, "extra_ports": []int{65536}},
	} {
		w.owner.must(422, "POST", base, body, nil)
	}

	// Database services reject OTel (except mode=off) and extra_ports on create and patch.
	for _, otelCfg := range []map[string]any{{"mode": "on"}, {"mode": "auto"}, {}} {
		w.owner.must(422, "POST", base, map[string]any{
			"name":   "pg-bad-otel",
			"source": map[string]any{"type": "database", "database_kind": "postgres"},
			"otel":   otelCfg,
		}, nil)
	}
	w.owner.must(422, "POST", base, map[string]any{
		"name":        "pg-bad-ports",
		"source":      map[string]any{"type": "database", "database_kind": "postgres"},
		"extra_ports": []int{4317},
	}, nil)
	var dbSvc databaseView
	w.owner.must(201, "POST", base, map[string]any{
		"name":   "pg-off-otel",
		"source": map[string]any{"type": "database", "database_kind": "postgres"},
		"otel":   map[string]any{"mode": "off"},
	}, &dbSvc)
	w.owner.must(422, "PATCH", "/orgs/"+w.orgA+"/services/"+dbSvc.ID, map[string]any{"otel": map[string]any{"mode": "on"}}, nil)
	w.owner.must(422, "PATCH", "/orgs/"+w.orgA+"/services/"+dbSvc.ID, map[string]any{"otel": map[string]any{"mode": "auto"}}, nil)
	w.owner.must(422, "PATCH", "/orgs/"+w.orgA+"/services/"+dbSvc.ID, map[string]any{"extra_ports": []int{4317}}, nil)
}

func TestServiceOTelScriptsAuthAndValidation(t *testing.T) {
	h, _ := oauthHarness(t)
	h.s.d.Moe = otelHookMoe{}
	w := setupWorld(t, h)
	member := h.login("member@example.com", "member password")

	scriptsBase := "/orgs/" + w.orgA + "/projects/" + w.project + "/scripts"
	servicesBase := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"

	// Owner can create and test all three project-scoped OTel script kinds.
	var samplingVer, alertVer, errGroupVer, deployVer core.ScriptVersion
	w.owner.must(201, "POST", scriptsBase, map[string]any{
		"name":   "sample-v1",
		"kind":   "otel_sampling",
		"source": "export default () => ({ traces_sampler_ratio: 0.25 })",
	}, &samplingVer)
	w.owner.must(201, "POST", scriptsBase, map[string]any{
		"name":   "alert-v1",
		"kind":   "otel_alert",
		"source": "export default () => ({ severity: 'critical', title: 'High errors' })",
	}, &alertVer)
	w.owner.must(201, "POST", scriptsBase, map[string]any{
		"name":   "group-v1",
		"kind":   "otel_error_group",
		"source": "export default () => ({ fingerprint: 'payment_timeout' })",
	}, &errGroupVer)
	w.owner.must(201, "POST", scriptsBase, map[string]any{
		"name":   "deploy-v1",
		"kind":   "deploy",
		"source": "export default () => ({ allow: true })",
	}, &deployVer)

	// Scope checks: notification is org-only, otel_* is project-only.
	w.owner.must(422, "POST", scriptsBase, map[string]any{"name": "bad", "kind": "notification", "source": "x"}, nil)
	w.owner.must(422, "POST", "/orgs/"+w.orgA+"/notifications/scripts", map[string]any{"name": "bad", "kind": "otel_sampling", "source": "x"}, nil)

	// Test endpoint works for all three OTel script kinds.
	for _, tc := range []struct {
		kind  string
		input map[string]any
		want  string
	}{
		{"otel_sampling", map[string]any{"service_id": w.svc, "rpm": 120}, `"traces_sampler_ratio":0.25`},
		{"otel_alert", map[string]any{"event": "otel_error_rate", "service": "api"}, `"severity":"critical"`},
		{"otel_error_group", map[string]any{"service": "api", "error_type": "Timeout"}, `"fingerprint":"payment_timeout"`},
	} {
		r := w.owner.must(200, "POST", scriptsBase+"/test", map[string]any{
			"kind":   tc.kind,
			"source": "export default () => ({})",
			"input":  tc.input,
		}, nil)
		if !strings.Contains(string(r.body), `"ok":true`) || !strings.Contains(string(r.body), tc.want) {
			t.Fatalf("testScript(%s) = %s", tc.kind, r.body)
		}
	}

	// Create a second project in org A with an otel_sampling script to test cross-project rejection.
	var otherProj struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &otherProj)
	var otherProjScript core.ScriptVersion
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+otherProj.Project.ID+"/scripts", map[string]any{
		"name":   "other-sample",
		"kind":   "otel_sampling",
		"source": "export default () => ({})",
	}, &otherProjScript)

	// Member CANNOT set any OTel script via POST /services or PATCH /services/{service} (403).
	for _, field := range []string{"sampling_script", "alert_script", "error_group_script"} {
		member.must(403, "POST", servicesBase, map[string]any{
			"name":   "mem-" + field,
			"source": map[string]any{"type": "image", "image": "nginx:1.27"},
			"port":   8080,
			"otel":   map[string]any{field: samplingVer.ID},
		}, nil)
		member.must(403, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
			"otel": map[string]any{field: samplingVer.ID},
		}, nil)
	}

	// Owner bearer token WITHOUT org:admin cannot bind OTel scripts (403 with required_scope).
	ownerUser, err := h.db.System().UserByEmail(context.Background(), "owner@example.com")
	must(t, err)
	noAdminTok, _ := mintGrantToken(t, h, ownerUser.ID, "", []string{w.orgA}, []string{oauth.ScopeServicesWrite})
	noAdmin := h.client()
	noAdmin.bearer = noAdminTok
	var scopeErr errorBody
	noAdmin.must(403, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
		"otel": map[string]any{"sampling_script": samplingVer.ID},
	}, &scopeErr)
	if scopeErr.Error.RequiredScope != oauth.ScopeOrgAdmin {
		t.Fatalf("expected required_scope=%s, got %+v", oauth.ScopeOrgAdmin, scopeErr)
	}

	// Owner bearer token WITH org:admin CAN bind valid OTel scripts.
	adminTok, _ := mintGrantToken(t, h, ownerUser.ID, "", []string{w.orgA}, []string{oauth.ScopeServicesWrite, oauth.ScopeOrgAdmin})
	adminClient := h.client()
	adminClient.bearer = adminTok
	var bound core.Service
	adminClient.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
		"otel": map[string]any{
			"mode":               "on",
			"sampling_script":    samplingVer.ID,
			"alert_script":       alertVer.ID,
			"error_group_script": errGroupVer.ID,
		},
	}, &bound)
	if bound.OTel == nil || bound.OTel.SamplingScript != samplingVer.ID || bound.OTel.AlertScript != alertVer.ID || bound.OTel.ErrorGroupScript != errGroupVer.ID {
		t.Fatalf("unexpected bound scripts: %+v", bound.OTel)
	}

	// Owner CANNOT bind raw JS, wrong-kind IDs, non-existent IDs, or another project's script ID (422).
	for _, bad := range []map[string]any{
		{"sampling_script": "export default () => ({ traces_sampler_ratio: 1 })"},
		{"sampling_script": "jsv_missing"},
		{"sampling_script": alertVer.ID},
		{"sampling_script": deployVer.ID},
		{"sampling_script": otherProjScript.ID},
		{"alert_script": samplingVer.ID},
		{"error_group_script": alertVer.ID},
	} {
		w.owner.must(422, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"otel": bad}, nil)
	}

	// Member CAN still update non-script OTel fields while preserving owner-bound scripts,
	// and CANNOT clear the scripts via "" or otel: null.
	var memPatched core.Service
	member.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
		"otel": map[string]any{"slow_threshold_ms": 350},
	}, &memPatched)
	if memPatched.OTel == nil || memPatched.OTel.SlowThresholdMS != 350 || memPatched.OTel.SamplingScript != samplingVer.ID {
		t.Fatalf("member partial patch broke scripts: %+v", memPatched.OTel)
	}
	member.must(403, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
		"otel": map[string]any{"sampling_script": ""},
	}, nil)
	member.must(403, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"otel": nil}, nil)
}

func TestServiceOTelPartialPatchAndClear(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.Moe = otelHookMoe{} })
	w := setupWorld(t, h)

	var script core.ScriptVersion
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/scripts", map[string]any{
		"name":   "sample",
		"kind":   "otel_sampling",
		"source": "export default () => ({})",
	}, &script)

	// Set a rich initial OTel configuration.
	var initSvc core.Service
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
		"otel": map[string]any{
			"mode":                    "on",
			"service_name":            "checkout-api",
			"protocol":                "grpc",
			"traces_sampler_ratio":    0.5,
			"slow_threshold_ms":       250,
			"store_normal_ratio":      0.25,
			"signals":                 []string{"traces", "metrics"},
			"include_previews":        true,
			"edge_tracing":            true,
			"browser_rum":             true,
			"browser_allowed_origins": []string{"https://shop.example.com"},
			"sampling_script":         script.ID,
		},
	}, &initSvc)

	// Partial PATCH updates only slow_threshold_ms and preserves every untouched field.
	var patched core.Service
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
		"otel": map[string]any{"slow_threshold_ms": 300},
	}, &patched)
	o := patched.OTel
	if o == nil ||
		o.SlowThresholdMS != 300 ||
		o.Mode != core.OTelModeOn ||
		o.ServiceName != "checkout-api" ||
		o.Protocol != core.OTelSDKProtocolGRPC ||
		o.TracesSamplerRatio == nil || *o.TracesSamplerRatio != 0.5 ||
		o.StoreNormalRatio == nil || *o.StoreNormalRatio != 0.25 ||
		!slices.Equal(o.Signals, []string{"traces", "metrics"}) ||
		!o.IncludePreviews ||
		!o.EdgeTracing ||
		!o.BrowserRUM ||
		!slices.Equal(o.BrowserAllowedOrigins, []string{"https://shop.example.com"}) ||
		o.SamplingScript != script.ID {
		t.Fatalf("partial patch clobbered fields: %+v", o)
	}

	// Unknown field in otel sub-object is strictly rejected.
	w.owner.must(422, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
		"otel": map[string]any{"slow_ms": 300},
	}, nil)

	// {"otel": null} clears OTel settings completely.
	var cleared core.Service
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"otel": nil}, &cleared)
	if cleared.OTel != nil {
		t.Fatalf("expected otel=nil after null patch, got %+v", cleared.OTel)
	}
}

func TestOTelDestinationTestDedicatedRateLimiter(t *testing.T) {
	probeSrv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusOK)
	}))
	defer probeSrv.Close()

	h := newHarness(t)
	ts, err := otelstore.Open(t.TempDir())
	must(t, err)
	t.Cleanup(func() { _ = ts.Close() })
	h.s.d.OTel = otel.New(otel.Config{
		Store:        h.db,
		Telemetry:    ts,
		Box:          h.box,
		AllowPrivate: true,
		RootCAs:      probeSrv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		DataDir:      t.TempDir(),
	})
	w := setupWorld(t, h)

	var dest otel.DestinationView
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/otel-destinations", map[string]any{
		"name":        "Axiom",
		"target_type": "external",
		"protocol":    "http",
		"endpoint":    probeSrv.URL,
		"signals":     []string{"traces"},
		"enabled":     true,
	}, &dest)

	// Cross-org destination ID returns 404 before consuming any rate limit.
	otherOrg := newOrg(t, w.owner, "Other")
	w.owner.must(404, "POST", "/orgs/"+otherOrg+"/otel-destinations/"+dest.ID+"/test", nil, nil)

	// Exhaust the dedicated 10/min OTel test limiter.
	for i := range otelTestsPerMinute {
		var res core.OTelDestinationTestResult
		w.owner.must(200, "POST", "/orgs/"+w.orgA+"/otel-destinations/"+dest.ID+"/test", nil, &res)
		if !res.OK {
			t.Fatalf("probe %d failed: %+v", i, res)
		}
	}
	var errOut errorBody
	r := w.owner.must(429, "POST", "/orgs/"+w.orgA+"/otel-destinations/"+dest.ID+"/test", nil, &errOut)
	if r.header.Get("Retry-After") == "" || !strings.Contains(errOut.Error.Message, "OpenTelemetry") {
		t.Fatalf("unexpected 429 response: headers=%v body=%+v", r.header, errOut)
	}
	// Exhausting OTel destination probes must not consume the variable reveal / account admin limiter.
	var rev struct {
		Value string `json:"value"`
	}
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables/"+w.variable+"/reveal", nil, &rev)
	if rev.Value != secretA {
		t.Fatalf("reveal after otel rate limit = %q", rev.Value)
	}
}

func TestPortableImportOTelOverwriteAndScripts(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.Moe = otelHookMoe{} })
	spy := &spyOTelManager{OTelManager: h.s.d.OTel}
	h.s.d.OTel = spy
	w := setupWorld(t, h)
	member := h.login("member@example.com", "member password")
	ctx := context.Background()

	// Create an OTel sampling script in org A's project.
	var script core.ScriptVersion
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/scripts", map[string]any{
		"name":   "sample",
		"kind":   "otel_sampling",
		"source": "export default () => ({})",
	}, &script)

	// Set initial OTel on web-frontend, export it, modify OTel in doc, and verify dry-run + overwrite.
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{
		"otel": map[string]any{"mode": "on", "slow_threshold_ms": 200},
	}, nil)
	spy.notified.Store(0)

	doc, _ := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	ds := docService(t, doc, "web-frontend")
	ds.ExtraPorts = []int{4318, 4317}
	ds.OTel = &core.ServiceOTel{
		Mode:            core.OTelModeOn,
		ServiceName:     "shop-web",
		SlowThresholdMS: 450,
		SamplingScript:  script.ID,
	}

	// Non-owner cannot import a service with an OTel script (dry-run or apply).
	memPlan := importDoc(t, member, w.orgA, 200, map[string]any{"document": doc, "conflict": "overwrite"}, false)
	if it := memPlan.find(t, "service", "web-frontend"); it.Status != statusConflict || !strings.Contains(it.Reason, "owners") {
		t.Fatalf("member import should be refused as conflict: %+v", it)
	}
	if spy.notified.Load() != 0 {
		t.Fatalf("refused member import should not notify OTel")
	}

	// Owner dry-run preview surfaces otel + extra_ports changes and script ID without writing or notifying.
	dryPlan := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": doc, "conflict": "overwrite"}, true)
	drySvc := dryPlan.find(t, "service", "web-frontend")
	if drySvc.Action != actionUpdate || !slices.Contains(drySvc.Changes, "otel") || !slices.Contains(drySvc.Changes, "extra_ports") {
		t.Fatalf("dry-run missing otel/extra_ports diff: %+v", drySvc)
	}
	otelDetail, _ := drySvc.Details["otel"].(map[string]any)
	if otelDetail["service_name"] != "shop-web" || otelDetail["sampling_script"] != script.ID {
		t.Fatalf("dry-run details missing otel summary/script: %+v", drySvc.Details)
	}
	if _, ok := drySvc.Details["extra_ports"]; !ok {
		t.Fatalf("dry-run details missing extra_ports: %+v", drySvc.Details)
	}
	if spy.notified.Load() != 0 {
		t.Fatalf("dry-run must not notify OTel")
	}

	// Owner overwrite applies OTel + ExtraPorts changes and notifies OTel once after commit.
	applied := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": doc, "conflict": "overwrite"}, false)
	if it := applied.find(t, "service", "web-frontend"); it.Action != actionUpdate {
		t.Fatalf("overwrite apply failed: %+v", it)
	}
	got, err := h.db.Org(w.orgA).Service(ctx, w.svc)
	must(t, err)
	if !slices.Equal(got.ExtraPorts, []int{4317, 4318}) {
		t.Fatalf("overwritten service extra_ports = %v", got.ExtraPorts)
	}
	if got.OTel == nil || got.OTel.ServiceName != "shop-web" || got.OTel.SlowThresholdMS != 450 || got.OTel.SamplingScript != script.ID {
		t.Fatalf("overwritten service otel = %+v", got.OTel)
	}
	if spy.notified.Load() != 1 {
		t.Fatalf("overwrite should notify OTel once, got %d", spy.notified.Load())
	}

	// applySafe clones ExtraPorts and OTel cleanly without mutating cur.
	cur := &core.Service{Name: "a", Port: 3000, ExtraPorts: []int{4317}, OTel: &core.ServiceOTel{Mode: core.OTelModeOff}}
	want := &core.Service{Name: "a", Port: 3000, ExtraPorts: []int{4317, 4318}, OTel: &core.ServiceOTel{Mode: core.OTelModeOn, Signals: []string{"traces"}}}
	merged := applySafe(cur, want)
	if !slices.Equal(merged.ExtraPorts, []int{4317, 4318}) || merged.OTel == nil || merged.OTel.Mode != core.OTelModeOn {
		t.Fatalf("applySafe = %+v", merged)
	}
	merged.ExtraPorts[0] = 9999
	merged.OTel.Signals[0] = "logs"
	if want.ExtraPorts[0] != 4317 || want.OTel.Signals[0] != "traces" {
		t.Fatal("applySafe shared mutable slices with want")
	}

	// Non-owner cannot import a service with an OTel script on create either.
	otherOrg := newOrg(t, w.owner, "MemberTarget")
	w.owner.must(201, "POST", "/orgs/"+otherOrg+"/members", map[string]string{"email": "member@example.com", "role": "member"}, nil)
	memCreate := importDoc(t, member, otherOrg, 200, map[string]any{"document": doc}, false)
	if it := memCreate.find(t, "service", "web-frontend"); it.Status != statusConflict || !strings.Contains(it.Reason, "owners") {
		t.Fatalf("member create import should be refused as conflict: %+v", it)
	}
	if spy.notified.Load() != 1 {
		t.Fatalf("refused member create import should not notify OTel, got %d", spy.notified.Load())
	}
}
