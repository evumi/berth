package api

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/apitokens"
	"github.com/evumi/berth/internal/queues"
	"github.com/evumi/berth/internal/queues/cfcompat"
)

type tokenQueues struct{ env string }

func (q *tokenQueues) CFQueue(_ context.Context, _, _, env, name string) (*cfcompat.Queue, error) {
	q.env = env
	return &cfcompat.Queue{Def: queues.Def{Env: env, Name: name}}, nil
}

func TestAPITokensAPI(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/api-tokens"

	var created struct {
		Token  apiTokenView `json:"token"`
		Secret string       `json:"secret"`
	}
	r := c.must(201, "POST", base, map[string]any{"name": " ci ", "environment_id": w.prod,
		"permissions": []string{"queues:send", "queues:consume", "queues:send"}, "expires_in_days": 30}, &created)
	tk := created.Token
	if !apitokens.WellFormed(created.Secret) || tk.Prefix != created.Secret[:apitokens.PrefixLen] || tk.Name != "ci" ||
		tk.EnvironmentID != w.prod || tk.EnvironmentName != "production" || strings.Join(tk.Permissions, ",") != "queues:consume,queues:send" ||
		tk.ExpiresAt == nil || tk.ExpiresAt.Sub(tk.CreatedAt) != 30*24*time.Hour || tk.LastUsedAt != nil || tk.CreatedByEmail != "owner@example.com" {
		t.Fatalf("created %s", r.body)
	}
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatal("the secret must not be cached")
	}
	var never struct {
		Token apiTokenView `json:"token"`
	}
	c.must(201, "POST", base, map[string]any{"name": "preview pull", "environment_id": w.preview, "permissions": []string{"queues:consume"},
		"expires_in_days": nil}, &never)
	if never.Token.ExpiresAt != nil {
		t.Fatalf("no expiry: %+v", never.Token)
	}

	for _, bad := range []struct {
		body  map[string]any
		field string
	}{
		{map[string]any{"name": "", "environment_id": w.prod, "permissions": []string{"queues:send"}}, "name"},
		{map[string]any{"name": strings.Repeat("x", 65), "environment_id": w.prod, "permissions": []string{"queues:send"}}, "name"},
		{map[string]any{"name": "x", "environment_id": "env_nope", "permissions": []string{"queues:send"}}, "environment_id"},
		{map[string]any{"name": "x", "environment_id": w.prod, "permissions": []string{}}, "permissions"},
		{map[string]any{"name": "x", "environment_id": w.prod, "permissions": []string{"kv:read"}}, "permissions"},
		{map[string]any{"name": "x", "environment_id": w.prod, "permissions": []string{"queues:send"}, "expires_in_days": 0}, "expires_in_days"},
		{map[string]any{"name": "x", "environment_id": w.prod, "permissions": []string{"queues:send"}, "expires_in_days": 3651}, "expires_in_days"},
	} {
		r := c.do("POST", base, bad.body)
		var e errorBody
		r.json(t, &e)
		if r.status != 422 || e.Error.Field != bad.field {
			t.Errorf("%v: %d %s", bad.body, r.status, r.body)
		}
	}

	// The secret is in no list, no audit entry and not in the database; its hash is.
	var l list[apiTokenView]
	r = c.must(200, "GET", base, nil, &l)
	if len(l.Items) != 2 || l.Items[0].ID != never.Token.ID || l.Items[1].ID != tk.ID || strings.Contains(string(r.body), created.Secret) {
		t.Fatalf("list %s", r.body)
	}
	var audit list[core.AuditEntry]
	r = c.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, &audit)
	if strings.Contains(string(r.body), created.Secret) || !strings.Contains(string(r.body), "api_token.create") || !strings.Contains(string(r.body), tk.ID) {
		t.Fatalf("audit %s", r.body)
	}
	if raw := h.rawDB(); bytes.Contains(raw, []byte(created.Secret)) || !bytes.Contains(raw, apitokens.Hash(created.Secret)) {
		t.Fatal("the database must hold the hash, never the secret")
	}

	// The secret works on the panel's /client/v4 until it is revoked.
	tq := &tokenQueues{}
	cf := apitokens.Handler(&apitokens.Resolver{Store: h.db, Queues: tq})
	pull := func(secret string) int {
		req := httptest.NewRequest("POST", "/client/v4/accounts/"+w.project+"/queues/jobs/messages/pull", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		cf.ServeHTTP(rec, req)
		return rec.Code
	}
	// The fake queue is a push queue (no mode): reaching it at all proves the token resolved.
	if code := pull(created.Secret); code != 409 || tq.env != w.prod {
		t.Fatalf("token before revoke: %d %q", code, tq.env)
	}
	c.must(200, "GET", base, nil, &l)
	if l.Items[1].LastUsedAt == nil {
		t.Fatalf("last_used_at %+v", l.Items[1])
	}

	// Viewers read, members write.
	viewer := h.createUser("viewer@example.com", "viewer password")
	_ = viewer
	c.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	v := h.login("viewer@example.com", "viewer password")
	v.must(200, "GET", base, nil, nil)
	if r := v.do("POST", base, map[string]any{"name": "x", "environment_id": w.prod, "permissions": []string{"queues:send"}}); r.status != 403 {
		t.Fatalf("viewer create: %d", r.status)
	}
	if r := v.do("DELETE", base+"/"+tk.ID, nil); r.status != 403 {
		t.Fatalf("viewer revoke: %d", r.status)
	}
	m := h.login("member@example.com", "member password")
	m.must(201, "POST", base, map[string]any{"name": "member's", "environment_id": w.prod, "permissions": []string{"queues:send"}}, nil)

	// Another org sees none of it.
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	var projB struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "B"}, &projB)
	ob := "/orgs/" + orgB.ID + "/projects/"
	b.must(404, "GET", ob+w.project+"/api-tokens", nil, nil)
	b.must(404, "DELETE", ob+projB.Project.ID+"/api-tokens/"+tk.ID, nil, nil)
	b.must(404, "DELETE", ob+w.project+"/api-tokens/"+tk.ID, nil, nil)
	// B's project with A's environment.
	if r := b.do("POST", ob+projB.Project.ID+"/api-tokens", map[string]any{"name": "x", "environment_id": w.prod, "permissions": []string{"queues:send"}}); r.status != 422 {
		t.Fatalf("B with A's environment: %d %s", r.status, r.body)
	}
	if r := b.do("POST", ob+projB.Project.ID+"/api-tokens", map[string]any{"name": "x", "environment_id": projB.Env.ID, "permissions": []string{"queues:send"}}); r.status != 201 {
		t.Fatalf("B's own: %d %s", r.status, r.body)
	}
	// A's token in another project of A's org is not found under that project.
	var proj2 struct {
		Project core.Project `json:"project"`
	}
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &proj2)
	c.must(404, "DELETE", "/orgs/"+w.orgA+"/projects/"+proj2.Project.ID+"/api-tokens/"+tk.ID, nil, nil)

	c.must(204, "DELETE", base+"/"+tk.ID, nil, nil)
	c.must(204, "DELETE", base+"/"+tk.ID, nil, nil) // again: nothing to do
	c.must(200, "GET", base, nil, &l)
	for _, x := range l.Items {
		if x.ID == tk.ID {
			t.Fatal("a revoked token is listed")
		}
	}
	if code := pull(created.Secret); code != 403 {
		t.Fatalf("token after revoke: %d", code)
	}
	r = c.must(200, "GET", "/orgs/"+w.orgA+"/audit", nil, nil)
	if !strings.Contains(string(r.body), "api_token.revoke") {
		t.Fatal("no revoke audit entry")
	}
}

func TestAPITokenQuota(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/api-tokens"
	body := map[string]any{"name": "x", "environment_id": w.prod, "permissions": []string{"queues:send"}}
	for i := 0; i < maxAPITokensPerProject; i++ {
		w.owner.must(201, "POST", base, body, nil)
	}
	if r := w.owner.do("POST", base, body); r.status != 429 || r.errCode() != "quota_exceeded" {
		t.Fatalf("quota: %d %s", r.status, r.body)
	}
}
