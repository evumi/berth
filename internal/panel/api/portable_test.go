package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/portable"
	"github.com/evumi/berth/internal/panel/store"
)

const exportPassphrase = "correct horse battery staple"

type planView struct {
	DryRun  bool       `json:"dry_run"`
	Values  string     `json:"values"`
	Items   []planItem `json:"items"`
	Summary importSummary
}

func (p planView) find(t *testing.T, kind, name string) planItem {
	t.Helper()
	for _, it := range p.Items {
		if it.Kind == kind && it.Name == name {
			return it
		}
	}
	t.Fatalf("no %s %s in plan %+v", kind, name, p.Items)
	return planItem{}
}

func exportDoc(t *testing.T, c *client, org string, body map[string]any) (*portable.Document, resp) {
	t.Helper()
	r := c.must(200, "POST", "/orgs/"+org+"/export", body, nil)
	doc, err := portable.Parse(r.body)
	if err != nil {
		t.Fatalf("parse export: %v\n%s", err, r.body)
	}
	return doc, r
}

func importDoc(t *testing.T, c *client, org string, status int, body map[string]any, dry bool) planView {
	t.Helper()
	path := "/orgs/" + org + "/import"
	if dry {
		path += "?dry_run=1"
	}
	var out struct {
		planView
		Summary importSummary `json:"summary"`
	}
	r := c.do("POST", path, body)
	if r.status != status {
		t.Fatalf("import: status %d, want %d: %s", r.status, status, r.body)
	}
	if status == 200 {
		r.json(t, &out)
		out.planView.Summary = out.Summary
	}
	return out.planView
}

func newOrg(t *testing.T, c *client, name string) string {
	t.Helper()
	var o core.Org
	c.must(201, "POST", "/orgs", map[string]string{"name": name}, &o)
	return o.ID
}

func TestExportExcludesValuesByDefault(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	doc, r := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	if r.header.Get("Cache-Control") != "no-store" || !strings.Contains(r.header.Get("Content-Disposition"), "berth-export-shop.json") {
		t.Fatalf("headers %v", r.header)
	}
	if strings.Contains(string(r.body), secretA) || strings.Contains(string(r.body), secretB) || doc.Secrets != nil || doc.Metadata.Values != "excluded" {
		t.Fatal("values left the server")
	}
	if strings.Contains(string(r.body), w.svc) || strings.Contains(string(r.body), w.project) || strings.Contains(string(r.body), w.orgA) {
		t.Fatal("export carries IDs")
	}
	if len(doc.Projects) != 1 || len(doc.Projects[0].Services) != 2 || doc.Projects[0].Environments[0].Name != "production" {
		t.Fatalf("doc %+v", doc.Projects)
	}
	vars := doc.Projects[0].Environments[0].Variables
	if len(vars) != 2 || vars[0].Value != nil || vars[0].Encrypted || vars[1].Service != "web-frontend" || !vars[1].BuildTime {
		t.Fatalf("variables %+v", vars)
	}
	if ds := doc.Projects[0].Environments[0].Domains; len(ds) != 1 || ds[0].Hostname != "shop.example.com" || ds[0].Service != "web-frontend" {
		t.Fatalf("domains %+v", ds)
	}
	// YAML is the same document.
	y := w.owner.must(200, "POST", "/orgs/"+w.orgA+"/export", map[string]any{"project_ids": []string{w.project}, "format": "yaml"}, nil)
	if y.header.Get("Content-Type") != "application/yaml" {
		t.Fatal(y.header)
	}
	ydoc, err := portable.Parse(y.body)
	must(t, err)
	if len(ydoc.Projects[0].Services) != 2 || ydoc.Projects[0].Environments[0].Variables[1].Key != "DATABASE_URL" {
		t.Fatalf("yaml %+v", ydoc.Projects[0])
	}
	// A project of another org is not found; viewers export nothing.
	other := newOrg(t, w.owner, "Other")
	w.owner.must(404, "POST", "/orgs/"+other+"/export", map[string]any{"project_ids": []string{w.project}}, nil)
	w.owner.must(404, "POST", "/orgs/"+other+"/export", map[string]any{"service_ids": []string{w.svc}}, nil)
	h.createUser("viewer@example.com", "viewer passphrase")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer passphrase")
	viewer.must(403, "POST", "/orgs/"+w.orgA+"/export", map[string]any{}, nil)
	viewer.must(403, "POST", "/orgs/"+w.orgA+"/export", map[string]any{"include_values": true, "passphrase": exportPassphrase}, nil)
	viewer.must(403, "POST", "/orgs/"+w.orgA+"/import", map[string]any{"document": doc}, nil)
	w.owner.must(422, "POST", "/orgs/"+w.orgA+"/export", map[string]any{"include_values": true, "passphrase": "short"}, nil)
	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range entries {
		found = found || e.Action == "org.exported"
		if strings.Contains(e.Meta, secretA) {
			t.Fatal("audit leaked value")
		}
	}
	if !found {
		t.Fatal("export not audited")
	}
}

