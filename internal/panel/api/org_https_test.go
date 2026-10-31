package api

// Tests for the org-scoped HTTPS routes (docs/DNS-PROVIDERS-AND-DB-TLS.md §3, §5): CRUD and
// permissions, the platform providers shared into an org, and the deprecated per-project alias.
// TestBearerScopeTable (oauth_test.go) already checks that every route here has a scope
// decision; TestCrossOrgAccess (e2e_test.go) already fuzzes every {org} route for cross-tenant
// leaks. These tests cover what those generic sweeps cannot: provider sharing, the alias's
// filtering and "deprecated" flag, and the certs error-to-HTTP mapping.

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/certs"
)

type httpsView struct {
	Scope             string           `json:"scope"`
	BaseDomain        string           `json:"base_domain"`
	Deprecated        bool             `json:"deprecated"`
	DefaultProviderID string           `json:"default_provider_id"`
	Providers         []providerFields `json:"providers"`
	Certificates      []certFields     `json:"certificates"`
}
type providerFields struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Configured   bool     `json:"configured"`
	Source       string   `json:"source"`
	Shared       bool     `json:"shared"`
	Zones        []string `json:"zones"`
	SharedOrgIDs []string `json:"shared_org_ids"`
}
type certFields struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	ProjectID string `json:"project_id"`
}

// TestOrgHTTPSPermissions checks member-read/owner-write and that an org owner's own providers
// round-trip through the org route (the real certs.Manager; project_https_test.go already
// exercises its encryption and no-op-edit behavior at the project alias, which is the same code
// path with a project id attached).
func TestOrgHTTPSPermissions(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, err := certs.New(certs.Config{DataDir: t.TempDir()}, h.db, h.box, h.routes)
	must(t, err)
	h.s.d.Certs = m
	base := "/orgs/" + w.orgA + "/https"
	member := h.login("member@example.com", "member password")

	member.must(403, "PUT", base+"/providers", map[string]string{"name": "CF", "token": "test-dns-credential"}, nil)
	var v httpsView
	w.owner.must(200, "GET", base, nil, &v)
	if v.Scope != "org" || v.Deprecated {
		t.Fatalf("org view %+v", v)
	}
	w.owner.must(200, "PUT", base+"/providers", map[string]string{"name": "CF", "token": "test-dns-credential"}, &v)
	if len(v.Providers) != 1 || v.Providers[0].Configured != true {
		t.Fatalf("provider not saved %+v", v)
	}
	id := v.Providers[0].ID
	member.must(403, "POST", base+"/certificates", map[string]any{"provider_id": id, "names": []string{"a.example.com"}}, nil)
	w.owner.must(200, "POST", base+"/certificates", map[string]any{"provider_id": id, "names": []string{"a.example.com"}}, &v)
	if len(v.Certificates) != 1 || v.Certificates[0].ProjectID != "" {
		t.Fatalf("certificate %+v", v.Certificates)
	}
	certID := v.Certificates[0].ID
	member.must(403, "POST", base+"/providers/"+id+"/test", nil, nil)
	member.must(403, "POST", base+"/certificates/"+certID+"/retry", nil, nil)
}

// TestOrgHTTPSSharedProvider checks that a platform provider shared into an org shows up in
// the org's view, read-only, and is neither testable nor overwritable through the org's own
// routes (docs §3.2).
func TestOrgHTTPSSharedProvider(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, err := certs.New(certs.Config{DataDir: t.TempDir()}, h.db, h.box, h.routes)
	must(t, err)
	h.s.d.Certs = m

	var pv httpsView
	w.owner.must(200, "PUT", "/platform/https/providers", map[string]string{"name": "Shared CF", "token": "fixture-platform-shared"}, &pv)
	providerID := pv.Providers[0].ID

	// Not shared yet: invisible from the org.
	var v httpsView
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/https", nil, &v)
	if len(v.Providers) != 0 {
		t.Fatalf("unshared platform provider visible: %+v", v.Providers)
	}

	must(t, m.SetProviderShares(context.Background(), providerID, []string{w.orgA}))

	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/https", nil, &v)
	if len(v.Providers) != 1 || v.Providers[0].ID != providerID || v.Providers[0].Source != "platform" || !v.Providers[0].Shared {
		t.Fatalf("shared provider not shown read-only: %+v", v.Providers)
	}
	// Not editable and not testable from the org's own routes.
	orgBase := "/orgs/" + w.orgA + "/https"
	w.owner.must(404, "POST", orgBase+"/providers/"+providerID+"/test", nil, nil)
	w.owner.must(404, "PUT", orgBase+"/providers", map[string]string{"id": providerID, "name": "renamed"}, nil)
}

