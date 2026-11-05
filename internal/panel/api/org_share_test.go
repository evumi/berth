package api

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// PUT .../org-share: owners only; the org's other projects can then link to the database, and
// another org sees none of it.
func TestOrgShareAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	var cache databaseView
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{"name": "cache",
		"source": map[string]any{"type": "database", "database_kind": "redis"}, "link_to": []string{w.svc}}, &cache)
	var created struct {
		Project core.Project `json:"project"`
	}
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &created)
	other := created.Project
	var api core.Service
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+other.ID+"/services", map[string]any{"name": "api", "port": 8080,
		"source": map[string]any{"type": "image", "image": "nginx:1"}}, &api)

	links := "/orgs/" + w.orgA + "/services/" + cache.ID + "/links"
	share := "/orgs/" + w.orgA + "/services/" + cache.ID + "/org-share"
	c.must(404, "POST", links, map[string]string{"service_id": api.ID}, nil) // not shared yet
	member := h.login("member@example.com", "member password")
	member.must(403, "PUT", share, map[string]bool{"shared": true}, nil)
	c.must(422, "PUT", share, map[string]any{}, nil)
	c.must(422, "PUT", "/orgs/"+w.orgA+"/services/"+w.svc+"/org-share", map[string]bool{"shared": true}, nil)
	var v databaseView
	c.must(200, "PUT", share, map[string]bool{"shared": true}, &v)
	if !v.OrgShared {
		t.Fatalf("view %+v", v)
	}
	var list []sharedDatabaseView
	member.must(200, "GET", "/orgs/"+w.orgA+"/shared-databases?project="+other.ID, nil, &list)
	if len(list) != 1 || list[0].ID != cache.ID || list[0].ProjectID != w.project || list[0].Kind != "redis" {
		t.Fatalf("list %+v", list)
	}
	member.must(200, "GET", "/orgs/"+w.orgA+"/shared-databases?project="+w.project, nil, &list)
	if len(list) != 0 {
		t.Fatalf("own project's databases listed: %+v", list)
	}
	member.must(200, "POST", links, map[string]string{"service_id": api.ID}, &v)
	if len(v.SharedConsumers) != 1 || v.SharedConsumers[0].ServiceID != api.ID || v.SharedConsumers[0].ProjectName != "Other" || len(v.LinkTo) != 1 {
		t.Fatalf("consumers %+v link_to %v", v.SharedConsumers, v.LinkTo)
	}
	c.must(409, "PUT", share, map[string]bool{"shared": false}, nil)
	c.must(409, "DELETE", "/orgs/"+w.orgA+"/services/"+cache.ID, nil, nil)
	c.must(409, "DELETE", "/orgs/"+w.orgA+"/projects/"+w.project, nil, nil)
	r := c.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, nil)
	if !strings.Contains(string(r.body), "service.org_share") || strings.Contains(string(r.body), "redis://") {
		t.Fatalf("audit %s", r.body)
	}

	// Another org: not found everywhere, and lists nothing.
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	b.must(404, "PUT", "/orgs/"+orgB.ID+"/services/"+cache.ID+"/org-share", map[string]bool{"shared": false}, nil)
	b.must(404, "POST", "/orgs/"+orgB.ID+"/services/"+cache.ID+"/links", map[string]string{"service_id": api.ID}, nil)
	b.must(200, "GET", "/orgs/"+orgB.ID+"/shared-databases", nil, &list)
	if len(list) != 0 {
		t.Fatalf("org B lists %+v", list)
	}

	member.must(204, "DELETE", links+"/"+api.ID, nil, nil)
	c.must(200, "PUT", share, map[string]bool{"shared": false}, &v)
	if v.OrgShared {
		t.Fatalf("still shared %+v", v)
	}
}
