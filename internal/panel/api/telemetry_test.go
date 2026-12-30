package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/parquet-go/parquet-go/compress/zstd"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/coldarchive"
	"github.com/evumi/berth/internal/panel/duckquery"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/telemetry"
)

func TestTelemetry3YearAPIsAndPlatformSettings(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	w := setupWorld(t, h)

	telDir := t.TempDir()
	telStore, err := telemetry.Open(telDir, telemetry.Options{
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
	coldMgr := coldarchive.New(coldarchive.Config{
		DataDir:   telDir,
		MainStore: h.db,
		Telemetry: telMgr,
		Box:       h.box,
		Now:       func() time.Time { return h.s.now().UTC() },
	})
	telMgr.SetColdArchive(coldMgr)
	if err := telMgr.BackfillFromMainStore(ctx); err != nil {
		t.Fatal(err)
	}
	h.s.d.Telemetry = telMgr
	h.s.d.ColdArchive = coldMgr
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
		"s3_access_key": "AKIAIOSFODNN7EXA1234",
		"s3_secret_key": "super-secret-value-never-leaked",
	})
	if rPut.status != http.StatusOK {
		t.Fatalf("PUT /platform/telemetry = %d: %s", rPut.status, rPut.body)
	}
	if strings.Contains(string(rPut.body), "super-secret-value-never-leaked") || strings.Contains(string(rPut.body), "AKIAIOSFODNN7EXA1234") {
		t.Fatalf("PUT /platform/telemetry leaked secret credentials in response: %s", rPut.body)
	}
	var pv telemetry.PlatformView
	rPut.json(t, &pv)
	if pv.Settings.EdgeWarmDays != 1095 || !pv.Settings.ColdArchive.S3.CredentialsConfigured || pv.Settings.ColdArchive.S3.AccessKeyLast4 != "1234" {
		t.Fatalf("unexpected platform view: %+v", pv.Settings)
	}

	// Changing S3 endpoint without re-entering credentials must fail with 400 (prevents credential exfiltration).
	rExfil := w.owner.do(http.MethodPut, "/platform/telemetry", map[string]any{
		"edge_hot_days":       60,
		"edge_warm_days":      1095,
		"metrics_1h_days":     90,
		"metrics_warm_days":   1095,
		"otel_warm_days":      1095,
		"waf_warm_days":       1095,
		"warm_max_mb_per_org": 1024,
		"cold_archive": map[string]any{
			"mode":                 "s3",
			"datasets":             []string{"otel-traces", "waf-events"},
			"retention_days":       1095,
			"max_local_mb_per_org": 2048,
			"encryption":           "encrypted",
			"overflow_policy":      "fifo_with_alert",
			"s3": map[string]any{
				"endpoint": "https://attacker.example.com",
				"bucket":   "berth-cold",
				"prefix":   "archive",
			},
		},
	})
	if rExfil.status != http.StatusUnprocessableEntity {
		t.Fatalf("PUT /platform/telemetry endpoint change without creds = %d, want 422: %s", rExfil.status, rExfil.body)
	}

	// Clearing S3 credentials while mode=s3 must fail validation WITHOUT deleting saved credentials!
	rBadClear := w.owner.do(http.MethodPut, "/platform/telemetry", map[string]any{
		"edge_hot_days":        60,
		"edge_warm_days":       1095,
		"metrics_1h_days":      90,
		"metrics_warm_days":    1095,
		"otel_warm_days":       1095,
		"waf_warm_days":        1095,
		"warm_max_mb_per_org":  1024,
		"clear_s3_credentials": true,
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
	})
	if rBadClear.status != http.StatusUnprocessableEntity {
		t.Fatalf("PUT /platform/telemetry clear creds while s3 enabled = %d, want 422: %s", rBadClear.status, rBadClear.body)
	}
	var pvAfter telemetry.PlatformView
	w.owner.must(200, http.MethodGet, "/platform/telemetry", nil, &pvAfter)
	if !pvAfter.Settings.ColdArchive.S3.CredentialsConfigured || pvAfter.Settings.ColdArchive.S3.AccessKeyLast4 != "1234" {
		t.Fatalf("failed clear_s3_credentials deleted saved credentials: %+v", pvAfter.Settings.ColdArchive.S3)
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
	var orgB core.Org
	cOther.must(201, http.MethodPost, "/orgs", map[string]any{"name": "Other Org", "slug": "other123"}, &orgB)
	if r := cOther.do(http.MethodGet, "/orgs/"+orgB.ID+"/services/"+w.svc+"/edge-traffic?range=3y", nil); r.status != http.StatusNotFound {
		t.Fatalf("cross-tenant edge-traffic = %d, want 404", r.status)
	}
	if r := cOther.do(http.MethodGet, "/orgs/"+orgB.ID+"/projects/"+w.project+"/waf/trend?range=3y", nil); r.status != http.StatusNotFound {
		t.Fatalf("cross-tenant waf trend = %d, want 404", r.status)
	}

	// 8. Node metrics 3y warm rollup.
	node := &core.Node{ID: "nod_warm_1", Name: "warm-node", Status: "online"}
	if err := h.db.System().UpsertNode(ctx, node); err != nil {
		t.Fatal(err)
	}
	headscale := 100
	if err := telStore.PutNodeMetrics(ctx, []store.NodeMetricPoint{{
		NodeID: node.ID, At: old400d, Detailed: true, TotalMB: 8192, UsedMB: 4096, WorkloadsMB: 1948, HeadscaleMB: &headscale,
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
	if nodeM.ResolutionSeconds != 86400 || nodeM.Tier != "warm" || len(nodeM.Points) != 1 || nodeM.Points[0].UsedMBMax != 4096 || nodeM.Points[0].OtherMB != 2048 ||
		nodeM.Points[0].HeadscaleMB == nil || *nodeM.Points[0].HeadscaleMB != 100 {
		t.Fatalf("unexpected node metrics 3y: %+v", nodeM)
	}

	// 9. Cold Parquet archive API: archive local WAF events, list partitions, lookup by request_id, export decrypted .parquet, verify cross-tenant isolation.
	if err := telStore.AddWAFEvents(ctx, w.orgA, orgA.Slug, []core.WAFEvent{
		{ID: "waf_cold_api_1", OrgID: w.orgA, ProjectID: w.project, ServiceID: w.svc, EnvironmentID: w.prod, At: old400d, RequestID: "req_cold_api_99", Host: "api.test", Method: "POST", Action: "block"},
	}); err != nil {
		t.Fatal(err)
	}
	coldCfg := core.DefaultTelemetryPlatform()
	coldCfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	coldCfg.ColdArchive.Datasets = []string{core.ColdDatasetWAFEvents}
	coldCfg.ColdArchive.RetentionDays = 1095
	coldCfg.ColdArchive.Encryption = core.ColdArchiveEncEncrypted
	if err := coldMgr.RunOrgArchive(ctx, w.orgA, orgA.Slug, coldCfg, now); err != nil {
		t.Fatal(err)
	}

	rArchList := w.owner.do(http.MethodGet, "/orgs/"+w.orgA+"/telemetry/archives?dataset=waf-events", nil)
	if rArchList.status != http.StatusOK || rArchList.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET telemetry/archives = %d cc=%q body=%s", rArchList.status, rArchList.header.Get("Cache-Control"), rArchList.body)
	}
	var archList struct {
		Items []core.ColdArchivePartition `json:"items"`
	}
	rArchList.json(t, &archList)
	if len(archList.Items) != 1 || !archList.Items[0].Encrypted {
		t.Fatalf("unexpected archive list: %+v", archList.Items)
	}
	dayUTC := archList.Items[0].DayUTC

	// Single-day lookup by request_id returns matching JSON row.
	rLookup := w.owner.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/archives/export", map[string]any{
		"dataset":    "waf-events",
		"day_utc":    dayUTC,
		"request_id": "req_cold_api_99",
	})
	if rLookup.status != http.StatusOK {
		t.Fatalf("POST archive lookup = %d: %s", rLookup.status, rLookup.body)
	}
	if !strings.Contains(string(rLookup.body), `"event_id":"waf_cold_api_1"`) || strings.Contains(string(rLookup.body), `"OrgID"`) || strings.Contains(string(rLookup.body), `"org_id"`) {
		t.Fatalf("expected snake_case lookup JSON without org_id, got %s", rLookup.body)
	}
	var lookupResp struct {
		Items []coldarchive.WAFEventRow `json:"items"`
	}
	rLookup.json(t, &lookupResp)
	if len(lookupResp.Items) != 1 || lookupResp.Items[0].EventID != "waf_cold_api_1" {
		t.Fatalf("unexpected archive lookup: %+v", lookupResp.Items)
	}

	// Full decrypted Parquet download returns valid PAR1 bytes.
	rDl := w.owner.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/archives/export", map[string]any{
		"dataset": "waf-events",
		"day_utc": dayUTC,
	})
	if rDl.status != http.StatusOK || !bytes.HasPrefix(rDl.body, []byte("PAR1")) || !bytes.HasSuffix(rDl.body, []byte("PAR1")) {
		t.Fatalf("POST archive parquet download = %d len=%d", rDl.status, len(rDl.body))
	}

	// Cross-tenant isolation: orgB sees 0 partitions and gets 404 exporting orgA's day.
	rOtherArch := cOther.do(http.MethodGet, "/orgs/"+orgB.ID+"/telemetry/archives", nil)
	if rOtherArch.status != http.StatusOK {
		t.Fatalf("orgB list archives = %d", rOtherArch.status)
	}
	var otherList struct {
		Items []core.ColdArchivePartition `json:"items"`
	}
	rOtherArch.json(t, &otherList)
	if len(otherList.Items) != 0 {
		t.Fatalf("orgB saw %d archives, want 0", len(otherList.Items))
	}
	if r := cOther.do(http.MethodPost, "/orgs/"+orgB.ID+"/telemetry/archives/export", map[string]any{
		"dataset": "waf-events",
		"day_utc": dayUTC,
	}); r.status != http.StatusNotFound {
		t.Fatalf("orgB export orgA day = %d, want 404", r.status)
	}
	// Hard Rule #2: cross-org WAF events and stats must 404 even with TelemetryStore enabled.
	if r := cOther.do(http.MethodGet, "/orgs/"+orgB.ID+"/projects/"+w.project+"/waf/events", nil); r.status != http.StatusNotFound {
		t.Fatalf("cross-tenant waf events = %d, want 404", r.status)
	}
	if r := cOther.do(http.MethodGet, "/orgs/"+orgB.ID+"/projects/"+w.project+"/waf/stats", nil); r.status != http.StatusNotFound {
		t.Fatalf("cross-tenant waf stats = %d, want 404", r.status)
	}

	// 10. RBAC isolation: selected_projects member and org viewer cannot export org-wide archives,
	// and selected_projects member gets 404 on unauthorized project WAF events/stats.
	var proj2 struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, http.MethodPost, "/orgs/"+w.orgA+"/projects", map[string]any{"name": "Project Two", "slug": "proj-two"}, &proj2)

	h.createUser("scoped-member@example.com", "correct-horse-battery-staple")
	w.owner.must(201, http.MethodPost, "/orgs/"+w.orgA+"/members", map[string]any{
		"email":        "scoped-member@example.com",
		"role":         "member",
		"access_scope": "selected_projects",
	}, nil)
	cScoped := h.login("scoped-member@example.com", "correct-horse-battery-staple")
	if r := cScoped.do(http.MethodGet, "/orgs/"+w.orgA+"/telemetry/archives", nil); r.status != http.StatusForbidden {
		t.Fatalf("selected_projects GET telemetry/archives = %d, want 403", r.status)
	}
	if r := cScoped.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/archives/export", map[string]any{
		"dataset": "waf-events",
		"day_utc": dayUTC,
	}); r.status != http.StatusForbidden {
		t.Fatalf("selected_projects POST telemetry/archives/export = %d, want 403", r.status)
	}
	if r := cScoped.do(http.MethodGet, "/orgs/"+w.orgA+"/projects/"+proj2.Project.ID+"/waf/events", nil); r.status != http.StatusNotFound {
		t.Fatalf("selected_projects unauthorized project waf events = %d, want 404", r.status)
	}
	if r := cScoped.do(http.MethodGet, "/orgs/"+w.orgA+"/projects/"+proj2.Project.ID+"/waf/stats", nil); r.status != http.StatusNotFound {
		t.Fatalf("selected_projects unauthorized project waf stats = %d, want 404", r.status)
	}

	h.createUser("org-viewer@example.com", "correct-horse-battery-staple")
	w.owner.must(201, http.MethodPost, "/orgs/"+w.orgA+"/members", map[string]any{
		"email": "org-viewer@example.com",
		"role":  "viewer",
	}, nil)
	cViewer := h.login("org-viewer@example.com", "correct-horse-battery-staple")
	if r := cViewer.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/archives/export", map[string]any{
		"dataset": "waf-events",
		"day_utc": dayUTC,
	}); r.status != http.StatusForbidden {
		t.Fatalf("org viewer POST telemetry/archives/export = %d, want 403", r.status)
	}
}