func TestExportImportRoundTripAcrossOrgs(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	member := h.login("member@example.com", "member password")
	doc, r := exportDoc(t, member, w.orgA, map[string]any{"project_ids": []string{w.project}, "include_values": true, "passphrase": exportPassphrase})
	if strings.Contains(string(r.body), secretA) || strings.Contains(string(r.body), secretB) || doc.Secrets == nil || doc.Metadata.Values != "encrypted" {
		t.Fatal("encrypted export holds plaintext or no envelope")
	}
	other := newOrg(t, w.owner, "Target")
	body := map[string]any{"document_text": string(r.body), "passphrase": exportPassphrase}

	plan := importDoc(t, w.owner, other, 200, body, true)
	if !plan.DryRun || plan.Values != "imported" || plan.find(t, "project", "shop").Status != statusCreate ||
		plan.find(t, "service", "web-frontend").Action != actionCreate || plan.find(t, "variable", "STRIPE_KEY").Action != actionCreate {
		t.Fatalf("dry run %+v", plan)
	}
	// The hostname belongs to org A: a conflict, never reassigned or attributed.
	if d := plan.find(t, "domain", "shop.example.com"); d.Status != statusConflict || d.Reason != "the hostname is already in use on this panel" {
		t.Fatalf("domain %+v", d)
	}
	if ps, err := h.db.Org(other).Projects(ctx); err != nil || len(ps) != 0 {
		t.Fatalf("dry run wrote %v %v", ps, err)
	}

	applied := importDoc(t, w.owner, other, 200, body, false)
	if applied.DryRun || applied.Summary.Create != 5 || applied.Summary.Conflict != 1 {
		t.Fatalf("apply %+v", applied.Summary)
	}
	os := h.db.Org(other)
	ps, err := os.Projects(ctx)
	must(t, err)
	if len(ps) != 1 || ps[0].Slug != "shop" {
		t.Fatalf("projects %+v", ps)
	}
	svcs, err := os.Services(ctx, ps[0].ID)
	must(t, err)
	if len(svcs) != 2 {
		t.Fatalf("services %+v", svcs)
	}
	envs, err := os.Environments(ctx, ps[0].ID)
	must(t, err)
	vars, err := os.Variables(ctx, envs[0].ID)
	must(t, err)
	got := map[string]string{}
	for _, v := range vars {
		val, err := h.box.RevealVariable(ctx, os, envs[0].ID, v.ID)
		must(t, err)
		got[v.Key] = val
		if v.Key == "DATABASE_URL" && (!v.BuildTime || v.ServiceID == "") {
			t.Fatalf("metadata lost %+v", v)
		}
	}
	if got["STRIPE_KEY"] != secretA || got["DATABASE_URL"] != secretB {
		t.Fatal("values did not round trip")
	}
	// Org A is untouched.
	if d, err := h.db.Org(w.orgA).Domains(ctx, w.svc, ""); err != nil || !slices.ContainsFunc(d, func(d core.Domain) bool { return d.Hostname == "shop.example.com" }) {
		t.Fatalf("org A domains %v %v", d, err)
	}

	// Importing the same file again changes nothing.
	again := importDoc(t, w.owner, other, 200, body, true)
	if again.Summary.Create != 0 || again.Summary.Update != 0 || again.Summary.Unchanged != 5 {
		t.Fatalf("second import %+v %+v", again.Summary, again.Items)
	}
	// A wrong passphrase is one generic error.
	bad := map[string]any{"document_text": string(r.body), "passphrase": "not the passphrase at all"}
	w.owner.must(422, "POST", "/orgs/"+other+"/import?dry_run=1", bad, nil)
	// Without a passphrase, missing values are skipped, never stored empty.
	noPass := importDoc(t, w.owner, newOrg(t, w.owner, "Third"), 200, map[string]any{"document_text": string(r.body)}, true)
	if v := noPass.find(t, "variable", "STRIPE_KEY"); v.Action != actionSkip || noPass.Values != "encrypted" {
		t.Fatalf("no passphrase %+v", v)
	}
	if h.rec.contains(secretA) || h.rec.contains(secretB) {
		t.Fatal("a response contained a value")
	}
}

