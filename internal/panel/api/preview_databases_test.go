package api

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// PUT .../preview-database: owners only, a known mode, a database of the caller's own org; the
// view reports the mode. New databases are shared unless per_environment_previews is set.
func TestPreviewDatabaseAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var shared, own databaseView
	c.must(201, "POST", base, map[string]any{"name": "cache", "source": map[string]any{"type": "database", "database_kind": "redis"},
		"link_to": []string{w.svc}}, &shared)
	if shared.PreviewMode != "shared" || shared.PreviewGatewayPort != 7310 {
		t.Fatalf("default %+v", shared)
	}
	c.must(201, "POST", base, map[string]any{"name": "main", "source": map[string]any{"type": "database", "database_kind": "postgres"},
		"per_environment_previews": true}, &own)
	if own.PreviewMode != "environment" {
		t.Fatalf("per environment %+v", own)
	}
	path := "/orgs/" + w.orgA + "/services/" + shared.ID + "/preview-database"
	member := h.login("member@example.com", "member password")
	member.must(403, "PUT", path, map[string]string{"mode": "environment"}, nil)
	c.must(422, "PUT", path, map[string]string{"mode": "merged"}, nil)
	c.must(422, "PUT", "/orgs/"+w.orgA+"/services/"+w.svc+"/preview-database", map[string]string{"mode": "shared"}, nil)
	var res databases.ModeChange
	c.must(200, "PUT", path, map[string]string{"mode": "environment"}, &res)
	if res.Mode != "environment" || res.Previous != "shared" || res.GatewayPort != 7310 {
		t.Fatalf("switch %+v", res)
	}
	var v databaseView
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+shared.ID+"/links", nil, &v)
	if v.PreviewMode != "environment" || v.PreviewGatewayPort != 7310 {
		t.Fatalf("view %+v", v)
	}
	r := c.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, nil)
	if !strings.Contains(string(r.body), "service.preview_database") || strings.Contains(string(r.body), "redis://") {
		t.Fatalf("audit %s", r.body)
	}

	// Another org: not found, and A's mode is unchanged.
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	b.must(404, "PUT", "/orgs/"+orgB.ID+"/services/"+shared.ID+"/preview-database", map[string]string{"mode": "shared"}, nil)
	b.must(404, "GET", "/orgs/"+orgB.ID+"/services/"+shared.ID+"/links", nil, nil)
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+shared.ID+"/links", nil, &v)
	if v.PreviewMode != "environment" {
		t.Fatalf("another org changed the mode: %+v", v)
	}
}