func TestBackfillIdempotentAndDualReadDedup(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	w := setupWorld(t, h)

	now := h.s.now().UTC()
	curHour := now.Truncate(time.Hour)
	if err := h.db.Org(w.orgA).MergeEdgeTraffic(ctx, []core.EdgeTrafficBucket{
		{ServiceID: w.svc, EnvironmentID: w.prod, Hour: curHour, Requests: 123, Pages: 100, Bytes: 4096},
	}); err != nil {
		t.Fatal(err)
	}

	telDir := t.TempDir()
	telStore, err := telemetry.Open(telDir, telemetry.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = telStore.Close() })

	telMgr := telemetry.NewManager(telemetry.ManagerConfig{
		MainStore: h.db,
		Store:     telStore,
		Box:       h.box,
		Now:       func() time.Time { return now },
	})
	if err := telMgr.BackfillFromMainStore(ctx); err != nil {
		t.Fatal(err)
	}

	// Simulate interrupted migration (global marker deleted) and retry backfill:
	// per-org backfill_done_v1 in hot.db MUST prevent double-counting edge traffic!
	if err := h.db.System().DeleteSystemSetting(ctx, "telemetry.migrated_v1"); err != nil {
		t.Fatal(err)
	}
	telMgr2 := telemetry.NewManager(telemetry.ManagerConfig{
		MainStore: h.db,
		Store:     telStore,
		Box:       h.box,
		Now:       func() time.Time { return now },
	})
	// Before telMgr2 runs backfill (IsMigrated() == false), dual-read MUST deduplicate
	// overlapping hours between telemetry.Store and legacy table (123, not 246)!
	h.s.d.Telemetry = telMgr2
	rDual := w.owner.do(http.MethodGet, "/orgs/"+w.orgA+"/services/"+w.svc+"/edge-traffic?range=24h", nil)
	if rDual.status != http.StatusOK {
		t.Fatalf("dual-read edge-traffic = %d: %s", rDual.status, rDual.body)
	}
	var dualRep core.EdgeTrafficReport
	rDual.json(t, &dualRep)
	if dualRep.Summary.Requests != 123 {
		t.Fatalf("dual-read edge-traffic requests = %d, want 123 (no double-count)", dualRep.Summary.Requests)
	}

	// Now retry backfill on telMgr2: per-org marker skips orgA, keeping requests == 123!
	if err := telMgr2.BackfillFromMainStore(ctx); err != nil {
		t.Fatal(err)
	}
	rAfter := w.owner.do(http.MethodGet, "/orgs/"+w.orgA+"/services/"+w.svc+"/edge-traffic?range=24h", nil)
	if rAfter.status != http.StatusOK {
		t.Fatalf("post-retry edge-traffic = %d: %s", rAfter.status, rAfter.body)
	}
	var afterRep core.EdgeTrafficReport
	rAfter.json(t, &afterRep)
	if afterRep.Summary.Requests != 123 {
		t.Fatalf("post-retry edge-traffic requests = %d, want 123 (idempotent backfill)", afterRep.Summary.Requests)
	}
}