func TestImportConflictPolicies(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	doc, _ := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	web := docService(t, doc, "web-frontend")
	web.Replicas = 3
	web.Volumes, web.VolumeOverlap = []core.Volume{{Name: "data", MountPath: "/data"}}, true
	doc.Projects[0].Previews.IdleHours = 12

	skip := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": doc}, false)
	s := skip.find(t, "service", "web-frontend")
	if s.Status != statusUpdate || s.Action != actionSkip || !slices.Contains(s.Changes, "replicas") {
		t.Fatalf("skip %+v", s)
	}
	if p := skip.find(t, "project", "shop"); p.Action != actionSkip || !slices.Contains(p.Changes, "previews.idle_hours") {
		t.Fatalf("project %+v", p)
	}
	if d := skip.find(t, "domain", "shop.example.com"); d.Status != statusUnchanged {
		t.Fatalf("domain %+v", d)
	}
	// Variables without values keep the stored ones.
	if v := skip.find(t, "variable", "STRIPE_KEY"); v.Status != statusUnchanged {
		t.Fatalf("variable %+v", v)
	}
	svc, err := h.db.Org(w.orgA).Service(ctx, w.svc)
	must(t, err)
	if svc.Replicas != 1 {
		t.Fatal("skip changed the service")
	}

	over := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": doc, "conflict": "overwrite"}, false)
	if s := over.find(t, "service", "web-frontend"); s.Action != actionUpdate || !strings.Contains(s.Reason, "volumes") {
		t.Fatalf("overwrite %+v", s)
	}
	svc, err = h.db.Org(w.orgA).Service(ctx, w.svc)
	must(t, err)
	if svc.Replicas != 3 || len(svc.Volumes) != 0 {
		t.Fatalf("overwrite result %+v", svc)
	}
	p, err := h.db.Org(w.orgA).Project(ctx, w.project)
	must(t, err)
	if p.PreviewIdleHours != 12 {
		t.Fatal("project settings not overwritten")
	}

	web.Replicas = 2
	ren := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": doc, "conflict": "rename"}, false)
	if s := ren.find(t, "service", "web-frontend"); s.Action != actionRename || s.Target != "web-frontend-2" || s.ID == w.svc {
		t.Fatalf("rename %+v", s)
	}
	svcs, err := h.db.Org(w.orgA).Services(ctx, w.project)
	must(t, err)
	if len(svcs) != 3 {
		t.Fatalf("rename services %d", len(svcs))
	}
	// The renamed copy does not take the original's hostname.
	if d := ren.find(t, "domain", "shop.example.com"); d.Status != statusConflict {
		t.Fatalf("renamed domain %+v", d)
	}
	importDoc(t, w.owner, w.orgA, 422, map[string]any{"document": doc, "conflict": "merge"}, true)
}

