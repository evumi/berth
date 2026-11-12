package api

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/portable"
)

// Exports carry the service kind (http left out), imports restore it, and a domain of a
// background service in the file is skipped like the domain API refuses it.
func TestExportImportServiceKind(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	c.must(201, "POST", base, map[string]any{"name": "rpc", "kind": "grpc", "port": 50051, "health": map[string]any{"grpc_service": "shop.v1.Cart"},
		"source": map[string]any{"type": "image", "image": "ghcr.io/acme/rpc:1"}}, nil)
	c.must(201, "POST", base, map[string]any{"name": "consumer", "kind": "background", "health": map[string]any{"command": []string{"/check"}},
		"source": map[string]any{"type": "image", "image": "ghcr.io/acme/consumer:1"}}, nil)

	doc, _ := exportDoc(t, c, w.orgA, map[string]any{"project_ids": []string{w.project}})
	if s := docService(t, doc, "rpc"); s.Kind != core.ServiceGRPC || s.Health.GRPCService != "shop.v1.Cart" {
		t.Fatalf("grpc export %+v", s)
	}
	if s := docService(t, doc, "web-frontend"); s.Kind != core.ServiceHTTP {
		t.Fatalf("http services export kind http, got %q", s.Kind)
	}
	// A file from before kinds (no kind) imports as http.
	docService(t, doc, "web-frontend").Kind = ""
	env := &doc.Projects[0].Environments[0]
	env.Domains = append(env.Domains, portable.Domain{Hostname: "jobs.example.org", Service: "consumer"})
	raw, err := portable.Marshal(doc, "json")
	must(t, err)

	other := newOrg(t, c, "Kinds")
	plan := importDoc(t, c, other, 200, map[string]any{"document_text": string(raw)}, false)
	if d := plan.find(t, "domain", "jobs.example.org"); d.Status != statusConflict || d.Action != actionSkip {
		t.Fatalf("background domain %+v", d)
	}
	ctx := context.Background()
	ps, err := h.db.Org(other).Projects(ctx)
	must(t, err)
	svcs, err := h.db.Org(other).Services(ctx, ps[0].ID)
	must(t, err)
	kinds := map[string]core.ServiceKind{}
	for _, s := range svcs {
		kinds[s.Slug] = s.Kind
	}
	if kinds["rpc"] != core.ServiceGRPC || kinds["consumer"] != core.ServiceBackground || kinds["web-frontend"] != core.ServiceHTTP {
		t.Fatalf("imported kinds %v", kinds)
	}
	for _, s := range svcs {
		if ds, _ := h.db.Org(other).Domains(ctx, s.ID, ""); s.Kind == core.ServiceBackground && len(ds) != 0 {
			t.Fatal("background service got a domain")
		}
	}
}
