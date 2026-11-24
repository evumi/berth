package api

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/objectstorage"
)

func TestStorageClusterAPI(t *testing.T) {
	h := newHarness(t, func(d *Deps) {
		d.Capabilities = &capabilities.Manager{Store: d.Store, Box: d.Secrets.(capabilities.Sealer)}
		d.ObjectStorage = &objectstorage.Manager{Store: d.Store, Box: d.Secrets.(objectstorage.Sealer), Image: "example.test/vaults3@sha256:abcd", Deploys: d.Deploys, Teardown: noTeardown{}, BaseDomain: "preview.example.test", EnsureDomain: func(context.Context, string, *core.Service, *core.Environment) (string, error) {
			return "s3-shop-production.acme.preview.example.test", nil
		}}
	})
	w := setupWorld(t, h)
	ctx := context.Background()
	for _, id := range []string{"c1", "c2", "c3", "c4", "c5", "c6"} {
		if err := h.db.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, BackendIP: "100.64.1." + id[1:], Worker: true, Status: core.NodeOnline}); err != nil {
			t.Fatal(err)
		}
	}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/storage/cluster"
	member := h.login("member@example.com", "member password")
	viewerUser := h.createUser("cluster-viewer@example.com", "cluster-viewer-pass-123456")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": viewerUser.Email, "role": "viewer"}, nil)
	viewer := h.login(viewerUser.Email, "cluster-viewer-pass-123456")

	// Viewers read, they do not change the cluster.
	nodes := map[string]any{"nodes": []string{"c1", "c2", "c3"}}
	viewer.must(403, "PUT", base, nodes, nil)
	viewer.must(403, "POST", base+"/repair", nil, nil)
	viewer.must(403, "POST", base+"/members/svc_x/remove", nil, nil)
	viewer.must(403, "POST", base+"/members/svc_x/replace", nil, nil)
	// Input errors.
	if r := w.owner.do("PUT", base, map[string]any{}); r.status != 422 || r.errCode() != "invalid" {
		t.Fatalf("no nodes: %d %s", r.status, r.body)
	}
	for name, in := range map[string]map[string]any{
		"two":      {"nodes": []string{"c1", "c2"}},
		"unknown":  {"nodes": []string{"c1", "c2", "node_nope"}},
		"replicas": {"nodes": []string{"c1", "c2", "c3"}, "replicas": 7},
	} {
		if r := w.owner.do("PUT", base, in); r.status != 422 {
			t.Fatalf("%s: %d %s", name, r.status, r.body)
		}
	}
	// A member of the organization creates the cluster (member and up).
	var v objectstorage.View
	r := member.must(200, "PUT", base, nodes, &v)
	if v.Cluster == nil || v.Cluster.State != objectstorage.ClusterForming || len(v.Cluster.Members) != 3 || v.Cluster.Replicas != 3 || v.Mode != "managed" {
		t.Fatalf("view %+v", v.Cluster)
	}
	for _, leak := range []string{"secret", "cipher", "nonce", "access_key"} {
		if strings.Contains(string(r.body), leak) {
			t.Fatalf("the response mentions %q: %s", leak, r.body)
		}
	}
	// GET shows the same view.
	var got objectstorage.View
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/storage", nil, &got)
	if got.Cluster == nil || len(got.Cluster.Members) != 3 {
		t.Fatalf("GET view %+v", got.Cluster)
	}
	// One change at a time: the creation is still running.
	if r := w.owner.do("POST", base+"/repair", nil); r.status != 409 {
		t.Fatalf("repair during creation: %d %s", r.status, r.body)
	}
	memberID := v.Cluster.Members[1].ServiceID
	if r := w.owner.do("POST", base+"/members/"+memberID+"/remove", nil); r.status != 409 {
		t.Fatalf("remove during creation: %d %s", r.status, r.body)
	}
	if r := w.owner.do("POST", base+"/members/svc_nope/remove", nil); r.status != 404 {
		t.Fatalf("unknown member: %d %s", r.status, r.body)
	}
	if r := w.owner.do("POST", base+"/members/"+w.svc+"/replace", map[string]string{"node_id": "c4"}); r.status != 404 {
		t.Fatalf("a project service that is no member: %d %s", r.status, r.body)
	}
	// The audit trail names nodes, never a key.
	var entries list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &entries)
	i := slices.IndexFunc(entries.Items, func(e core.AuditEntry) bool { return e.Action == "storage.cluster" })
	if i < 0 {
		t.Fatal("no cluster audit entry")
	}
	if m := entries.Items[i].Meta; !strings.Contains(m, "c1") || strings.Contains(m, "secret") {
		t.Fatalf("audit meta %s", m)
	}

	// Tenancy: another organization, with a project and a cluster of its own, cannot reach this
	// one, and this organization's member ID means nothing in its project.
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	var created struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/projects", map[string]string{"name": "Theirs"}, &created)
	theirs := created.Project
	otherBase := "/orgs/" + other.ID + "/projects/" + theirs.ID + "/storage/cluster"
	w.owner.must(200, "PUT", otherBase, map[string]any{"nodes": []string{"c4", "c5", "c6"}}, nil)
	w.owner.must(404, "POST", otherBase+"/members/"+memberID+"/remove", nil, nil)
	w.owner.must(404, "POST", otherBase+"/members/"+memberID+"/replace", map[string]string{"node_id": "c1"}, nil)
	w.owner.must(404, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/storage/cluster/members/"+theirs.ID+"/remove", nil, nil)
	w.owner.must(404, "PUT", "/orgs/"+other.ID+"/projects/"+w.project+"/storage/cluster", nodes, nil)
	w.owner.must(404, "POST", "/orgs/"+other.ID+"/projects/"+w.project+"/storage/cluster/repair", nil, nil)
	var again objectstorage.View
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/storage", nil, &again)
	if again.Cluster == nil || len(again.Cluster.Members) != 3 || again.Cluster.Operation == nil || again.Cluster.Operation.Kind != "form" {
		t.Fatalf("org A's cluster changed: %+v", again.Cluster)
	}
}