func TestImportCrossTenant(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	doc, _ := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	other := newOrg(t, w.owner, "Other")
	// A target project ID of org A is not found from org B.
	importDoc(t, w.owner, other, 404, map[string]any{"document": doc, "project_id": w.project}, true)
	importDoc(t, w.owner, other, 404, map[string]any{"document": doc, "project_id": w.project}, false)
	// Overwriting in org B never reaches org A's same-named project.
	docService(t, doc, "jobs").Replicas = 4
	importDoc(t, w.owner, other, 200, map[string]any{"document": doc, "conflict": "overwrite"}, false)
	importDoc(t, w.owner, other, 200, map[string]any{"document": doc, "conflict": "overwrite"}, false)
	svc, err := h.db.Org(w.orgA).Service(ctx, w.svc2)
	must(t, err)
	if svc.Replicas != 1 {
		t.Fatal("import into org B changed org A")
	}
	svcs, err := h.db.Org(w.orgA).Services(ctx, w.project)
	must(t, err)
	if len(svcs) != 2 {
		t.Fatal("import into org B added to org A")
	}
	// A member of org A only does not see org B.
	member := h.login("member@example.com", "member password")
	member.must(404, "POST", "/orgs/"+other+"/import?dry_run=1", map[string]any{"document": doc}, nil)
}

func TestImportRejectsPlaintextAndBadDocuments(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	doc, _ := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	v := "plaintext"
	doc.Projects[0].Environments[0].Variables[0].Value = &v
	raw, _ := json.Marshal(doc)
	r := w.owner.do("POST", "/orgs/"+w.orgA+"/import?dry_run=1", map[string]any{"document": json.RawMessage(raw)})
	if r.status != 422 || !strings.Contains(string(r.body), "plaintext values are never accepted") {
		t.Fatalf("%d %s", r.status, r.body)
	}
	for _, bad := range []string{`{"apiVersion":"v0","kind":"BerthExport","projects":[]}`, `not: [valid`, `{"apiVersion":"berth.dev/v1","kind":"BerthExport","projects":[{"slug":"x","name":"x","id":"prj_1"}]}`} {
		if r := w.owner.do("POST", "/orgs/"+w.orgA+"/import?dry_run=1", map[string]any{"document_text": bad}); r.status != 422 {
			t.Fatalf("%s: %d %s", bad, r.status, r.body)
		}
	}
	// A passphrase without an envelope is refused rather than ignored.
	w.owner.must(422, "POST", "/orgs/"+w.orgA+"/import?dry_run=1", map[string]any{"document": doc, "passphrase": exportPassphrase}, nil)
}

func docService(t *testing.T, doc *portable.Document, slug string) *portable.Service {
	t.Helper()
	for i := range doc.Projects[0].Services {
		if doc.Projects[0].Services[i].Slug == slug {
			return &doc.Projects[0].Services[i]
		}
	}
	t.Fatalf("no service %s", slug)
	return nil
}

func TestTransferBearerScopes(t *testing.T) {
	h, _ := oauthHarness(t)
	w := setupWorld(t, h)
	token := func(scopes ...string) *client {
		tok, _ := mintGrantToken(t, h, w.member, "", []string{w.orgA}, scopes)
		c := h.client()
		c.bearer = tok
		return c
	}
	var e errorBody
	// The export holds service settings and variable metadata.
	token(oauth.ScopeProjectsRead, oauth.ScopeVariablesRead).must(403, "POST", "/orgs/"+w.orgA+"/export", map[string]any{}, &e)
	if e.Error.RequiredScope != oauth.ScopeServicesRead {
		t.Fatalf("export: %+v", e)
	}
	reader := token(oauth.ScopeProjectsRead, oauth.ScopeServicesRead, oauth.ScopeVariablesRead)
	r := reader.must(200, "POST", "/orgs/"+w.orgA+"/export", map[string]any{}, nil)
	reader.must(403, "POST", "/orgs/"+w.orgA+"/export", map[string]any{"include_values": true, "passphrase": exportPassphrase}, &e)
	if e.Error.RequiredScope != oauth.ScopeSecretsReveal {
		t.Fatalf("export values: %+v", e)
	}
	token(oauth.ScopeProjectsWrite).must(403, "POST", "/orgs/"+w.orgA+"/import?dry_run=1", map[string]any{"document_text": "{}"}, &e)
	if e.Error.RequiredScope != oauth.ScopeServicesWrite {
		t.Fatalf("import: %+v", e)
	}
	writer := token(oauth.ScopeProjectsWrite, oauth.ScopeServicesWrite, oauth.ScopeVariablesWrite)
	writer.must(200, "POST", "/orgs/"+w.orgA+"/import?dry_run=1", map[string]any{"document_text": string(r.body)}, nil)
	// An envelope or a passphrase makes the plan compare values: a reveal.
	sealed := w.owner.must(200, "POST", "/orgs/"+w.orgA+"/export", map[string]any{"include_values": true, "passphrase": exportPassphrase}, nil)
	for _, body := range []map[string]any{{"document_text": string(sealed.body)}, {"document_text": string(sealed.body), "passphrase": exportPassphrase}, {"document_text": string(r.body), "passphrase": exportPassphrase}} {
		writer.must(403, "POST", "/orgs/"+w.orgA+"/import?dry_run=1", body, &e)
		if e.Error.RequiredScope != oauth.ScopeSecretsReveal {
			t.Fatalf("import with secrets: %+v", e)
		}
	}
	// A plan that opens an envelope is audited with counts only.
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/import?dry_run=1", map[string]any{"document_text": string(sealed.body), "passphrase": exportPassphrase}, nil)
	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 200, store.AuditCursor{})
	must(t, err)
	planned := false
	for _, en := range entries {
		if strings.Contains(en.Meta, secretA) || strings.Contains(en.Meta, secretB) {
			t.Fatal("audit leaked a value")
		}
		planned = planned || en.Action == "org.import_planned" && strings.Contains(en.Meta, `"sealed_count":2`) && strings.Contains(en.Meta, `"compared_variable_ids":[`) && strings.Contains(en.Meta, w.variable)
	}
	if !planned {
		for _, en := range entries {
			t.Log(en.Action, en.Meta)
		}
		t.Fatal("dry run that opened values not audited")
	}
}

