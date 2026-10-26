package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/store"
)

type cfgResp struct {
	EnvironmentID string              `json:"environment_id"`
	Version       int64               `json:"version"`
	Digest        string              `json:"digest"`
	Document      json.RawMessage     `json:"document"`
	Size          int                 `json:"size"`
	UpdatedBy     string              `json:"updated_by"`
	UpdatedEmail  string              `json:"updated_by_email"`
	Warnings      []configdoc.Warning `json:"warnings"`
}

func configHarness(t *testing.T) (*harness, *config.Service) {
	svc := &config.Service{}
	h := newHarness(t, func(d *Deps) { d.Config = svc })
	svc.Store, svc.Box = h.db, h.box
	return h, svc
}

func TestConfigAPI(t *testing.T) {
	h, svc := configHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/environments/" + w.prod + "/config"

	var got cfgResp
	c.must(200, "GET", base, nil, &got)
	if got.Version != 0 || string(got.Document) != "{}" || got.Digest != configdoc.Digest([]byte("{}")) || got.Size != 2 || got.Warnings == nil {
		t.Fatalf("empty config: %+v", got)
	}

	// validation: shape, keys, size, base_version
	for _, tc := range []struct {
		body  any
		field string
	}{
		{map[string]any{"document": []int{1}, "base_version": 0}, "document"},
		{map[string]any{"document": "x", "base_version": 0}, "document"},
		{map[string]any{"document": map[string]any{"bad key": 1}, "base_version": 0}, "document.bad key"},
		{map[string]any{"document": map[string]any{"a": strings.Repeat("x", configdoc.MaxDocumentBytes)}, "base_version": 0}, "document"},
		{map[string]any{"document": map[string]any{"a": 1}}, "base_version"},
	} {
		r := c.do("PUT", base, tc.body)
		var e errorBody
		_ = json.Unmarshal(r.body, &e)
		if r.status != 422 || e.Error.Code != "invalid" || e.Error.Field != tc.field {
			t.Fatalf("%v: %d %s", tc.field, r.status, r.body)
		}
	}

	doc := `{"stripe_secret_key": "sk_live_abcdefgh12345678", "feature": {"beta": true, "limit": 10}, "name": "<shop> & co"}`
	r := c.do("PUT", base, `{"base_version": 0, "document": `+doc+`}`)
	if r.status != 200 {
		t.Fatalf("put: %d %s", r.status, r.body)
	}
	r.json(t, &got)
	want := `{"feature":{"beta":true,"limit":10},"name":"<shop> & co","stripe_secret_key":"sk_live_abcdefgh12345678"}`
	// (the API's JSON encoder escapes <, > and &; the stored and served bytes do not)
	if got.Version != 1 || !sameJSON(got.Document, want) || got.Size != len(want) || got.Digest != configdoc.Digest([]byte(want)) || got.UpdatedEmail != "owner@example.com" {
		t.Fatalf("put result: %+v", got)
	}
	if len(got.Warnings) != 1 || got.Warnings[0] != (configdoc.Warning{Path: "stripe_secret_key", Code: "secret_pattern"}) {
		t.Fatalf("warnings: %+v", got.Warnings)
	}
	if strings.Contains(string(r.body), "warnings\":[{\"path\":\"stripe_secret_key\",\"code\":\"secret_pattern\",\"value") {
		t.Fatal("warning carries the value")
	}

	// stale base -> 409
	if r := c.do("PUT", base, map[string]any{"document": map[string]any{"x": 1}, "base_version": 0}); r.status != 409 || r.errCode() != "conflict" {
		t.Fatalf("stale: %d %s", r.status, r.body)
	}
	c.must(200, "PUT", base, map[string]any{"document": map[string]any{"feature": map[string]any{"beta": false}, "new": 1}, "base_version": 1}, &got)
	if got.Version != 2 {
		t.Fatalf("v2: %+v", got)
	}

	// audit: key names only
	l, err := h.db.Org(w.orgA).AuditLog(context.Background(), 20, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	var updates []string
	for _, e := range l {
		if e.Action == "config.update" {
			updates = append(updates, e.Meta)
		}
	}
	if len(updates) != 2 || !strings.Contains(updates[0], `"added":["new"]`) || !strings.Contains(updates[0], `"removed":["name","stripe_secret_key"]`) ||
		!strings.Contains(updates[0], `"changed":["feature"]`) {
		t.Fatalf("audit: %v", updates)
	}
	for _, m := range updates {
		if strings.Contains(m, "sk_live") || strings.Contains(m, "shop") {
			t.Fatalf("audit carries a value: %s", m)
		}
	}

	// versions + rollback
	var vs list[configVersionView]
	c.must(200, "GET", base+"/versions?limit=1", nil, &vs)
	if len(vs.Items) != 1 || vs.Items[0].Version != 2 || vs.Next != "2" || vs.Items[0].CreatedByEmail != "owner@example.com" || vs.Items[0].Document != nil {
		t.Fatalf("versions page: %+v", vs)
	}
	c.must(200, "GET", base+"/versions?before=2", nil, &vs)
	if len(vs.Items) != 1 || vs.Items[0].Version != 1 || vs.Next != "" {
		t.Fatalf("versions page 2: %+v", vs)
	}
	var v1 configVersionView
	c.must(200, "GET", base+"/versions/1", nil, &v1)
	if !sameJSON(v1.Document, want) {
		t.Fatalf("version 1: %s", v1.Document)
	}
	if r := c.do("GET", base+"/versions/9", nil); r.status != 404 {
		t.Fatalf("unknown version: %d", r.status)
	}
	if r := c.do("POST", base+"/rollback", map[string]any{"version": 1, "base_version": 1}); r.status != 409 {
		t.Fatalf("stale rollback: %d %s", r.status, r.body)
	}
	c.must(200, "POST", base+"/rollback", map[string]any{"version": 1, "base_version": 2}, &got)
	if got.Version != 3 || !sameJSON(got.Document, want) || len(got.Warnings) != 1 {
		t.Fatalf("rollback: %+v", got)
	}
	c.must(200, "GET", base+"/versions", nil, &vs)
	if vs.Items[0].Action != "rollback" || vs.Items[0].SourceVersion != 1 {
		t.Fatalf("rollback version: %+v", vs.Items[0])
	}

	// viewer reads, cannot write
	h.createUser("viewer@example.com", "viewer password")
	c.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	v := h.login("viewer@example.com", "viewer password")
	v.must(200, "GET", base, nil, nil)
	v.must(200, "GET", base+"/versions", nil, nil)
	if r := v.do("PUT", base, map[string]any{"document": map[string]any{}, "base_version": 3}); r.status != 403 {
		t.Fatalf("viewer put: %d", r.status)
	}
	if r := v.do("POST", base+"/rollback", map[string]any{"version": 1, "base_version": 3}); r.status != 403 {
		t.Fatalf("viewer rollback: %d", r.status)
	}
	if r := v.do("POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/config/rotate-token", nil); r.status != 403 {
		t.Fatalf("viewer rotate: %d", r.status)
	}
	// CSRF on writes
	c.noCSRF = true
	if r := c.do("PUT", base, map[string]any{"document": map[string]any{}, "base_version": 3}); r.status != 403 {
		t.Fatalf("no csrf: %d", r.status)
	}
	c.noCSRF = false

	// an environment of another project is 404 under this project
	var p2 struct {
		Env struct{ ID string } `json:"production_environment"`
	}
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &p2)
	if r := c.do("GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/environments/"+p2.Env.ID+"/config", nil); r.status != 404 {
		t.Fatalf("env of another project: %d", r.status)
	}

	// tokens: none before a deployment; one after; rotation keeps the old one 10 minutes
	var toks list[configTokenView]
	c.must(200, "GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/config/tokens", nil, &toks)
	if len(toks.Items) != 0 {
		t.Fatalf("tokens before a deployment: %+v", toks)
	}
	tok, err := svc.Token(context.Background(), w.orgA, w.prod)
	if err != nil || !configdoc.WellFormed(tok) {
		t.Fatalf("token %q %v", tok, err)
	}
	again, _ := svc.Token(context.Background(), w.orgA, w.prod)
	if again != tok {
		t.Fatal("token changed between deployments")
	}
	c.must(200, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/config/rotate-token", map[string]string{"environment_id": w.prod}, &toks)
	if len(toks.Items) != 1 || toks.Items[0].EnvironmentName != "production" || toks.Items[0].PreviousValidUntil.Before(time.Now().Add(9*time.Minute)) {
		t.Fatalf("rotate: %+v", toks)
	}
	if strings.Contains(string(c.do("GET", "/orgs/"+w.orgA+"/projects/"+w.project+"/config/tokens", nil).body), "bcfg_") {
		t.Fatal("a token value in the API")
	}
	rotated, _ := svc.Token(context.Background(), w.orgA, w.prod)
	if rotated == tok {
		t.Fatal("rotation kept the token")
	}

	// public /v1/config on the panel: the token selects the environment
	pub := httptest.NewServer(svc.PublicHandler())
	defer pub.Close()
	get := func(tok, path string, hdr map[string]string) *http.Response {
		req, _ := http.NewRequest("GET", pub.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	for _, tk := range []string{tok, rotated} { // the old token still works during the grace period
		res := get(tk, "/v1/config", nil)
		if res.StatusCode != 200 || res.Header.Get("ETag") != `"`+got.Digest+`"` || res.Header.Get("Berth-Config-Version") != "3" {
			t.Fatalf("public get: %d %v", res.StatusCode, res.Header)
		}
		res.Body.Close()
	}
	if res := get("bcfg_"+strings.Repeat("A", 43), "/v1/config", nil); res.StatusCode != 401 {
		t.Fatalf("unknown token: %d", res.StatusCode)
	}
	res := get(rotated, "/v1/config/feature", nil)
	var feat map[string]any
	_ = json.NewDecoder(res.Body).Decode(&feat)
	res.Body.Close()
	if res.StatusCode != 200 || feat["limit"] != float64(10) {
		t.Fatalf("key: %d %v", res.StatusCode, feat)
	}
	// long poll on the panel wakes on a write
	done := make(chan *http.Response, 1)
	go func() {
		done <- get(rotated, "/v1/config?wait=10", map[string]string{"If-None-Match": `"` + got.Digest + `"`})
	}()
	time.Sleep(100 * time.Millisecond)
	c.must(200, "PUT", base, map[string]any{"document": map[string]any{"z": 1}, "base_version": 3}, nil)
	select {
	case res := <-done:
		res.Body.Close()
		if res.StatusCode != 200 || res.Header.Get("Berth-Config-Version") != "4" {
			t.Fatalf("long poll: %d %v", res.StatusCode, res.Header)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("long poll not woken by a write")
	}
}

func sameJSON(a json.RawMessage, b string) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return string(xa) == string(ya)
}

func TestConfigAPIQuota(t *testing.T) {
	h, svc := configHarness(t)
	svc.MaxOrgBytes = 100
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/environments/"
	w.owner.must(200, "PUT", base+w.prod+"/config", map[string]any{"document": map[string]any{"a": strings.Repeat("x", 60)}, "base_version": 0}, nil)
	r := w.owner.do("PUT", base+w.preview+"/config", map[string]any{"document": map[string]any{"b": strings.Repeat("x", 60)}, "base_version": 0})
	var e errorBody
	_ = json.Unmarshal(r.body, &e)
	if r.status != 422 || e.Error.Code != "quota_exceeded" || e.Error.Field != "document" {
		t.Fatalf("quota: %d %s", r.status, r.body)
	}
}