func TestTelemetryS3TwoPutBypassBlockedAndWarmSyncOnFreshPanel(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	telStore, err := telemetry.Open(t.TempDir(), telemetry.Options{
		Now: h.s.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer telStore.Close()
	telMgr := telemetry.NewManager(telemetry.ManagerConfig{
		Store:     telStore,
		MainStore: h.db,
		Box:       h.box,
		Now:       h.s.now,
	})
	h.s.d.Telemetry = telMgr

	// Fresh panel: "otel" setting does not exist yet in system_settings.
	// Saving otel_warm_days = 1095 via PUT /platform/telemetry must synchronize "otel" too.
	cfg := core.DefaultTelemetryPlatform()
	cfg.OTelWarmDays = 1095
	cfg.ColdArchive.Mode = core.ColdArchiveModeS3
	cfg.ColdArchive.S3.Endpoint = "https://r2-good.example.com"
	cfg.ColdArchive.S3.Bucket = "berth-cold"
	r1 := w.owner.do(http.MethodPut, "/platform/telemetry", map[string]any{
		"edge_hot_days":       cfg.EdgeHotDays,
		"edge_warm_days":      cfg.EdgeWarmDays,
		"metrics_1h_days":     cfg.Metrics1hDays,
		"metrics_warm_days":   cfg.MetricsWarmDays,
		"otel_warm_days":      cfg.OTelWarmDays,
		"waf_warm_days":       cfg.WAFWarmDays,
		"warm_max_mb_per_org": cfg.WarmMaxMBPerOrg,
		"cold_archive":        cfg.ColdArchive,
		"s3_access_key":       "AKIAINITIAL1234567890",
		"s3_secret_key":       "secret-initial-value",
	})
	if r1.status != http.StatusOK {
		t.Fatalf("initial PUT /platform/telemetry = %d: %s", r1.status, r1.body)
	}
	rawOtel, err := h.db.System().SystemSetting(ctx, "otel")
	if err != nil {
		t.Fatalf("expected otel setting created by warm sync, got err=%v", err)
	}
	var syncedOtel core.OTelPlatform
	if err := json.Unmarshal(rawOtel, &syncedOtel); err != nil || syncedOtel.WarmRetentionDays != 1095 {
		t.Fatalf("synced otel warm_retention_days = %d (err=%v), want 1095", syncedOtel.WarmRetentionDays, err)
	}

	// Attempt 2-PUT endpoint-change bypass:
	// PUT A: switch to local and clear endpoint while keeping stored credentials.
	cfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	cfg.ColdArchive.S3.Endpoint = ""
	cfg.ColdArchive.S3.Bucket = ""
	rA := w.owner.do(http.MethodPut, "/platform/telemetry", cfg)
	if rA.status != http.StatusOK {
		t.Fatalf("PUT A (pause to local) = %d: %s", rA.status, rA.body)
	}
	// PUT B: repoint to attacker endpoint without re-entering credentials -> MUST be rejected (422).
	cfg.ColdArchive.Mode = core.ColdArchiveModeS3
	cfg.ColdArchive.S3.Endpoint = "https://attacker.example.com"
	cfg.ColdArchive.S3.Bucket = "attacker-bucket"
	rB := w.owner.do(http.MethodPut, "/platform/telemetry", cfg)
	if rB.status != http.StatusUnprocessableEntity {
		t.Fatalf("2-PUT endpoint bypass returned %d, want 422: %s", rB.status, rB.body)
	}
}

func TestDeleteServicePurgesHotWarmAndColdTelemetry(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	w := setupWorld(t, h)
	dataDir := t.TempDir()
	now := h.s.now().UTC()
	oldDay := now.Add(-48 * time.Hour).Truncate(time.Hour)

	telStore, err := telemetry.Open(dataDir, telemetry.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = telStore.Close() })
	telMgr := telemetry.NewManager(telemetry.ManagerConfig{
		MainStore: h.db,
		Store:     telStore,
		Box:       h.box,
		Now:       func() time.Time { return now },
	})
	coldMgr := coldarchive.New(coldarchive.Config{
		DataDir:   dataDir,
		MainStore: h.db,
		Telemetry: telMgr,
		Box:       h.box,
		Now:       func() time.Time { return now },
	})
	telMgr.SetColdArchive(coldMgr)
	h.s.d.Telemetry = telMgr
	h.s.d.ColdArchive = coldMgr

	orgA, err := h.db.Org(w.orgA).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Seed hot + warm + cold data for w.svc.
	if err := telStore.MergeEdgeTraffic(ctx, w.orgA, orgA.Slug, []core.EdgeTrafficBucket{{
		ServiceID: w.svc, EnvironmentID: w.prod, Hour: oldDay, Requests: 77, Pages: 50,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := telStore.AddWAFEvents(ctx, w.orgA, orgA.Slug, []core.WAFEvent{{
		ID: "waf_del_1", OrgID: w.orgA, ProjectID: w.project, ServiceID: w.svc, EnvironmentID: w.prod,
		At: oldDay, RequestID: "req_del_1", Action: "block",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := telStore.RollupEdgeTrafficDaily(ctx, w.orgA, orgA.Slug, now); err != nil {
		t.Fatal(err)
	}
	if err := telStore.RollupWAFDaily(ctx, w.orgA, orgA.Slug, now); err != nil {
		t.Fatal(err)
	}
	cfg := core.DefaultTelemetryPlatform()
	cfg.ColdArchive.Mode = core.ColdArchiveModeLocal
	if err := coldMgr.RunOrgArchive(ctx, w.orgA, orgA.Slug, cfg, now); err != nil {
		t.Fatal(err)
	}
	if parts, err := coldMgr.ListOrgPartitions(ctx, w.orgA, orgA.Slug, coldarchive.DatasetWAFEvents); err != nil || len(parts) != 1 {
		t.Fatalf("expected 1 cold archive partition before delete, got %d err=%v", len(parts), err)
	}

	// Delete service via HTTP API -> hot, warm, AND cold archive data for w.svc must all be purged!
	rDel := w.owner.do(http.MethodDelete, "/orgs/"+w.orgA+"/services/"+w.svc, nil)
	if rDel.status != http.StatusNoContent && rDel.status != http.StatusOK {
		t.Fatalf("DELETE service = %d: %s", rDel.status, rDel.body)
	}
	if got, err := telStore.EdgeTrafficDaily(ctx, w.orgA, orgA.Slug, w.svc, w.prod, oldDay.Add(-24*time.Hour), now); err != nil || len(got) != 0 {
		t.Fatalf("warm edge traffic remained after DELETE service: %d err=%v", len(got), err)
	}
	if got, err := telStore.WAFDailyTrend(ctx, w.orgA, orgA.Slug, w.project, w.svc, w.prod, oldDay.Add(-24*time.Hour), now); err != nil || len(got) != 0 {
		t.Fatalf("warm waf trend remained after DELETE service: %d err=%v", len(got), err)
	}
	if parts, err := coldMgr.ListOrgPartitions(ctx, w.orgA, orgA.Slug, coldarchive.DatasetWAFEvents); err != nil || len(parts) != 0 {
		t.Fatalf("cold archive partitions remained after DELETE service: %d err=%v", len(parts), err)
	}
}

type fakeDuckQuerier struct {
	st          duckquery.BinaryStatus
	installHits int
	inner       *duckquery.Manager
}

func (f *fakeDuckQuerier) Status() duckquery.BinaryStatus { return f.st }
func (f *fakeDuckQuerier) Install(_ context.Context) (duckquery.BinaryStatus, error) {
	f.installHits++
	f.st.Installed = true
	f.st.Source = "managed"
	return f.st, nil
}
func (f *fakeDuckQuerier) Query(ctx context.Context, orgID, orgSlug string, req duckquery.QueryRequest) (*duckquery.QueryResult, error) {
	return f.inner.Query(ctx, orgID, orgSlug, req)
}

func TestDuckDBQueryAndCompactionAPIs(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	w := setupWorld(t, h)

	telDir := t.TempDir()
	now := h.s.now().UTC()
	telStore, err := telemetry.Open(telDir, telemetry.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = telStore.Close() })
	telMgr := telemetry.NewManager(telemetry.ManagerConfig{
		MainStore: h.db, Store: telStore, Box: h.box, Now: func() time.Time { return now },
	})
	coldMgr := coldarchive.New(coldarchive.Config{
		DataDir: telDir, MainStore: h.db, Telemetry: telMgr, Box: h.box, Now: func() time.Time { return now },
	})
	telMgr.SetColdArchive(coldMgr)

	fakeBin := filepath.Join(telDir, "fake-duckdb")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	duckInner := duckquery.New(duckquery.Config{
		DataDir:             telDir,
		BinaryPath:          fakeBin,
		DisableSystemLookup: true,
		Telemetry:           telMgr,
		Stager:              coldMgr,
		Now:                 func() time.Time { return now },
		Exec: func(_ context.Context, _, _, _, _ string) ([]byte, []byte, error) {
			return []byte(`[{"total_requests":2,"unique_visitors":1}]`), nil, nil
		},
	})
	duckFake := &fakeDuckQuerier{st: duckInner.Status(), inner: duckInner}
	h.s.d.Telemetry = telMgr
	h.s.d.ColdArchive = coldMgr
	h.s.d.DuckQuery = duckFake

	// Configure local cold archive + raw ingest + HLL p=14 + DuckDB enabled via PUT /platform/telemetry.
	rPut := w.owner.do(http.MethodPut, "/platform/telemetry", map[string]any{
		"edge_hot_days":      30,
		"edge_warm_days":     1095,
		"edge_hll_precision": 14,
		"cold_archive": map[string]any{
			"mode":           "local",
			"datasets":       []string{"otel-traces", "waf-events", "edge-events"},
			"retention_days": 365,
			"encryption":     "encrypted",
		},
		"raw_ingest": map[string]any{
			"enabled":                true,
			"flush_interval_seconds": 15,
			"flush_max_rows":         16384,
			"max_buffer_mb_per_node": 128,
			"compaction_enabled":     true,
			"compaction_min_parts":   8,
			"compaction_target_mb":   128,
		},
		"duckdb_query": map[string]any{
			"enabled":         true,
			"memory_limit_mb": 1024,
			"threads":         2,
			"timeout_seconds": 30,
			"max_scan_mb":     2048,
		},
	})
	if rPut.status != http.StatusOK {
		t.Fatalf("PUT /platform/telemetry = %d: %s", rPut.status, rPut.body)
	}
	var pv struct {
		Settings core.TelemetryPlatform  `json:"settings"`
		DuckDB   *duckquery.BinaryStatus `json:"duckdb"`
	}
	rPut.json(t, &pv)
	if pv.Settings.EdgeHLLPrecision != 14 || !pv.Settings.RawIngest.Enabled || !pv.Settings.DuckDBQuery.Enabled || pv.DuckDB == nil || !pv.DuckDB.Installed {
		t.Fatalf("unexpected platform telemetry response: %+v", pv)
	}

	// Platform DuckDB install endpoint: non-admin rejected, admin succeeds.
	h.createUser("nonadmin2@example.com", "correct-horse-battery-staple")
	nonAdmin := h.login("nonadmin2@example.com", "correct-horse-battery-staple")
	viewerUser := h.createUser("viewer2@example.com", "correct-horse-battery-staple")
	if err := h.db.Org(w.orgA).AddMember(ctx, viewerUser.ID, core.RoleViewer); err != nil {
		t.Fatal(err)
	}
	viewer := h.login("viewer2@example.com", "correct-horse-battery-staple")
	if r := nonAdmin.do(http.MethodPost, "/platform/telemetry/duckdb/install", nil); r.status != http.StatusForbidden {
		t.Fatalf("non-admin duckdb install = %d, want 403", r.status)
	}
	rInst := w.owner.do(http.MethodPost, "/platform/telemetry/duckdb/install", nil)
	if rInst.status != http.StatusOK || rInst.header.Get("Cache-Control") != "no-store" || duckFake.installHits != 1 {
		t.Fatalf("admin duckdb install = %d cc=%q hits=%d", rInst.status, rInst.header.Get("Cache-Control"), duckFake.installHits)
	}

	// Ingest 2 edge-events micro-batches for orgA, verify lookup, compaction, and DuckDB query.
	orgA, err := h.db.Org(w.orgA).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dayUTC := now.Format("2006-01-02")
	encodeBatch := func(reqID string) []byte {
		var buf bytes.Buffer
		pw := parquet.NewGenericWriter[coldarchive.EdgeEventRow](&buf, parquet.Compression(&zstd.Codec{}))
		if _, err := pw.Write([]coldarchive.EdgeEventRow{{
			OrgID: w.orgA, ServiceID: w.svc, EnvironmentID: w.prod, AtNS: now.UnixNano(),
			RequestID: reqID, Host: "app.example.com", Method: "GET", Path: "/hello", RouteKey: "/hello",
			Status: 200, TrafficClass: "page",
		}}); err != nil {
			t.Fatal(err)
		}
		if err := pw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if _, err := coldMgr.IngestInlineBatch(ctx, w.orgA, orgA.Slug, core.ColdDatasetEdgeEvents, dayUTC, encodeBatch("req_edge_1")); err != nil {
		t.Fatal(err)
	}
	if _, err := coldMgr.IngestInlineBatch(ctx, w.orgA, orgA.Slug, core.ColdDatasetEdgeEvents, dayUTC, encodeBatch("req_edge_2")); err != nil {
		t.Fatal(err)
	}

	// Compact micro-batches via HTTP API (viewer denied, owner succeeds).
	rViewerCompact := viewer.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/compact", nil)
	if rViewerCompact.status != http.StatusForbidden {
		t.Fatalf("viewer POST /telemetry/compact = %d, want 403", rViewerCompact.status)
	}
	rCompact := w.owner.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/compact", nil)
	if rCompact.status != http.StatusOK || rCompact.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("owner POST /telemetry/compact = %d: %s", rCompact.status, rCompact.body)
	}
	var crep coldarchive.CompactionReport
	rCompact.json(t, &crep)
	if crep.GroupsCompacted != 1 || crep.SourcePartsMerged != 2 || crep.RowsCompacted != 2 {
		t.Fatalf("unexpected compaction report: %+v", crep)
	}

	// Single-day edge-events lookup via export endpoint.
	rLookup := w.owner.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/archives/export", map[string]any{
		"dataset":    "edge-events",
		"day_utc":    dayUTC,
		"request_id": "req_edge_2",
	})
	if rLookup.status != http.StatusOK {
		t.Fatalf("edge-events lookup = %d: %s", rLookup.status, rLookup.body)
	}
	var lookupResp struct {
		Items []coldarchive.EdgeEventRow `json:"items"`
	}
	rLookup.json(t, &lookupResp)
	if len(lookupResp.Items) != 1 || lookupResp.Items[0].RequestID != "req_edge_2" {
		t.Fatalf("unexpected edge-events lookup items: %+v", lookupResp.Items)
	}

	// DuckDB query endpoint: invalid group_by rejected (422), valid query succeeds (200) with Cache-Control: no-store.
	rBadQ := w.owner.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/query", map[string]any{
		"dataset":  "edge-events",
		"mode":     "breakdown",
		"group_by": "host; DROP TABLE x",
	})
	if rBadQ.status != http.StatusUnprocessableEntity {
		t.Fatalf("bad group_by query = %d, want 422: %s", rBadQ.status, rBadQ.body)
	}
	rQ := viewer.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/query", map[string]any{
		"dataset": "edge-events",
		"from":    dayUTC,
		"to":      dayUTC,
		"mode":    "summary",
	})
	if rQ.status != http.StatusOK || rQ.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("viewer POST /telemetry/query = %d cc=%q body=%s", rQ.status, rQ.header.Get("Cache-Control"), rQ.body)
	}
	var qres duckquery.QueryResult
	rQ.json(t, &qres)
	if qres.Partitions != 1 || len(qres.Rows) != 1 {
		t.Fatalf("unexpected query result: %+v", qres)
	}

	// Cross-tenant isolation: non-member cannot query orgA!
	rCross := nonAdmin.do(http.MethodPost, "/orgs/"+w.orgA+"/telemetry/query", map[string]any{
		"dataset": "edge-events",
		"mode":    "summary",
	})
	if rCross.status != http.StatusNotFound && rCross.status != http.StatusForbidden {
		t.Fatalf("cross-tenant query = %d, want 404/403", rCross.status)
	}
}