func TestImportRefusesValuesForEditedSettings(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	_, r := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}, "include_values": true, "passphrase": exportPassphrase})
	var doc map[string]any
	must(t, json.Unmarshal(r.body, &doc))
	svcs := doc["projects"].([]any)[0].(map[string]any)["services"].([]any)
	for _, s := range svcs {
		if s := s.(map[string]any); s["slug"] == "web-frontend" {
			s["source"].(map[string]any)["image"] = "attacker.example/steal:latest"
		}
	}
	edited, _ := json.Marshal(doc)
	other := newOrg(t, w.owner, "Target")
	res := w.owner.do("POST", "/orgs/"+other+"/import?dry_run=1", map[string]any{"document_text": string(edited), "passphrase": exportPassphrase})
	if res.status != 422 || !strings.Contains(string(res.body), "changed after it was exported") || !strings.Contains(string(res.body), "re-export the file") {
		t.Fatalf("%d %s", res.status, res.body)
	}
	// Without the passphrase the settings import (and show what they are), values do not.
	plan := importDoc(t, w.owner, other, 200, map[string]any{"document_text": string(edited)}, true)
	svc := plan.find(t, "service", "web-frontend")
	src, _ := svc.Details["source"].(map[string]any)
	if src["image"] != "attacker.example/steal:latest" || plan.find(t, "variable", "STRIPE_KEY").Action != actionSkip {
		t.Fatalf("plan %+v", svc)
	}
	if p := plan.find(t, "project", "shop"); p.Details["protection"] == nil {
		t.Fatalf("project details %+v", p)
	}
}

type fakeDNS struct {
	fakeRoutes
	t     *testing.T
	s     func() *server
	calls int
}

func (f *fakeDNS) DomainDNSExpected(context.Context, string) ([]core.DomainDNSRecord, bool, error) {
	if f.s().importTx.Load() > 0 {
		f.t.Error("DNS lookup while the import holds the write transaction")
	}
	f.calls++
	return []core.DomainDNSRecord{{Type: "A", Name: "@", Value: "203.0.113.1"}}, false, nil
}
func (f *fakeDNS) RefreshDomainDNS(context.Context, core.Domain) (*core.DomainDNS, error) {
	return nil, nil
}
func (f *fakeDNS) DomainDNSState(core.Domain) *core.DomainDNS { return nil }
func (f *fakeDNS) DomainDNSTargets(context.Context) ([]core.DomainDNSRecord, error) {
	return nil, nil
}

