package api

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

func TestOrganizationNamespace(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	for _, slug := range []string{"admin", "super", "system", "support", "abcd", "abcdefghi", "a-bcd", "a_bcde", "中文abc"} {
		c.must(422, "POST", "/orgs", map[string]string{"name": "Reserved", "slug": slug}, nil)
	}
	var org core.Org
	c.must(201, "POST", "/orgs", map[string]string{"name": "Namespace", "slug": " Team99 "}, &org)
	if org.Slug != "team99" {
		t.Fatalf("slug %q", org.Slug)
	}
	other := h.login("member@example.com", "member password")
	other.must(409, "POST", "/orgs", map[string]string{"name": "Duplicate", "slug": "team99"}, nil)
	c.must(422, "PATCH", "/orgs/"+org.ID, map[string]string{"slug": "newteam"}, nil)
	c.must(422, "PATCH", "/orgs/"+org.ID, map[string]any{"slug": nil}, nil)
	c.must(200, "PATCH", "/orgs/"+org.ID, map[string]string{"name": "Renamed"}, &org)
	if org.Slug != "team99" {
		t.Fatalf("rename changed namespace: %q", org.Slug)
	}
	var generated core.Org
	c.must(201, "POST", "/orgs", map[string]string{"name": "Automatic"}, &generated)
	if len(generated.Slug) != 6 || !ids.OrgSlug(generated.Slug) {
		t.Fatalf("generated %q", generated.Slug)
	}
	if !strings.HasPrefix(w.svc, "svc_acmeinc_") || !ids.Valid(ids.Service, w.svc) {
		t.Fatalf("service ID %q", w.svc)
	}
	var svc core.Service
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]string{"name": "Renamed service"}, &svc)
	if svc.ID != w.svc {
		t.Fatal("service rename changed ID")
	}
	other.must(404, "GET", "/orgs/"+generated.ID+"/services/"+w.svc, nil, nil)
}
