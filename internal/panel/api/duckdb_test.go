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

// Any image may declare a writer protocol (the agent checks its label); the API enforces what
// the protocol needs from the service.
func TestServiceDuckDBWriter(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	body := map[string]any{"name": "handoff-analytics", "source": map[string]any{"type": "image", "image": "example/analytics:1"}, "port": 8788,
		"replicas": 1, "strategy": "bluegreen", "volume_overlap": true, "stop_grace_seconds": 60, "health": map[string]any{"path": "/ready"},
		"duckdb": map[string]any{"writer": "handoff-v1", "mount_path": "/data/analytics", "storage": "local"}}
	var svc core.Service
	c.must(201, "POST", base, body, &svc)
	if svc.DuckDB.Writer != "handoff-v1" || svc.Stateful || svc.Strategy != core.StrategyBlueGreen || svc.InstanceAddressing {
		t.Fatalf("handoff normalized incorrectly: %+v", svc)
	}
	path := "/orgs/" + w.orgA + "/services/" + svc.ID
	var got core.Service
	c.must(200, "GET", path, nil, &got)
	if got.DuckDB.Writer != "handoff-v1" {
		t.Fatal("writer did not persist")
	}
	for _, patch := range []map[string]any{{"replicas": 2}, {"strategy": "canary", "canary_percent": 10}, {"stop_grace_seconds": 10},
		{"health": map[string]any{"path": ""}}, {"duckdb": map[string]any{"writer": "evumi-v1"}}} {
		if r := c.do("PATCH", path, patch); r.status != 422 {
			t.Fatalf("unsafe patch %v accepted: %d %s", patch, r.status, r.body)
		}
	}
	// Another image is fine here: the agent refuses it unless its label declares the protocol.
	c.must(200, "PATCH", path, map[string]any{"source": map[string]any{"type": "image", "image": "example/analytics:2"}}, nil)

	if err := h.db.Org(w.orgA).CreateDeployment(context.Background(), &core.Deployment{ID: "dep_handoff", ProjectID: w.project, ServiceID: svc.ID, EnvironmentID: w.prod, Status: core.DeployLive, Trigger: "manual", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	lease := map[string]any{"duckdb": map[string]any{"writer": "lease-v1", "storage": "r2", "r2": map[string]any{"bucket": "evumi-data", "endpoint": "acct.r2.cloudflarestorage.com", "prefix": "evumi"}},
		"volumes": []any{}, "volume_overlap": false, "replicas": 2, "strategy": "rolling"}
	if r := c.do("PATCH", path, lease); r.status != 422 {
		t.Fatalf("deployed data moved to a bucket without confirmation: %d %s", r.status, r.body)
	}
	lease["confirm_migrated"] = true
	got = core.Service{}
	c.must(200, "PATCH", path, lease, &got)
	if got.DuckDB.Writer != "lease-v1" || len(got.Volumes) != 0 || !got.InstanceAddressing || got.Replicas != 2 {
		t.Fatalf("lease upgrade %+v", got)
	}
	// Back to a volume would open an empty database, confirmed or not.
	if r := c.do("PATCH", path, map[string]any{"duckdb": map[string]any{"writer": "", "storage": "local"}, "confirm_migrated": true}); r.status != 422 {
		t.Fatalf("lease downgrade accepted: %d %s", r.status, r.body)
	}
}

func TestServiceDuckDBWriterCrossTenant(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	// A's service id under B's org is not found, whatever the body asks for.
	if r := b.do("PATCH", "/orgs/"+orgB.ID+"/services/"+w.svc, map[string]any{"duckdb": map[string]any{"writer": "handoff-v1"}, "confirm_migrated": true}); r.status != 404 {
		t.Fatalf("another org's service: %d %s", r.status, r.body)
	}
}
