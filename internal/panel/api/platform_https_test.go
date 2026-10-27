package api

import (
	"context"
	"github.com/evumi/berth/internal/panel/certs"
	"strings"
	"testing"
)

func TestPlatformHTTPSAccessAndScope(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	h.s.d.BaseDomain = "preview.example.net"
	m, err := certs.New(certs.Config{DataDir: t.TempDir(), BaseDomain: h.s.d.BaseDomain}, h.db, h.box, h.routes)
	must(t, err)
	h.s.d.Certs = m
	member := h.login("member@example.com", "member "+"pass"+"word")
	base := "/platform/https"
	for _, method := range []string{"GET", "PUT", "POST"} {
		path := base
		if method == "PUT" {
			path += "/providers"
		}
		if method == "POST" {
			path += "/certificates"
		}
		member.must(403, method, path, nil, nil)
	}
	var v struct {
		Scope        string
		Providers    []struct{ ID string }
		Certificates []struct{ ID string }
		Default      string `json:"default_provider_id"`
	}
	reply := w.owner.must(200, "PUT", base+"/providers", map[string]string{"name": "Platform DNS", "kind": "alidns", "key_id": "fixture-key-id", "key_secret": "fixture-platform-secret"}, &v)
	if v.Scope != "platform" || len(v.Providers) != 1 || strings.Contains(string(reply.body), "fixture-platform-secret") {
		t.Fatal("unsafe platform response")
	}
	id := v.Providers[0].ID
	cfg, err := h.db.System().PlatformHTTPS(context.Background())
	must(t, err)
	if strings.Contains(string(cfg.Providers[0].Cipher), "fixture-platform-secret") {
		t.Fatal("platform secret not encrypted")
	}
	projectBase := "/orgs/" + w.orgA + "/projects/" + w.project + "/https"
	w.owner.must(200, "GET", projectBase, nil, &v)
	if len(v.Providers) != 0 || v.Scope != "project" {
		t.Fatal("platform providers visible in project")
	}
	w.owner.must(404, "POST", projectBase+"/providers/"+id+"/test", nil, nil)
	w.owner.must(404, "POST", projectBase+"/certificates", map[string]any{"provider_id": id, "names": []string{"app.example.org"}}, nil)
	w.owner.must(200, "PUT", base+"/default-provider", map[string]string{"provider_id": id}, &v)
	if v.Default != id {
		t.Fatal("default not saved")
	}
	w.owner.must(422, "POST", base+"/certificates", map[string]any{"provider_id": id, "names": []string{"app.example.org"}}, nil)
	w.owner.must(200, "POST", base+"/certificates", map[string]any{"provider_id": id, "names": []string{"*.acme.preview.example.net"}}, nil)
	w.owner.noCSRF = true
	w.owner.must(403, "PUT", base+"/default-provider", map[string]string{"provider_id": ""}, nil)
	w.owner.noCSRF = false
	// Organization ownership alone does not grant platform access.
	second := h.createUser("other-owner@example.com", "other secure fixture")
	other := h.login(second.Email, "other secure fixture")
	other.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, nil)
	other.must(403, "GET", base, nil, nil)
}
