package api

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Tests for the response shapes the web UI depends on (docs/API.md).

func TestServiceListSummary(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	for _, st := range []core.DeployStatus{core.DeployStarting, core.DeployLive} {
		from := core.DeployQueued
		if st == core.DeployLive {
			from = core.DeployStarting
		}
		if err := os.UpdateDeploymentStatus(ctx, w.dep, from, st, "", h.s.now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []core.InstanceState{core.InstanceHealthy, core.InstanceHealthy, core.InstanceStarting} {
		if err := os.CreateInstance(ctx, &core.Instance{DeploymentID: w.dep, State: s, Weight: 100}); err != nil {
			t.Fatal(err)
		}
	}
	var got list[serviceView]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", nil, &got)
	var web, worker *serviceView
	for i := range got.Items {
		switch got.Items[i].ID {
		case w.svc:
			web = &got.Items[i]
		case w.svc2:
			worker = &got.Items[i]
		}
	}
	if web == nil || worker == nil || len(web.Environments) != 2 {
		t.Fatalf("services %+v", got)
	}
	var prod envStatus
	for _, e := range web.Environments {
		if e.EnvironmentID == w.prod {
			prod = e
		}
	}
	// The custom domain wins over the generated one created by the first deploy.
	if prod.Status != core.DeployLive || prod.LiveID != w.dep || prod.Instances != 2 || prod.URL != "https://shop.example.com" ||
		prod.UpdatedAt == nil || prod.Kind != core.EnvProduction || prod.Name != "production" {
		t.Fatalf("prod summary %+v", prod)
	}
	for _, e := range worker.Environments {
		if e.URL != "" || e.Instances != 0 {
			t.Fatalf("worker summary %+v", e)
		}
	}
	// Generated name only.
	if err := os.DeleteDomain(ctx, w.domain); err != nil {
		t.Fatal(err)
	}
	r := w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", nil, nil)
	if !strings.Contains(string(r.body), `"url":"https://web-frontend-production.acmeinc.berth.test"`) {
		t.Fatalf("generated url missing: %s", r.body)
	}
}

func TestMeAddressing(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.PublicIP = "203.0.113.7" })
	w := setupWorld(t, h)
	var me struct {
		BaseDomain    string `json:"base_domain"`
		PublicIP      string `json:"public_ip"`
		PlatformAdmin bool   `json:"platform_admin"`
	}
	w.owner.must(200, "GET", "/me", nil, &me)
	if me.BaseDomain != "berth.test" || me.PublicIP != "203.0.113.7" || !me.PlatformAdmin {
		t.Fatalf("me %+v", me)
	}
}

func TestDeployWithoutOrchestrator(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	h.s.d.Deploys = nil
	o := "/orgs/" + w.orgA
	if r := w.owner.do("POST", o+"/services/"+w.svc+"/deployments", map[string]string{"environment_id": w.prod}); r.status != 503 || r.errCode() != "unavailable" {
		t.Fatalf("deploy: %d %s", r.status, r.body)
	}
	if r := w.owner.do("POST", o+"/deployments/"+w.dep+"/rollback", nil); r.status != 503 || r.errCode() != "unavailable" {
		t.Fatalf("rollback: %d %s", r.status, r.body)
	}
	// Ids are still checked first.
	if r := w.owner.do("POST", o+"/services/svc_aaaaaaaaaaaaaaaaaaaa/deployments", map[string]string{"environment_id": w.prod}); r.status != 404 {
		t.Fatalf("unknown service: %d", r.status)
	}
}

func TestDeploymentStreamReplay(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	if err := os.UpdateDeploymentStatus(ctx, w.dep2, core.DeployQueued, core.DeployBuilding, "", h.s.now()); err != nil {
		t.Fatal(err)
	}
	if err := os.AppendBuildLog(ctx, w.dep2, []byte("#1 load\n#2 build\n")); err != nil {
		t.Fatal(err)
	}
	res, ev := w.owner.sse("/orgs/" + w.orgA + "/deployments/" + w.dep2 + "/stream")
	defer res.Body.Close()
	if e := next(t, ev, true); e[0] != "status" || e[1] != `{"status":"building"}` {
		t.Fatalf("first %v", e)
	}
	if e := next(t, ev, true); e[0] != "build_log" || e[1] != `{"chunk":"#1 load\n#2 build\n"}` {
		t.Fatalf("replay %v", e)
	}
	ch := h.deploys.sub(t, w.orgA, w.dep2)
	ch <- core.DeployUpdate{BuildLog: []byte("#3 done\n")}
	if e := next(t, ev, true); e[0] != "build_log" || e[1] != `{"chunk":"#3 done\n"}` {
		t.Fatalf("live chunk %v", e)
	}
	if err := os.UpdateDeploymentStatus(ctx, w.dep2, core.DeployBuilding, core.DeployFailed, "build failed: exit code 1", h.s.now()); err != nil {
		t.Fatal(err)
	}
	ch <- core.DeployUpdate{Status: core.DeployFailed}
	if e := next(t, ev, true); e[0] != "status" || e[1] != `{"status":"failed","error":"build failed: exit code 1"}` {
		t.Fatalf("terminal %v", e)
	}
}

