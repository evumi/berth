package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// A DuckDB database gets a volume and single-writer settings, its storage can change until the
// service deploys, and is fixed after that.
func TestServiceDuckDB(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var svc core.Service
	c.must(201, "POST", base, map[string]any{"name": "analytics", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 8788,
		"replicas": 2, "strategy": "rolling", "duckdb": map[string]any{}}, &svc)
	if svc.DuckDB == nil || svc.DuckDB.MountPath != "/data/duckdb" || svc.DuckDB.Storage != "local" ||
		len(svc.Volumes) != 1 || !svc.Stateful || svc.Replicas != 1 || svc.Strategy != core.StrategyRecreate {
		t.Fatalf("created %+v (duckdb %+v)", svc, svc.DuckDB)
	}
	path := "/orgs/" + w.orgA + "/services/" + svc.ID

	if r := c.do("PATCH", path, map[string]any{"volume_overlap": true}); r.status != 422 || !strings.Contains(string(r.body), "duckdb") {
		t.Fatalf("volume_overlap with duckdb: %d %s", r.status, r.body)
	}
	if r := c.do("PATCH", path, map[string]any{"duckdb": map[string]any{"storage": "r2", "r2": map[string]any{"bucket": "b", "endpoint": "x.com", "prefix": "p"}}}); r.status != 422 {
		t.Fatalf("short bucket accepted: %d %s", r.status, r.body)
	}
	r2 := map[string]any{"storage": "r2", "r2": map[string]any{"bucket": "evumi-data", "endpoint": "acct.r2.cloudflarestorage.com", "prefix": "evumi"}}
	var remote core.Service
	c.must(200, "PATCH", path, map[string]any{"duckdb": r2}, &remote)
	if remote.DuckDB.Storage != "r2" || remote.DuckDB.R2.Region != "auto" || remote.DuckDB.MountPath != "/data/duckdb" {
		t.Fatalf("patched %+v", remote.DuckDB)
	}
	var got core.Service
	c.must(200, "GET", path, nil, &got)
	if got.DuckDB == nil || got.DuckDB.R2 == nil || got.DuckDB.R2.Bucket != "evumi-data" {
		t.Fatalf("stored %+v", got.DuckDB)
	}

	if err := h.db.Org(w.orgA).CreateDeployment(context.Background(), &core.Deployment{ID: "dep_duck", ProjectID: w.project, ServiceID: svc.ID,
		EnvironmentID: w.prod, Status: core.DeployLive, Trigger: "manual", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []map[string]any{
		{"volumes": []map[string]string{{"name": "replacement", "mount_path": "/data/duckdb"}}},
		{"duckdb": nil},
		{"duckdb": map[string]any{"storage": "local"}},
		{"duckdb": map[string]any{"r2": map[string]any{"prefix": "other"}}},
	} {
		if r := c.do("PATCH", path, body); r.status != 422 || !strings.Contains(string(r.body), "fixed") {
			t.Fatalf("PATCH %v after a deployment: %d %s", body, r.status, r.body)
		}
	}
	var region core.Service
	c.must(200, "PATCH", path, map[string]any{"duckdb": map[string]any{"r2": map[string]any{"region": "weur"}}, "name": "Analytics"}, &region)
	if region.DuckDB.R2.Region != "weur" || region.DuckDB.R2.Bucket != "evumi-data" {
		t.Fatalf("region change %+v", region.DuckDB.R2)
	}

}
