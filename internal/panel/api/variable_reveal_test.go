package api

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/envsecrets"
	"github.com/evumi/berth/internal/panel/store"
)

func TestVariableRevealScopeAndAudit(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/environments/"
	path := base + w.prod + "/variables/" + w.variable + "/reveal"
	member := h.login("member@example.com", "member "+"pass"+"word")
	member.noCSRF = true
	member.must(403, "POST", path, nil, nil)
	member.noCSRF = false
	var got struct{ ID, Value string }
	r := member.must(200, "POST", path, nil, &got)
	if got.ID != w.variable || got.Value != secretA || r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("incorrect reveal or cache policy")
	}
	member.must(404, "POST", base+w.preview+"/variables/"+w.variable+"/reveal", nil, nil)
	member.must(404, "POST", base+w.prod+"/variables/missing/reveal", nil, nil)
	h.createUser("viewer@example.com", "viewer passphrase")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer passphrase")
	viewer.must(403, "POST", path, nil, nil)
	other := &core.Org{Name: "Other", Slug: "other"}
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, other)
	member.must(404, "POST", "/orgs/"+other.ID+"/environments/"+w.prod+"/variables/"+w.variable+"/reveal", nil, nil)
	if _, err := h.box.RevealVariable(context.Background(), h.db.Org(other.ID), w.prod, w.variable); err == nil {
		t.Fatal("cross-organization reveal")
	}
	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	found := false
	for _, e := range entries {
		if strings.Contains(e.Meta, secretA) || strings.Contains(e.Meta, secretB) {
			t.Fatal("audit leaked value")
		}
		if e.Action == "variable.revealed" {
			found = e.Target == "variable:"+w.variable && e.ActorID != ""
		}
	}
	if !found {
		t.Fatal("missing reveal audit")
	}
	if r := member.must(200, "GET", base+w.prod+"/variables", nil, nil); strings.Contains(string(r.body), secretA) {
		t.Fatal("list revealed value")
	}
	for i := 3; i < revealLimit; i++ {
		member.must(200, "POST", path, nil, nil)
	}
	member.must(429, "POST", path, nil, nil)
}

func TestVariableRevealExcludesPlatformCredentials(t *testing.T) {
	h, cfg := configHarness(t)
	w := setupWorld(t, h)
	ctx, os := context.Background(), h.db.Org(w.orgA)
	base := "/orgs/" + w.orgA + "/environments/" + w.prod + "/variables"
	member := h.login("member@example.com", "member "+"pass"+"word")

	// Generate the real runtime secrets in their dedicated stores. They must never join
	// the user-variable response or become addressable through the reveal endpoint.
	protected := map[string]string{}
	for _, name := range []string{store.SecretSigning, store.SecretCron, store.SecretQueueKey} {
		value, err := envsecrets.Get(ctx, h.box, os, w.prod, name)
		must(t, err)
		protected[name] = string(value)
	}
	token, err := cfg.Token(ctx, w.orgA, w.prod)
	must(t, err)
	protected[config.EnvToken] = token

	// Valkey's credential is a variable, but belongs to a hidden platform service.
	valkey := &core.Service{ProjectID: w.project, Slug: "platform-valkey", Name: "Platform Valkey",
		Source:   core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", Image: "valkey/valkey:9"},
		Platform: core.PlatformValkey}
	valkey.Defaults()
	must(t, os.CreateService(ctx, valkey))
	credential := &core.Variable{OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod,
		ServiceID: valkey.ID, Key: "REDIS_PASSWORD"}
	protected[credential.Key] = "platform-valkey-credential-fixture"
	must(t, h.box.EncryptVariable(ctx, credential, []byte(protected[credential.Key])))
	must(t, os.SetVariable(ctx, credential))

	assertNoPlatformValues := func(body []byte) {
		t.Helper()
		for name, value := range protected {
			if strings.Contains(string(body), value) {
				t.Fatalf("response exposed %s", name)
			}
		}
	}
	var listed list[variableView]
	r := member.must(200, "GET", base, nil, &listed)
	assertNoPlatformValues(r.body)
	if strings.Contains(string(r.body), secretA) || strings.Contains(string(r.body), secretB) {
		t.Fatal("variable metadata exposed user values")
	}
	for _, variable := range listed.Items {
		if _, reserved := protected[variable.Key]; reserved || variable.ServiceID == valkey.ID {
			t.Fatal("platform credential appeared in user-variable metadata")
		}
	}
	for name := range protected {
		r := member.must(404, "POST", base+"/"+name+"/reveal", nil, nil)
		assertNoPlatformValues(r.body)
	}
	r = member.must(404, "POST", base+"/"+credential.ID+"/reveal", nil, nil)
	assertNoPlatformValues(r.body)
	if _, err := h.box.RevealVariable(ctx, os, w.prod, credential.ID); err == nil {
		t.Fatal("secret store revealed a platform service credential")
	}
	r = member.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/config/tokens", nil, nil)
	assertNoPlatformValues(r.body)

	var revealed struct{ ID, Value string }
	r = member.must(200, "POST", base+"/"+w.variable+"/reveal", nil, &revealed)
	if revealed.ID != w.variable || revealed.Value != secretA || r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("authorized user variable no longer reveals correctly")
	}
	assertNoPlatformValues(r.body)
	entries, err := os.AuditLog(ctx, 100, store.AuditCursor{})
	must(t, err)
	for _, entry := range entries {
		assertNoPlatformValues([]byte(entry.Meta))
		if entry.Action == "variable.revealed" && entry.Target != "variable:"+w.variable {
			t.Fatal("platform credential was recorded as revealed")
		}
	}
}