func TestMetricsNetDeltas(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	in := &core.Instance{DeploymentID: w.dep, State: core.InstanceHealthy}
	if err := os.CreateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}
	now := h.s.now().Truncate(time.Minute)
	at := func(minAgo int) time.Time { return now.Add(-time.Duration(minAgo) * time.Minute) }
	// Cumulative counters as the agent reports them; the 4-minutes-ago point is before since
	// and only serves as the base of the first returned delta. 1 minute ago the container
	// restarted (counter reset).
	pts := []store.MetricPoint{
		{At: at(4), NetRxBytes: 1000, NetTxBytes: 100},
		{At: at(3), NetRxBytes: 1500, NetTxBytes: 160},
		{At: at(2), NetRxBytes: 2500, NetTxBytes: 200},
		{At: at(1), NetRxBytes: 300, NetTxBytes: 30},
	}
	for i := range pts {
		pts[i].OrgID, pts[i].InstanceID = w.orgA, in.ID
	}
	if err := h.db.System().PutMetrics(ctx, pts); err != nil {
		t.Fatal(err)
	}
	var m list[instanceMetrics]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/metrics?since="+at(3).Format(time.RFC3339), nil, &m)
	if len(m.Items) != 1 {
		t.Fatalf("metrics %+v", m)
	}
	var rx, tx []int64
	for _, p := range m.Items[0].Points {
		rx, tx = append(rx, p.NetRxBytes), append(tx, p.NetTxBytes)
	}
	if want := []int64{500, 1000, 300}; !slices.Equal(rx, want) {
		t.Fatalf("rx %v, want %v", rx, want)
	}
	if want := []int64{60, 40, 30}; !slices.Equal(tx, want) {
		t.Fatalf("tx %v, want %v", tx, want)
	}
}

func TestCopyVariablesCount(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	var out struct {
		Items   []variableView `json:"items"`
		Copied  int            `json:"copied"`
		Missing []string       `json:"missing"`
	}
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/environments/"+w.preview+"/variables/copy",
		map[string]any{"from_environment": w.prod, "keys": []string{"STRIPE_KEY", "NOPE"}}, &out)
	if out.Copied != 1 || len(out.Items) != 1 || len(out.Missing) != 1 || out.Missing[0] != "NOPE" {
		t.Fatalf("copy %+v", out)
	}
}

func TestServiceSummaryDoesNotCallWithdrawnInstanceHealthy(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	os := h.db.Org(w.orgA)
	ctx := context.Background()
	if err := os.UpdateDeploymentStatus(ctx, w.dep, core.DeployQueued, core.DeployLive, "", h.s.now()); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{DeploymentID: w.dep, State: core.InstanceHealthy, Weight: 0}); err != nil {
		t.Fatal(err)
	}
	svc, _ := os.Service(ctx, w.svc)
	env, _ := os.Environment(ctx, w.prod)
	summary, err := h.s.envSummary(ctx, os, svc, env)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Status != core.DeployLive || summary.Instances != 0 || summary.RuntimeStatus != "unhealthy" {
		t.Fatalf("summary: %+v", summary)
	}
	// A paused service runs nothing on purpose: neither the single summary nor the list calls
	// that unhealthy.
	if err := os.SetServicePaused(ctx, w.svc, h.s.now()); err != nil {
		t.Fatal(err)
	}
	svc, _ = os.Service(ctx, w.svc)
	if summary, err = h.s.envSummary(ctx, os, svc, env); err != nil || summary.RuntimeStatus != "" || summary.Instances != 0 {
		t.Fatalf("paused summary: %+v %v", summary, err)
	}
	var listed struct {
		Items []struct {
			ID           string `json:"id"`
			Paused       bool   `json:"paused"`
			Environments []struct {
				EnvironmentID string `json:"environment_id"`
				RuntimeStatus string `json:"runtime_status"`
			} `json:"environments"`
		} `json:"items"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", nil, &listed)
	checked := false
	for _, s := range listed.Items {
		if s.ID != w.svc {
			continue
		}
		for _, e := range s.Environments {
			if e.EnvironmentID == w.prod {
				checked = s.Paused && e.RuntimeStatus == ""
			}
		}
	}
	if !checked {
		t.Fatalf("service list: %+v", listed.Items)
	}
}