// TestLegacyProjectHTTPSAlias checks the deprecated per-project route still works, filters
// certificates to the project (or unscoped ones), and marks the response deprecated.
func TestLegacyProjectHTTPSAlias(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, err := certs.New(certs.Config{DataDir: t.TempDir()}, h.db, h.box, h.routes)
	must(t, err)
	h.s.d.Certs = m

	orgBase := "/orgs/" + w.orgA + "/https"
	legacyBase := "/orgs/" + w.orgA + "/projects/" + w.project + "/https"

	var v httpsView
	w.owner.must(200, "PUT", orgBase+"/providers", map[string]string{"name": "CF", "token": "test-dns-credential"}, &v)
	id := v.Providers[0].ID

	// A certificate requested at the org level (no project) ...
	w.owner.must(200, "POST", orgBase+"/certificates", map[string]any{"provider_id": id, "names": []string{"org-wide.example.com"}}, nil)
	// ... and one requested through the legacy project route.
	w.owner.must(200, "POST", legacyBase+"/certificates", map[string]any{"provider_id": id, "names": []string{"project.example.com"}}, &v)
	if !v.Deprecated || v.Scope != "org" {
		t.Fatalf("legacy response not marked deprecated: %+v", v)
	}
	names := map[string]bool{}
	for _, c := range v.Certificates {
		names[c.Name] = true
	}
	if !names["org-wide.example.com"] || !names["project.example.com"] {
		t.Fatalf("legacy view missing certificates: %+v", v.Certificates)
	}

	// A second project in the same org only sees the unscoped certificate, never the first
	// project's.
	var proj2 struct {
		Project struct{ ID string } `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &proj2)
	var v2 httpsView
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+proj2.Project.ID+"/https", nil, &v2)
	names2 := map[string]bool{}
	for _, c := range v2.Certificates {
		names2[c.Name] = true
	}
	if !names2["org-wide.example.com"] || names2["project.example.com"] {
		t.Fatalf("legacy view leaked another project's certificate: %+v", v2.Certificates)
	}

	// The org view (no project) shows every certificate, unfiltered.
	w.owner.must(200, "GET", orgBase, nil, &v)
	if len(v.Certificates) != 2 {
		t.Fatalf("org view filtered certificates: %+v", v.Certificates)
	}

	// project_id in the body of the new org route tags the request and is validated against
	// the org.
	w.owner.must(200, "POST", orgBase+"/certificates", map[string]any{"provider_id": id, "names": []string{"tagged.example.com"}, "project_id": w.project}, &v)
	for _, c := range v.Certificates {
		if c.Name == "tagged.example.com" && c.ProjectID != w.project {
			t.Fatalf("project_id not recorded: %+v", c)
		}
	}
	w.owner.must(404, "POST", orgBase+"/certificates", map[string]any{"provider_id": id, "names": []string{"x.example.com"}, "project_id": "prj_other_org"}, nil)
}

// TestHTTPSCertificateErrorMapping checks the certs error → HTTP mapping that docs §5 adds:
// no_provider_for_zone and ambiguous_provider (422, with candidates), and
// shared_name_not_owned (422). The real certs.Manager at this point in the branch does not yet
// produce these from an empty provider_id (the zone-matching work lands in the certs package
// separately), so a fake stands in to prove the api package's mapping is correct independent
// of that timing.
func TestHTTPSCertificateErrorMapping(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	fake := &fakeHTTPSManager{}
	h.s.d.Certs = fake
	base := "/orgs/" + w.orgA + "/https"

	fake.certErr = certs.ErrNoProviderForZone{Name: "a.example.com"}
	r := w.owner.do("POST", base+"/certificates", map[string]any{"names": []string{"a.example.com"}})
	if r.status != 422 || r.errCode() != codeNoProviderForZone {
		t.Fatalf("no_provider_for_zone: %d %s", r.status, r.body)
	}

	fake.certErr = certs.ErrAmbiguousProvider{Name: "a.example.com", Candidates: []string{"dns_1", "dns_2"}}
	r = w.owner.do("POST", base+"/certificates", map[string]any{"names": []string{"a.example.com"}})
	if r.status != 422 || r.errCode() != codeAmbiguousProvider {
		t.Fatalf("ambiguous_provider: %d %s", r.status, r.body)
	}
	var body errorBody
	r.json(t, &body)
	if strings.Join(body.Error.Candidates, ",") != "dns_1,dns_2" {
		t.Fatalf("candidates not returned: %+v", body.Error)
	}

	fake.certErr = certs.ErrSharedNameNotOwned{Name: "a.example.com"}
	r = w.owner.do("POST", base+"/certificates", map[string]any{"provider_id": "dns_shared", "names": []string{"a.example.com"}})
	if r.status != 422 || r.errCode() != codeSharedNameNotOwned {
		t.Fatalf("shared_name_not_owned: %d %s", r.status, r.body)
	}
}