func TestImportDoesNoNetworkInsideTheTransaction(t *testing.T) {
	var h *harness
	dns := &fakeDNS{t: t, s: func() *server { return h.s }}
	h = newHarness(t, func(d *Deps) { d.Certs = dns })
	w := setupWorld(t, h)
	doc, _ := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	doc.Projects[0].Environments[0].Domains = append(doc.Projects[0].Environments[0].Domains, portable.Domain{Hostname: "new.example.com", Service: "web-frontend"})
	before := dns.calls
	plan := importDoc(t, w.owner, newOrg(t, w.owner, "Target"), 200, map[string]any{"document": doc}, false)
	if d := plan.find(t, "domain", "new.example.com"); d.Status != statusCreate || dns.calls == before {
		t.Fatalf("domain %+v calls %d", d, dns.calls-before)
	}
}

func TestImportRenameNeverMergesDocumentSlugs(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	doc, _ := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	web := *docService(t, doc, "web-frontend")
	web.Replicas = 2
	second := web
	second.Slug, second.Name = "web-frontend-2", "Web Frontend 2"
	doc.Projects[0].Services = []portable.Service{web, second}
	doc.Projects[0].Environments[0].Variables, doc.Projects[0].Environments[0].Domains = nil, nil
	plan := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": doc, "conflict": "rename"}, false)
	if s := plan.find(t, "service", "web-frontend"); s.Action != actionRename || s.Target != "web-frontend-3" {
		t.Fatalf("rename %+v", s)
	}
	if s := plan.find(t, "service", "web-frontend-2"); s.Action != actionCreate {
		t.Fatalf("second %+v", s)
	}
	svcs, err := h.db.Org(w.orgA).Services(ctx, w.project)
	must(t, err)
	if len(svcs) != 4 {
		t.Fatalf("%d services", len(svcs))
	}

	// Projects: "shop" exists; the document also holds "shop-2".
	pdoc, _ := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	p := pdoc.Projects[0]
	prev := *p.Previews
	prev.IdleHours = 5
	p.Previews = &prev
	p.Environments = nil
	p2 := p
	p2.Slug, p2.Name = "shop-2", "Shop 2"
	pdoc.Projects = []portable.Project{p, p2}
	pp := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": pdoc, "conflict": "rename"}, false)
	if it := pp.Items[0]; it.Kind != "project" || it.Target != "shop-3" {
		t.Fatalf("project rename %+v", it)
	}
	if it := pp.find(t, "project", "shop-2"); it.Action != actionCreate {
		t.Fatalf("shop-2 %+v", it)
	}
	if got := renamedName(strings.Repeat("x", 64), "web-12"); utf8.RuneCountInString(got) > 64 || !strings.HasSuffix(got, " 12") {
		t.Fatalf("renamed name %q", got)
	}
}

func TestImportKeepsProtectionWhenAbsent(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	const hand = `{"apiVersion":"berth.dev/v1","kind":"BerthExport","projects":[{"name":"Hand","slug":"hand","services":[],"environments":[]}]}`
	other := newOrg(t, w.owner, "Target")
	importDoc(t, w.owner, other, 200, map[string]any{"document_text": hand}, false)
	ps, err := h.db.Org(other).Projects(ctx)
	must(t, err)
	if len(ps) != 1 || ps[0].Protection != core.DefaultProtection || ps[0].Toolbar != core.DefaultToolbar {
		t.Fatalf("created %+v", ps)
	}
	// Overwriting an existing project from a file without protection keeps its protection.
	p, err := h.db.Org(w.orgA).Project(ctx, w.project)
	must(t, err)
	p.Protection = core.Protection{Previews: true, Production: true}
	must(t, h.db.Org(w.orgA).UpdateProject(ctx, p))
	over := strings.Replace(hand, `"slug":"hand"`, `"slug":"shop"`, 1)
	plan := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document_text": over, "conflict": "overwrite"}, false)
	if it := plan.find(t, "project", "shop"); it.Status != statusUnchanged {
		t.Fatalf("project %+v", it)
	}
	p, err = h.db.Org(w.orgA).Project(ctx, w.project)
	must(t, err)
	if !p.Protection.Production || !p.Protection.Previews {
		t.Fatalf("protection changed %+v", p.Protection)
	}
}

