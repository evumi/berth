package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeShares struct{}

func (fakeShares) ShareURL(l *core.ShareLink) (string, error) {
	return "https://" + l.Host + "/?_berth_share=tok-" + l.ID, nil
}

func TestProjectProtectionSettings(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	var p core.Project
	c.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project, nil, &p)
	if p.Protection != core.DefaultProtection || p.Toolbar != core.DefaultToolbar {
		t.Fatalf("new project defaults: %+v %+v", p.Protection, p.Toolbar)
	}
	before := h.routes.n
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/projects/"+w.project, map[string]any{"protection": map[string]any{"production": true}}, &p)
	if !p.Protection.Previews || !p.Protection.Production || p.Protection.ForwardUser || !p.Toolbar.Previews {
		t.Fatalf("partial patch: %+v %+v", p.Protection, p.Toolbar)
	}
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/projects/"+w.project, map[string]any{"toolbar": map[string]any{"previews": false, "production": true}, "protection": map[string]any{"forward_user": true}}, &p)
	if !p.Protection.ForwardUser || p.Toolbar.Previews || !p.Toolbar.Production {
		t.Fatalf("second patch: %+v %+v", p.Protection, p.Toolbar)
	}
	if h.routes.n != before+2 {
		t.Fatalf("routes refreshed %d times, want 2", h.routes.n-before)
	}
	// A rename alone does not push routes; preview_copy_keys still work alongside.
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/projects/"+w.project, map[string]any{"name": "Shop 2", "preview_copy_keys": []string{"A"}}, &p)
	if h.routes.n != before+2 || p.Name != "Shop 2" || !p.Protection.ForwardUser {
		t.Fatalf("rename: n=%d %+v", h.routes.n-before, p)
	}
	var stored core.Project
	c.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project, nil, &stored)
	if stored.Protection != p.Protection || stored.Toolbar != p.Toolbar {
		t.Fatal("settings not persisted")
	}
	// Viewers cannot change them.
	h.createUser("viewer@example.com", "viewer password")
	c.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	v := h.login("viewer@example.com", "viewer password")
	if r := v.do("PATCH", "/orgs/"+w.orgA+"/projects/"+w.project, map[string]any{"protection": map[string]any{"previews": false}}); r.status != 403 {
		t.Fatalf("viewer patch: %d", r.status)
	}
	// Audited.
	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 50, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Action == "project.protection" {
			found = true
		}
	}
	if !found {
		t.Fatal("protection change not audited")
	}
}

