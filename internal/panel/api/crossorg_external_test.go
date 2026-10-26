package api

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Cross-org cases of the deployments list, database connection and external access, and
// project protection: org B's owner uses org A's ids on org B's routes; every one is 404 and
// changes nothing of A.
func TestCrossOrgDeploymentsDatabaseProtection(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	a := w.owner
	oa := "/orgs/" + w.orgA
	var dbA databaseView
	a.must(201, "POST", oa+"/projects/"+w.project+"/services", map[string]any{"name": "main-db",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, &dbA)
	a.must(200, "PUT", oa+"/services/"+dbA.ID+"/external-access", map[string]any{"enabled": true, "port": 25001,
		"allow_cidrs": []string{"203.0.113.0/24"}}, nil)

	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	var projB struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "B"}, &projB)
	var svcB core.Service
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects/"+projB.Project.ID+"/services", map[string]any{"name": "web",
		"source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80}, &svcB)
	ob := "/orgs/" + orgB.ID

	// Deployments list: A's service, A's environment on B's service, A's cursor on B's service.
	b.must(404, "GET", ob+"/services/"+w.svc2+"/deployments", nil, nil)
	b.must(404, "GET", ob+"/services/"+svcB.ID+"/deployments?environment="+w.prod, nil, nil)
	depA, err := h.db.Org(w.orgA).Deployment(ctx, w.dep2)
	must(t, err)
	cur := deploymentCursor(*depA)
	var page list[core.Deployment]
	b.must(200, "GET", ob+"/services/"+svcB.ID+"/deployments?before="+url.QueryEscape(cur), nil, &page)
	for _, d := range page.Items {
		if d.OrgID != orgB.ID {
			t.Fatalf("org A's deployment listed: %+v", d)
		}
	}

	// Database connection and external access of A's database.
	r := b.do("GET", ob+"/services/"+dbA.ID+"/connection", nil)
	if r.status != 404 || strings.Contains(string(r.body), "25001") {
		t.Fatalf("connection: %d %s", r.status, r.body)
	}
	b.must(404, "PUT", ob+"/services/"+dbA.ID+"/external-access", map[string]any{"enabled": false}, nil)
	b.must(404, "POST", ob+"/services/"+dbA.ID+"/connection/reveal", nil, nil)
	ea, err := h.db.Org(w.orgA).ExternalAccess(ctx, dbA.ID)
	must(t, err)
	if !ea.Enabled || ea.Port != 25001 {
		t.Fatalf("A's external access changed: %+v", ea)
	}

	// Project protection of A's project.
	b.must(404, "PATCH", ob+"/projects/"+w.project, map[string]any{"protection": map[string]any{"previews": false}}, nil)
	p, err := h.db.Org(w.orgA).Project(ctx, w.project)
	must(t, err)
	if !p.Protection.Previews {
		t.Fatal("A's preview protection was turned off by B")
	}

	// Node admin route is not reachable by a tenant owner who is not a platform admin.
	b.must(403, "PATCH", "/nodes/nod_x", map[string]any{"public_address": "1.2.3.4"}, nil)

}

// An external access pinned to a node that no longer exists is unpinned by the next change
// (and DeleteNode unpins it in the store), so deployments are not sent to a removed node.
func TestExternalAccessPinToDeletedNodeDropped(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	c := w.owner
	o := "/orgs/" + w.orgA
	var db databaseView
	c.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "pg",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	os := h.db.Org(w.orgA)
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: db.ID, Enabled: true, Port: 25010, NodeID: "nod_gone"}))
	put := o + "/services/" + db.ID + "/external-access"
	c.must(200, "PUT", put, map[string]any{"enabled": false}, nil)
	c.must(200, "PUT", put, map[string]any{"enabled": true}, nil)
	a, err := os.ExternalAccess(ctx, db.ID)
	must(t, err)
	if a.NodeID == "nod_gone" {
		t.Errorf("still pinned to the deleted node after off/on: %+v", a)
	}

	// Deleting a node unpins every database placed there.
	sys := h.db.System()
	must(t, sys.UpsertNode(ctx, &core.Node{ID: "nod_db", Name: "db", Status: core.NodeOnline, Worker: true}))
	must(t, os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: db.ID, Enabled: true, Port: 25010, NodeID: "nod_db"}))
	must(t, sys.DeleteNode(ctx, "nod_db"))
	if a, _ := os.ExternalAccess(ctx, db.ID); a.NodeID != "" || !a.Enabled || a.Port != 25010 {
		t.Fatalf("after DeleteNode: %+v", a)
	}
}

// POST share-links takes `{ttl_hours?}`: an empty body, without a Content-Type, is {}. A body
// that is not JSON is still refused.
func TestShareLinkEmptyBody(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.Shares = fakeShares{} })
	w := setupWorld(t, h)
	must(t, h.db.Org(w.orgA).CreateDomain(context.Background(), &core.Domain{ServiceID: w.svc, EnvironmentID: w.preview, Hostname: "web-pr-1.acme.berth.test", Generated: true}))
	path := "/orgs/" + w.orgA + "/environments/" + w.preview + "/share-links"
	var created struct {
		ShareLink core.ShareLink `json:"share_link"`
	}
	w.owner.must(201, "POST", path, nil, &created) // no body, no Content-Type
	if l := created.ShareLink; l.ID == "" || l.ExpiresAt.Sub(l.CreatedAt) != 24*time.Hour {
		t.Fatalf("default share link %+v", l)
	}
	w.owner.must(201, "POST", path, map[string]any{}, nil)
	w.owner.must(422, "POST", path, map[string]any{"ttl_hours": 0}, nil)
	w.owner.must(422, "POST", path, "not json", nil)
}