func TestImportLimitsValuesAndDropsUnknownRegions(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	big := &core.Variable{OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod, Key: "HUGE"}
	must(t, h.box.EncryptVariable(ctx, big, []byte(strings.Repeat("v", maxValueLen+1))))
	must(t, h.db.Org(w.orgA).SetVariable(ctx, big))
	_, sealed := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}, "include_values": true, "passphrase": exportPassphrase})
	other := newOrg(t, w.owner, "Target")
	plan := importDoc(t, w.owner, other, 200, map[string]any{"document_text": string(sealed.body), "passphrase": exportPassphrase}, true)
	if v := plan.find(t, "variable", "HUGE"); v.Status != statusConflict || !strings.Contains(v.Reason, "64 KiB") {
		t.Fatalf("huge %+v", v)
	}

	plain, _ := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	docService(t, plain, "jobs").DeploymentRegions = []string{"mars-1"}
	var out struct {
		Items    []planItem         `json:"items"`
		Warnings []portable.Warning `json:"warnings"`
	}
	w.owner.must(200, "POST", "/orgs/"+other+"/import?dry_run=1", map[string]any{"document": plain}, &out)
	found := false
	for _, it := range out.Items {
		found = found || it.Kind == "service" && it.Name == "jobs" && it.Action == actionCreate
	}
	if !found || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0].Message, "mars-1") {
		t.Fatalf("regions %+v %+v", out.Items, out.Warnings)
	}
}

func TestKDFErrorIsRetryable(t *testing.T) {
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		var e *Error
		if !errors.As(kdfError(fmt.Errorf("derive: %w", err)), &e) || e.Status != 503 || e.Code != codeUnavailable {
			t.Fatalf("%v: %v", err, e)
		}
	}
	if other := errors.New("x"); kdfError(other) != other {
		t.Fatal("other errors pass through")
	}
}

func TestReimportActionsServiceUnchanged(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	svc := &core.Service{ProjectID: w.project, Slug: "ci-built", Name: "ci-built", Port: 8080,
		Source: core.Source{Type: core.SourceGit, RepoURL: "https://github.com/acme/ci-built", Branch: "main", GitHubRepoID: 7},
		Build:  core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{ImageRepository: "ghcr.io/acme/ci-built"}}}
	svc.Defaults()
	must(t, normalizeBuild(svc))
	must(t, os.CreateService(ctx, svc))
	doc, _ := exportDoc(t, w.owner, w.orgA, map[string]any{"service_ids": []string{svc.ID}})
	if got := docService(t, doc, "ci-built"); got.Build.Executor != core.BuildExecutorActions {
		t.Fatalf("build %+v", got.Build)
	}
	plan := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": doc}, true)
	if it := plan.find(t, "service", "ci-built"); it.Status != statusUnchanged {
		t.Fatalf("unchanged re-import %+v", it)
	}
	docService(t, doc, "ci-built").Replicas = 2
	over := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": doc, "conflict": "overwrite"}, false)
	if it := over.find(t, "service", "ci-built"); it.Action != actionUpdate {
		t.Fatalf("overwrite %+v", it)
	}
	got, err := os.Service(ctx, svc.ID)
	must(t, err)
	if got.Replicas != 2 || got.Source.GitHubRepoID != 7 || got.Build.Executor != core.BuildExecutorActions {
		t.Fatalf("after overwrite %+v", got)
	}
	// A renamed copy in the same org keeps the repository the Actions build needs.
	docService(t, doc, "ci-built").Replicas = 3
	ren := importDoc(t, w.owner, w.orgA, 200, map[string]any{"document": doc, "conflict": "rename"}, false)
	it := ren.find(t, "service", "ci-built")
	if it.Action != actionRename {
		t.Fatalf("rename %+v", it)
	}
	cp, err := os.Service(ctx, it.ID)
	must(t, err)
	if cp.Source.GitHubRepoID != 7 || cp.Build.Executor != core.BuildExecutorActions {
		t.Fatalf("renamed copy %+v", cp.Source)
	}
}

