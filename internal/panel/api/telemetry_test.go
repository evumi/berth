package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func TestTelemetry3YearAPIsAndPlatformSettings(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	w := setupWorld(t, h)

	telStore, err := telemetry.Open(t.TempDir(), telemetry.Options{
		SealGrace: 24 * time.Hour,
		Now:       func() time.Time { return h.s.now().UTC() },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = telStore.Close() })

	telMgr := telemetry.NewManager(telemetry.ManagerConfig{
		MainStore: h.db,
		Store:     telStore,
		Box:       h.box,
		Now:       func() time.Time { return h.s.now().UTC() },
	})
	if err := telMgr.BackfillFromMainStore(ctx); err != nil {
		t.Fatal(err)
	}
	h.s.d.Telemetry = telMgr
	h.s.d.WAF = fakeWAFManager{}

	// 1. Platform telemetry settings: non-admin rejected, admin updates 3-year limits & seals S3 creds.
	h.createUser("nonadmin@example.com", "correct-horse-battery-staple")
	nonAdmin := h.login("nonadmin@example.com", "correct-horse-battery-staple")
	rForbidden := nonAdmin.do(http.MethodGet, "/platform/telemetry", nil)
	if rForbidden.status != http.StatusForbidden {
		t.Fatalf("non-admin GET /platform/telemetry = %d, want 403", rForbidden.status)
	}
	rGet := w.owner.do(http.MethodGet, "/platform/telemetry", nil)
	if rGet.status != http.StatusOK || rGet.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /platform/telemetry = %d cc=%q", rGet.status, rGet.header.Get("Cache-Control"))
	}

	rPut := w.owner.do(http.MethodPut, "/platform/telemetry", map[string]any{
		"edge_hot_days":      60,
		"edge_warm_days":     1095,
		"metrics_1h_days":    90,
		"metrics_warm_days":  1095,
		"otel_warm_days":     1095,
		"waf_warm_days":      1095,
		"warm_max_mb_per_org": 1024,
		"cold_archive": map[string]any{
			"mode":                 "s3",
			"datasets":             []string{"otel-traces", "waf-events"},
			"retention_days":       1095,
			"max_local_mb_per_org": 2048,
			"encryption":           "encrypted",
			"overflow_policy":      "fifo_with_alert",
			"s3": map[string]any{
				"endpoint": "https://r2.example.com",
				"bucket":   "berth-cold",
				"prefix":   "archive",
			},
		},
		"s3_access_key": "AKIAEXAMPLE1234",
		"s3_secret_key": "super-secret-value-never-leaked",
	})
	if rPut.status != http.StatusOK {
		t.Fatalf("PUT /platform/telemetry = %d: %s", rPut.status, rPut.body)
	}
	if strings.Contains(string(rPut.body), "super-secret-value-never-leaked") || strings.Contains(string(rPut.body), "AKIAEXAMPLE1234") {
		t.Fatalf("PUT /platform/telemetry leaked secret credentials in response: %s", rPut.body)
	}
	var pv telemetry.PlatformView
	rPut.json(t, &pv)
	if pv.Settings.EdgeWarmDays != 1095 || !pv.Settings.ColdArchive.S3.CredentialsConfigured || pv.Settings.ColdArchive.S3.AccessKeyLast4 != "1234" {
		t.Fatalf("unexpected platform view: %+v", pv.Settings)
	}

	// 2. Seed historical telemetry across 2 years ago (~400d) and roll up into warm yearly shards.
	orgA, err := h.db.Org(w.orgA).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := h.s.now().UTC()
	old400d := now.Add(-400 * 24 * time.Hour).Truncate(time.Hour)

	if err := telStore.MergeEdgeTraffic(ctx, w.orgA, orgA.Slug, []core.EdgeTrafficBucket{
		{ServiceID: w.svc, EnvironmentID: w.prod, Hour: old400d, Requests: 500, Pages: 400, Bytes: 20000},
	}); err != nil {
		t.Fatal(err)
	}
	if err := telStore.PutServiceMetrics(ctx, w.orgA, orgA.Slug, []telemetry.ServiceMetricSample{
		{InstanceID: "ins_old", ServiceID: w.svc, EnvironmentID: w.prod, NodeID: "nod_1", At: old400d, CPUMilli: 250, MemoryMB: 512, NetRxBytes: 4096, NetTxBytes: 2048},
	}); err != nil {
		t.Fatal(err)
	}
	if err := telStore.PutHTTPMetrics(ctx, w.orgA, orgA.Slug, []store.HTTPMetric{
		{ServiceID: w.svc, EnvironmentID: w.prod, NodeID: "nod_1", Router: "r1", At: old400d, LastSample: old400d, Seconds: 60, Statuses: map[int]int64{200: 300, 500: 5}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := telStore.AddWAFEvents(ctx, w.orgA, orgA.Slug, []core.WAFEvent{
		{ID: "waf_old_1", OrgID: w.orgA, ProjectID: w.project, ServiceID: w.svc, EnvironmentID: w.prod, At: old400d, Action: "block", Matches: []core.WAFMatch{{RuleID: 942100}}},
	}); err != nil {
		t.Fatal(err)
	}

	if err := telStore.RollupEdgeTrafficDaily(ctx, w.orgA, orgA.Slug, now); err != nil {
		t.Fatal(err)
	}
	if err := telStore.RollupServiceMetrics(ctx, w.orgA, orgA.Slug, now); err != nil {
		t.Fatal(err)
	}
	if err := telStore.RollupHTTPMetrics(ctx, w.orgA, orgA.Slug, now); err != nil {
		t.Fatal(err)
	}
	if err := telStore.RollupWAFDaily(ctx, w.orgA, orgA.Slug, now); err != nil {
		t.Fatal(err)
	}

	// 3. Edge traffic 3y range returns warm data from 400 days ago.
	rEdge := w.owner.do(http.MethodGet, "/orgs/"+w.orgA+"/services/"+w.svc+"/edge-traffic?range=3y", nil)
	if rEdge.status != http.StatusOK {
		t.Fatalf("GET edge-traffic 3y = %d: %s", rEdge.status, rEdge.body)
	}
	var edgeRep core.EdgeTrafficReport
	rEdge.json(t, &edgeRep)
	if edgeRep.Summary.Requests != 500 {
		t.Fatalf("edge 3y requests = %d, want 500", edgeRep.Summary.Requests)
	}

	// 4. Service metrics 3y (since = 500d ago) routes to 1d warm tier.
	since500d := now.Add(-500 * 24 * time.Hour).Format(time.RFC3339)
	rSvcM := w.owner.do(http.MethodGet, "/orgs/"+w.orgA+"/services/"+w.svc+"/metrics?since="+since500d, nil)
	if rSvcM.status != http.StatusOK {
		t.Fatalf("GET service metrics 3y = %d: %s", rSvcM.status, rSvcM.body)
	}
	var svcM serviceMetricsResp
	rSvcM.json(t, &svcM)
	if svcM.ResolutionSeconds != 86400 || svcM.Tier != "warm" || len(svcM.Series) != 1 || svcM.Series[0].CPUMilliMax != 250 {
		t.Fatalf("unexpected service metrics 3y: %+v", svcM)
	}

	// 5. HTTP metrics 3y routes to 1d warm tier.
	rHTTP := w.owner.do(http.MethodGet, "/orgs/"+w.orgA+"/services/"+w.svc+"/http-metrics?since="+since500d, nil)
	if rHTTP.status != http.StatusOK {
		t.Fatalf("GET http-metrics 3y = %d: %s", rHTTP.status, rHTTP.body)
	}
	var httpM httpMetricsResponse
	rHTTP.json(t, &httpM)
	if httpM.ResolutionSeconds != 86400 || httpM.Tier != "warm" || len(httpM.Points) != 1 || httpM.Points[0].Requests != 305 {
		t.Fatalf("unexpected http metrics 3y: %+v", httpM)
	}

	// 6. WAF 3y trend returns warm daily rollup from 400 days ago.
	rWAFTrend := w.owner.do(http.MethodGet, "/orgs/"+w.orgA+"/projects/"+w.project+"/waf/trend?range=3y", nil)
	if rWAFTrend.status != http.StatusOK {
		t.Fatalf("GET waf trend 3y = %d: %s", rWAFTrend.status, rWAFTrend.body)
	}
	var wafTrend struct {
		Range string              `json:"range"`
		Items []core.WAFDailyStat `json:"items"`
	}
	rWAFTrend.json(t, &wafTrend)
	if wafTrend.Range != "3y" || len(wafTrend.Items) != 2 || wafTrend.Items[0].RuleID != 0 || wafTrend.Items[0].Count != 1 || wafTrend.Items[1].RuleID != 942100 || wafTrend.Items[1].Count != 1 {
		t.Fatalf("unexpected waf trend 3y: %+v", wafTrend)
	}

	// 7. Cross-tenant isolation: another org cannot query orgA's 3y telemetry.
	h.createUser("other-org-tel@example.com", "correct-horse-battery-staple")
	cOther := h.login("other-org-tel@example.com", "correct-horse-battery-staple")
	var orgBResp struct {
		Org core.Org `json:"org"`
	}
	cOther.must(201, http.MethodPost, "/orgs", map[string]any{"name": "Other Org", "slug": "other123"}, &orgBResp)
	if r := cOther.do(http.MethodGet, "/orgs/"+orgBResp.Org.ID+"/services/"+w.svc+"/edge-traffic?range=3y", nil); r.status != http.StatusNotFound {
		t.Fatalf("cross-tenant edge-traffic = %d, want 404", r.status)
	}
	if r := cOther.do(http.MethodGet, "/orgs/"+orgBResp.Org.ID+"/projects/"+w.project+"/waf/trend?range=3y", nil); r.status != http.StatusNotFound {
		t.Fatalf("cross-tenant waf trend = %d, want 404", r.status)
	}

	// 8. Node metrics 3y warm rollup.
	node := &core.Node{ID: "nod_warm_1", Name: "warm-node", Status: "online"}
	if err := h.db.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	if err := telStore.PutNodeMetrics(ctx, []store.NodeMetricPoint{{
		NodeID: node.ID, At: old400d, Detailed: true, TotalMB: 8192, UsedMB: 4096, WorkloadsMB: 2048,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := telStore.RollupNodeMetrics(ctx, now); err != nil {
		t.Fatal(err)
	}
	rNodeM := w.owner.do(http.MethodGet, "/nodes/"+node.ID+"/metrics?since="+since500d, nil)
	if rNodeM.status != http.StatusOK {
		t.Fatalf("GET node metrics 3y = %d: %s", rNodeM.status, rNodeM.body)
	}
	var nodeM struct {
		Points            []nodeMemory `json:"points"`
		ResolutionSeconds int          `json:"resolution_seconds"`
		Tier              string       `json:"tier"`
	}
	rNodeM.json(t, &nodeM)
	if nodeM.ResolutionSeconds != 86400 || nodeM.Tier != "warm" || len(nodeM.Points) != 1 || nodeM.Points[0].UsedMBMax != 4096 {
		t.Fatalf("unexpected node metrics 3y: %+v", nodeM)
	}
}
