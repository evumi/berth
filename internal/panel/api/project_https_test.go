package api

import (
	"context"
	"github.com/evumi/berth/internal/panel/certs"
	"strings"
	"testing"
)

func TestProjectHTTPSPermissionsAndSecrets(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, err := certs.New(certs.Config{DataDir: t.TempDir()}, h.db, h.box, h.routes)
	must(t, err)
	h.s.d.Certs = m
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/https"
	member := h.login("member@example.com", "member "+"pass"+"word")
	member.must(403, "PUT", base+"/providers", map[string]string{"name": "CF", "token": "test-dns-credential"}, nil)
	var v struct {
		Providers    []struct{ ID string }
		Certificates []struct{ ID, Status string }
	}
	resp := w.owner.must(200, "PUT", base+"/providers", map[string]string{"name": "CF", "token": "test-dns-credential"}, &v)
	if len(v.Providers) != 1 || strings.Contains(string(resp.body), "test-dns-credential") || strings.Contains(string(resp.body), "cipher") {
		t.Fatal("unsafe provider response")
	}
	id := v.Providers[0].ID
	saved, err := h.db.Org(w.orgA).ProjectHTTPS(context.Background(), w.project)
	must(t, err)
	if strings.Contains(string(saved.Providers[0].Cipher), "test-dns-credential") {
		t.Fatal("unsealed token")
	}
	member.must(200, "GET", base, nil, nil)
	w.owner.must(200, "POST", base+"/certificates", map[string]any{"provider_id": id, "names": []string{"*.example.com", "example.com"}}, &v)
	if len(v.Certificates) != 2 {
		t.Fatal("batch missing")
	}
	w.owner.must(404, "POST", base+"/certificates", map[string]any{"provider_id": "other-project-provider", "names": []string{"x.example.com"}}, nil)
	w.owner.noCSRF = true
	w.owner.must(403, "PUT", base+"/providers", map[string]string{"id": id, "name": "CF"}, nil)
	w.owner.noCSRF = false
	w.owner.must(200, "PUT", base+"/providers", map[string]string{"id": id, "name": "Rotated name"}, nil)
	after, err := h.db.Org(w.orgA).ProjectHTTPS(context.Background(), w.project)
	must(t, err)
	if string(after.Providers[0].Cipher) != string(saved.Providers[0].Cipher) {
		t.Fatal("blank edit erased token")
	}
}