func TestShareLinksAPI(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.Shares = fakeShares{} })
	w := setupWorld(t, h)
	c := w.owner
	ctx := context.Background()
	// The preview gets a hostname; a second preview has none.
	if err := h.db.Org(w.orgA).CreateDomain(ctx, &core.Domain{ServiceID: w.svc, EnvironmentID: w.preview, Hostname: "web-pr-1.acme.berth.test", Generated: true}); err != nil {
		t.Fatal(err)
	}
	bare := &core.Environment{ProjectID: w.project, Kind: core.EnvPreview, Name: "pr-2", PRNumber: 2}
	if err := h.db.Org(w.orgA).CreateEnvironment(ctx, bare); err != nil {
		t.Fatal(err)
	}
	base := "/orgs/" + w.orgA

	var created struct {
		ShareLink core.ShareLink `json:"share_link"`
		URL       string         `json:"url"`
	}
	r := c.must(201, "POST", base+"/environments/"+w.preview+"/share-links", map[string]any{"ttl_hours": 72}, &created)
	l := created.ShareLink
	if created.URL != "https://web-pr-1.acme.berth.test/?_berth_share=tok-"+l.ID || l.Host != "web-pr-1.acme.berth.test" ||
		l.ExpiresAt.Sub(l.CreatedAt).Hours() != 72 || l.RevokedAt != nil || l.CreatedByEmail != "owner@example.com" || l.OrgID != w.orgA {
		t.Fatalf("created: %s", r.body)
	}
	c.must(201, "POST", base+"/environments/"+w.preview+"/share-links", map[string]any{}, &created) // default 24 h
	if created.ShareLink.ExpiresAt.Sub(created.ShareLink.CreatedAt).Hours() != 24 {
		t.Fatalf("default ttl: %+v", created.ShareLink)
	}
	for _, ttl := range []int{0, -1, 169} {
		if r := c.do("POST", base+"/environments/"+w.preview+"/share-links", map[string]any{"ttl_hours": ttl}); r.status != 422 {
			t.Fatalf("ttl %d: %d", ttl, r.status)
		}
	}
	if r := c.do("POST", base+"/environments/"+w.prod+"/share-links", map[string]any{}); r.status != 409 || !strings.Contains(string(r.body), "not protected") {
		t.Fatalf("production (unprotected): %d %s", r.status, r.body)
	}
	if r := c.do("POST", base+"/environments/"+bare.ID+"/share-links", map[string]any{}); r.status != 409 {
		t.Fatalf("no hostname: %d %s", r.status, r.body)
	}

	// Any member lists them (no token in the list); members create and revoke, viewers do not.
	var ls list[core.ShareLink]
	c.must(200, "GET", base+"/environments/"+w.preview+"/share-links", nil, &ls)
	if len(ls.Items) != 2 || ls.Items[0].CreatedByEmail != "owner@example.com" || strings.Contains(string(c.do("GET", base+"/environments/"+w.preview+"/share-links", nil).body), "_berth_share") {
		t.Fatalf("list: %+v", ls)
	}
	h.createUser("viewer@example.com", "viewer password")
	c.must(201, "POST", base+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	v := h.login("viewer@example.com", "viewer password")
	v.must(200, "GET", base+"/environments/"+w.preview+"/share-links", nil, nil)
	if r := v.do("POST", base+"/environments/"+w.preview+"/share-links", map[string]any{}); r.status != 403 {
		t.Fatalf("viewer create: %d", r.status)
	}
	if r := v.do("DELETE", base+"/share-links/"+l.ID, nil); r.status != 403 {
		t.Fatalf("viewer revoke: %d", r.status)
	}
	m := h.login("member@example.com", "member password")
	before := h.routes.n
	m.must(204, "DELETE", base+"/share-links/"+l.ID, nil, nil)
	m.must(204, "DELETE", base+"/share-links/"+l.ID, nil, nil) // idempotent
	if h.routes.n != before+1 {
		t.Fatalf("revocation pushed routes %d times", h.routes.n-before)
	}
	c.must(200, "GET", base+"/environments/"+w.preview+"/share-links", nil, &ls)
	for _, x := range ls.Items {
		if x.ID == l.ID && x.RevokedAt == nil {
			t.Fatal("revoked link not marked")
		}
	}

	// Another org: everything of org A is "not found".
	h.createUser("other@example.com", "other password")
	o := h.login("other@example.com", "other password")
	var org core.Org
	o.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &org)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/orgs/" + org.ID + "/environments/" + w.preview + "/share-links"},
		{"POST", "/orgs/" + org.ID + "/environments/" + w.preview + "/share-links"},
		{"DELETE", "/orgs/" + org.ID + "/share-links/" + created.ShareLink.ID},
	} {
		var body any
		if tc.method == "POST" {
			body = map[string]any{}
		}
		if r := o.do(tc.method, tc.path, body); r.status != 404 {
			t.Fatalf("%s %s: %d", tc.method, tc.path, r.status)
		}
	}
	if r := o.do("GET", base+"/environments/"+w.preview+"/share-links", nil); r.status != 404 {
		t.Fatalf("non-member on org A: %d", r.status)
	}
	// Audited.
	entries, _ := h.db.Org(w.orgA).AuditLog(ctx, 50, store.AuditCursor{})
	got := map[string]bool{}
	for _, e := range entries {
		got[e.Action] = true
	}
	if !got["share_link.create"] || !got["share_link.revoke"] {
		t.Fatalf("audit: %v", got)
	}
}

func TestShareLinksUnconfigured(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	if r := w.owner.do("POST", "/orgs/"+w.orgA+"/environments/"+w.preview+"/share-links", map[string]any{}); r.status != 503 {
		t.Fatalf("%d %s", r.status, r.body)
	}
}

// A protection change or a revocation that did not reach every ingress node says so: the
// setting is saved, but not yet in force everywhere.
func TestProtectionPushFailureWarns(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.Shares = fakeShares{} })
	w := setupWorld(t, h)
	c := w.owner
	ctx := context.Background()
	base := "/orgs/" + w.orgA
	if err := h.db.Org(w.orgA).CreateDomain(ctx, &core.Domain{ServiceID: w.svc, EnvironmentID: w.preview, Hostname: "web-pr-1.acme.berth.test", Generated: true}); err != nil {
		t.Fatal(err)
	}
	var created struct {
		ShareLink core.ShareLink `json:"share_link"`
	}
	c.must(201, "POST", base+"/environments/"+w.preview+"/share-links", map[string]any{}, &created)

	var ok struct {
		core.Project
		RoutesWarning *string `json:"routes_warning"`
	}
	c.must(200, "PATCH", base+"/projects/"+w.project, map[string]any{"protection": map[string]any{"production": true}}, &ok)
	if ok.RoutesWarning != nil || !ok.Protection.Production {
		t.Fatalf("clean push: %+v", ok)
	}
	h.routes.mu.Lock()
	h.routes.err = errors.New("routes not applied by ingress node(s) [node_x]: boom")
	h.routes.mu.Unlock()
	var warned struct {
		core.Project
		RoutesWarning string `json:"routes_warning"`
	}
	r := c.must(200, "PATCH", base+"/projects/"+w.project, map[string]any{"protection": map[string]any{"production": false}}, &warned)
	if warned.RoutesWarning == "" || warned.Protection.Production || strings.Contains(string(r.body), "node_x") {
		t.Fatalf("failed push: %s", r.body)
	}
	var rev struct {
		Revoked       bool   `json:"revoked"`
		RoutesWarning string `json:"routes_warning"`
	}
	c.must(200, "DELETE", base+"/share-links/"+created.ShareLink.ID, nil, &rev)
	if !rev.Revoked || rev.RoutesWarning == "" {
		t.Fatalf("revoke: %+v", rev)
	}
}