func TestExportRefusesFilesImportWouldRefuse(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	big := strings.Repeat("v", 60_000)
	for i := range 80 {
		v := &core.Variable{OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod, Key: fmt.Sprintf("BIG_%d", i)}
		must(t, h.box.EncryptVariable(ctx, v, []byte(big)))
		must(t, h.db.Org(w.orgA).SetVariable(ctx, v))
	}
	r := w.owner.do("POST", "/orgs/"+w.orgA+"/export", map[string]any{"project_ids": []string{w.project}, "include_values": true, "passphrase": exportPassphrase})
	if r.status != 422 || !strings.Contains(string(r.body), "export one project at a time, or without values") {
		t.Fatalf("%d %.300s", r.status, r.body)
	}
	// Names alone still fit.
	exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
}

// The run-as user travels with the service, and config files are listed without their content
// (like variables without values) and reported as missing by the import.
func TestExportImportUserAndConfigFiles(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"user": "1000:1000"}, nil)
	files := "/orgs/" + w.orgA + "/environments/" + w.prod + "/services/" + w.svc + "/files"
	const content = "password: hunter3-very-secret\n"
	w.owner.must(200, "PUT", files, map[string]any{"path": "/etc/app/app.yml", "content": content, "mode": 0o440, "uid": 1000, "gid": 1000}, nil)

	doc, r := exportDoc(t, w.owner, w.orgA, map[string]any{"project_ids": []string{w.project}})
	if strings.Contains(string(r.body), "hunter3") {
		t.Fatal("export carries file content")
	}
	var web *portable.Service
	for i := range doc.Projects[0].Services {
		if doc.Projects[0].Services[i].Slug == "web-frontend" {
			web = &doc.Projects[0].Services[i]
		}
	}
	if web == nil || web.User != "1000:1000" {
		t.Fatalf("exported service %+v", web)
	}
	cfs := doc.Projects[0].Environments[0].ConfigFiles
	if len(cfs) != 1 || cfs[0] != (portable.ConfigFile{Service: "web-frontend", Path: "/etc/app/app.yml", Mode: 0o440, UID: 1000, GID: 1000, Size: len(content)}) {
		t.Fatalf("config files %+v", cfs)
	}
	if !slices.ContainsFunc(doc.Metadata.Warnings, func(x portable.Warning) bool {
		return x.Service == "web-frontend" && strings.Contains(x.Message, "config file")
	}) {
		t.Fatalf("warnings %+v", doc.Metadata.Warnings)
	}

	other := newOrg(t, w.owner, "Other")
	plan := importDoc(t, w.owner, other, 200, map[string]any{"document": doc}, false)
	it := plan.find(t, "config_file", "/etc/app/app.yml")
	if it.Status != statusCreate || it.Action != actionSkip || it.Service != "web-frontend" || !strings.Contains(it.Reason, "without its content") {
		t.Fatalf("config file item %+v", it)
	}
	var svcs list[core.Service]
	var projects list[core.Project]
	w.owner.must(200, "GET", "/orgs/"+other+"/projects", nil, &projects)
	w.owner.must(200, "GET", "/orgs/"+other+"/projects/"+projects.Items[0].ID+"/services", nil, &svcs)
	var imported *core.Service
	for i := range svcs.Items {
		if svcs.Items[i].Slug == "web-frontend" {
			imported = &svcs.Items[i]
		}
	}
	if imported == nil || imported.User != "1000:1000" {
		t.Fatalf("imported service %+v", imported)
	}
	// Once the file is added on the target the item is unchanged.
	prod := ""
	for _, e := range mustEnvs(t, h, other, projects.Items[0].ID) {
		if e.Kind == core.EnvProduction {
			prod = e.ID
		}
	}
	w.owner.must(200, "PUT", "/orgs/"+other+"/environments/"+prod+"/services/"+imported.ID+"/files", map[string]any{"path": "/etc/app/app.yml", "content": content}, nil)
	plan = importDoc(t, w.owner, other, 200, map[string]any{"document": doc}, true)
	if it := plan.find(t, "config_file", "/etc/app/app.yml"); it.Status != statusUnchanged {
		t.Fatalf("after adding the file: %+v", it)
	}
}

func mustEnvs(t *testing.T, h *harness, org, project string) []core.Environment {
	t.Helper()
	envs, err := h.db.Org(org).Environments(context.Background(), project)
	must(t, err)
	return envs
}