type noTeardown struct{}

func (noTeardown) DeleteService(context.Context, string, string) (*core.TeardownReport, error) {
	return &core.TeardownReport{}, nil
}

func TestStorageMigrationAPI(t *testing.T) {
	h := newHarness(t, func(d *Deps) {
		d.Capabilities = &capabilities.Manager{Store: d.Store, Box: d.Secrets.(capabilities.Sealer)}
		d.ObjectStorage = &objectstorage.Manager{Store: d.Store, Box: d.Secrets.(objectstorage.Sealer), Image: "example.test/vaults3@sha256:abcd", Deploys: d.Deploys, Teardown: noTeardown{}, BaseDomain: "preview.example.test", EnsureDomain: func(context.Context, string, *core.Service, *core.Environment) (string, error) {
			return "s3-shop-production.acme.preview.example.test", nil
		}}
	})
	w := setupWorld(t, h)
	ctx := context.Background()
	for _, id := range []string{"c1", "c2", "c3"} {
		if err := h.db.System().UpsertNode(ctx, &core.Node{ID: id, Name: id, BackendIP: "100.64.1." + id[1:], Worker: true, Status: core.NodeOnline}); err != nil {
			t.Fatal(err)
		}
	}
	project := "/orgs/" + w.orgA + "/projects/" + w.project
	base := project + "/storage"
	routes := []struct {
		method, path string
		body         any
	}{
		{"POST", base + "/cluster/migrate", map[string]any{"nodes": []string{"c1", "c2", "c3"}}},
		{"POST", base + "/cluster/migrate/cancel", nil},
		{"POST", base + "/archive/rollback", map[string]string{"confirm": "Shop"}},
		{"DELETE", base + "/archive", map[string]string{"confirm": "Shop"}},
	}
	// Owners only: a member and a viewer cannot start, stop, switch back or delete.
	member := h.login("member@example.com", "member password")
	viewerUser := h.createUser("migrate-viewer@example.com", "migrate-viewer-pass-123456")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": viewerUser.Email, "role": "viewer"}, nil)
	viewer := h.login(viewerUser.Email, "migrate-viewer-pass-123456")
	for _, rt := range routes {
		if r := member.do(rt.method, rt.path, rt.body); r.status != 403 {
			t.Fatalf("member %s %s: %d %s", rt.method, rt.path, r.status, r.body)
		}
		if r := viewer.do(rt.method, rt.path, rt.body); r.status != 403 {
			t.Fatalf("viewer %s %s: %d %s", rt.method, rt.path, r.status, r.body)
		}
	}
	// Without storage there is nothing to migrate (not a 5xx, not a silent success).
	if r := w.owner.do("POST", routes[0].path, routes[0].body); r.status != 409 {
		t.Fatalf("no storage: %d %s", r.status, r.body)
	}
	w.owner.must(200, "PUT", project+"/capabilities/storage", map[string]any{"enabled": true}, nil)
	// Input errors name their field; storage that does not answer yet is a conflict.
	for name, in := range map[string]map[string]any{
		"no nodes":  {},
		"two":       {"nodes": []string{"c1", "c2"}},
		"duplicate": {"nodes": []string{"c1", "c2", "c2"}},
		"replicas":  {"nodes": []string{"c1", "c2", "c3"}, "replicas": 7},
	} {
		if r := w.owner.do("POST", routes[0].path, in); r.status != 422 {
			t.Fatalf("%s: %d %s", name, r.status, r.body)
		}
	}
	if r := w.owner.do("POST", routes[0].path, routes[0].body); r.status != 409 || r.errCode() != "not_ready" {
		t.Fatalf("storage that does not answer: %d %s", r.status, r.body)
	}
	if r := w.owner.do("POST", routes[1].path, nil); r.status != 409 {
		t.Fatalf("cancel without a migration: %d %s", r.status, r.body)
	}
	// There is no archive to roll back to or delete; a wrong confirmation is not reached.
	for _, rt := range routes[2:] {
		if r := w.owner.do(rt.method, rt.path, rt.body); r.status != 404 {
			t.Fatalf("%s without an archive: %d %s", rt.method, r.status, r.body)
		}
	}
	// Tenancy: another organization reaches none of it, whatever it sends.
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	for _, rt := range routes {
		path := "/orgs/" + other.ID + "/projects/" + w.project + strings.TrimPrefix(rt.path, project)
		if r := w.owner.do(rt.method, path, rt.body); r.status != 404 {
			t.Fatalf("other org %s %s: %d %s", rt.method, path, r.status, r.body)
		}
	}
	// Nothing was audited for requests that did not change anything.
	var entries list[core.AuditEntry]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &entries)
	for _, e := range entries.Items {
		if strings.HasPrefix(e.Action, "storage.migrate") || strings.HasPrefix(e.Action, "storage.archive") {
			t.Fatalf("audit entry %s for a refused request", e.Action)
		}
	}
}
