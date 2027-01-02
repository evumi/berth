package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	secretA = "sk_live_TOPSECRET_value_9f8e7d" // must never appear in any response
	secretB = "postgres://admin:hunter2-very-secret@db/app"
)

// world is org A's object graph as created through the API.
type world struct {
	owner                       *client
	orgA                        string
	project, prod, preview      string
	svc, svc2                   string
	variable, domain, dep, dep2 string
	member                      string
}

func setupWorld(t *testing.T, h *harness) *world {
	t.Helper()
	w := &world{}
	c := h.client()

	var st struct {
		NeedsSetup bool `json:"needs_setup"`
	}
	c.must(200, "GET", "/setup", nil, &st)
	if !st.NeedsSetup {
		t.Fatal("needs_setup false on empty db")
	}
	var setup struct {
		User core.User `json:"user"`
		Org  core.Org  `json:"org"`
	}
	c.must(201, "POST", "/setup", map[string]string{"email": "Owner@Example.com", "password": "correct horse battery", "name": "Owner", "org_name": "Acme Inc", "org_slug": "acmeinc"}, &setup)
	if setup.Org.Slug != "acmeinc" || setup.User.Email != "owner@example.com" || strings.Contains(string(c.do("GET", "/me", nil).body), "argon2") {
		t.Fatalf("setup %+v", setup)
	}
	w.orgA = setup.Org.ID
	w.owner = c

	var proj struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Shop"}, &proj)
	w.project, w.prod = proj.Project.ID, proj.Env.ID
	if proj.Env.Kind != core.EnvProduction || proj.Project.Slug != "shop" {
		t.Fatalf("project %+v", proj)
	}
	// A preview env (P1 creates these from PRs; here directly through the store).
	prev := &core.Environment{ProjectID: w.project, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1}
	if err := h.db.Org(w.orgA).CreateEnvironment(context.Background(), prev); err != nil {
		t.Fatal(err)
	}
	w.preview = prev.ID

	var svc core.Service
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{
		"name": "Web Frontend", "source": map[string]any{"type": "image", "image": "nginx:1.27", "repo_url": "ignored"},
		"port": 80, "public": true, "health": map[string]any{"path": "/healthz"},
	}, &svc)
	if svc.Slug != "web-frontend" || svc.Replicas != 1 || svc.Strategy != core.StrategyBlueGreen || svc.Source.RepoURL != "" || svc.OrgID != w.orgA {
		t.Fatalf("service defaults %+v", svc)
	}
	w.svc = svc.ID
	var svc2 core.Service
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/services", map[string]any{
		"name": "jobs", "source": map[string]any{"type": "git", "repo_url": "https://github.com/acme/jobs.git", "branch": "main"},
	}, &svc2)
	w.svc2 = svc2.ID

	var vars list[variableView]
	c.must(200, "PUT", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables", map[string]any{"items": []map[string]any{
		{"key": "STRIPE_KEY", "value": secretA},
		{"key": "DATABASE_URL", "value": secretB, "service_id": w.svc, "build_time": true},
	}}, &vars)
	w.variable = vars.Items[0].ID

	var dom core.Domain
	c.must(201, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/domains", map[string]string{"environment_id": w.prod, "hostname": "Shop.Example.COM"}, &dom)
	w.domain = dom.ID

	var dep core.Deployment
	c.must(201, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/deployments", map[string]string{"environment_id": w.prod}, &dep)
	w.dep = dep.ID
	// The orchestrator would record the built/pulled image; do it through the store.
	if err := h.db.Org(w.orgA).SetDeploymentImage(context.Background(), w.dep, "nginx:1.27", "", ""); err != nil {
		t.Fatal(err)
	}
	var dep2 core.Deployment
	c.must(201, "POST", "/orgs/"+w.orgA+"/services/"+w.svc2+"/deployments", map[string]string{"environment_id": w.prod}, &dep2)
	w.dep2 = dep2.ID

	m := h.createUser("member@example.com", "member password")
	c.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "member@example.com", "role": "member"}, nil)
	w.member = m.ID
	return w
}

func TestSetupAndLogin(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := h.client()

	r := c.do("POST", "/setup", map[string]string{"email": "x@example.com", "password": "xxxxxxxxxx", "name": "x", "org_name": "x"})
	if r.status != 409 {
		t.Fatalf("second setup: %d %s", r.status, r.body)
	}
	var st map[string]bool
	c.must(200, "GET", "/setup", nil, &st)
	if st["needs_setup"] {
		t.Fatal("needs_setup after setup")
	}

	if r := c.do("GET", "/me", nil); r.status != 401 || r.errCode() != "unauthorized" {
		t.Fatalf("me unauthenticated: %d %s", r.status, r.body)
	}
	if r := c.do("POST", "/auth/login", map[string]string{"email": "owner@example.com", "password": "wrong password"}); r.status != 401 {
		t.Fatalf("bad password: %d", r.status)
	}
	if r := c.do("POST", "/auth/login", map[string]string{"email": "nobody@example.com", "password": "wrong password"}); r.status != 401 {
		t.Fatalf("unknown user: %d", r.status)
	}
	c.must(200, "POST", "/auth/login", map[string]string{"email": "OWNER@example.com", "password": "correct horse battery"}, nil)
	var me struct {
		User          core.User `json:"user"`
		Orgs          []orgRole `json:"orgs"`
		PlatformAdmin bool      `json:"platform_admin"`
	}
	c.must(200, "GET", "/me", nil, &me)
	if len(me.Orgs) != 1 || me.Orgs[0].Role != core.RoleOwner || me.Orgs[0].Org.ID != w.orgA || !me.PlatformAdmin {
		t.Fatalf("me %+v", me)
	}

	// CSRF is enforced on state-changing requests.
	c.noCSRF = true
	if r := c.do("POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "x"}); r.status != 403 || r.errCode() != "forbidden" {
		t.Fatalf("no CSRF header: %d %s", r.status, r.body)
	}
	req, _ := http.NewRequest("POST", h.srv.URL+"/api/v1/orgs/"+w.orgA+"/projects", strings.NewReader(`{"name":"x"}`))
	req.Header.Set("X-Berth-CSRF", "forged")
	res, _ := c.hc.Do(req)
	if res.StatusCode != 403 {
		t.Fatalf("forged CSRF: %d", res.StatusCode)
	}
	res.Body.Close()
	c.noCSRF = false
	c.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "x"}, nil)

	// Logout invalidates the session server side.
	sessionCookies := c.hc.Jar.Cookies(mustURL(h.srv.URL))
	c.must(204, "POST", "/auth/logout", nil, nil)
	stale := h.client()
	stale.hc.Jar.SetCookies(mustURL(h.srv.URL), sessionCookies)
	if r := stale.do("GET", "/me", nil); r.status != 401 {
		t.Fatalf("session survived logout: %d", r.status)
	}

	// Rate limit: 10 attempts per minute per IP+email.
	rl := h.client()
	for range 10 {
		rl.do("POST", "/auth/login", map[string]string{"email": "victim@example.com", "password": "guess"})
	}
	if r := rl.do("POST", "/auth/login", map[string]string{"email": "victim@example.com", "password": "guess"}); r.status != 429 || r.errCode() != "rate_limited" {
		t.Fatalf("rate limit: %d %s", r.status, r.body)
	}
	rl.must(200, "POST", "/auth/login", map[string]string{"email": "owner@example.com", "password": "correct horse battery"}, nil)

	// JSON content type is required (cross-site forms cannot send it).
	req, _ = http.NewRequest("POST", h.srv.URL+"/api/v1/auth/login", strings.NewReader(`{"email":"owner@example.com","password":"correct horse battery"}`))
	req.Header.Set("Content-Type", "text/plain")
	res, _ = h.client().hc.Do(req)
	if res.StatusCode != 415 {
		t.Fatalf("text/plain login: %d", res.StatusCode)
	}
	res.Body.Close()

	// Body size limit.
	big := `{"name":"` + strings.Repeat("a", 2<<20) + `"}`
	if r := w.owner.do("POST", "/orgs", big); r.status != 413 {
		t.Fatalf("big body: %d", r.status)
	}
}

func TestServicesValidationAndQuota(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	img := map[string]any{"type": "image", "image": "nginx:1.27"}
	tests := []struct {
		name  string
		body  map[string]any
		field string
	}{
		{"no name", map[string]any{"source": img}, "name"},
		{"symbols only", map[string]any{"name": "***", "source": img}, "name"},
		{"bad port", map[string]any{"name": "a", "source": img, "port": 70000}, "port"},
		{"negative port", map[string]any{"name": "a", "source": img, "port": -1}, "port"},
		{"http repo", map[string]any{"name": "a", "source": map[string]any{"type": "git", "repo_url": "http://github.com/a/b"}}, "source.repo_url"},
		{"ssh repo", map[string]any{"name": "a", "source": map[string]any{"type": "git", "repo_url": "git@github.com:a/b.git"}}, "source.repo_url"},
		{"creds in repo", map[string]any{"name": "a", "source": map[string]any{"type": "git", "repo_url": "https://tok:x@github.com/a/b"}}, "source.repo_url"},
		{"branch option", map[string]any{"name": "a", "source": map[string]any{"type": "git", "repo_url": "https://github.com/a/b", "branch": "--upload-pack=x"}}, "source.branch"},
		{"subdir escape", map[string]any{"name": "a", "source": map[string]any{"type": "git", "repo_url": "https://github.com/a/b", "subdir": "../etc"}}, "source.subdir"},
		{"bad image", map[string]any{"name": "a", "source": map[string]any{"type": "image", "image": "Nginx Latest"}}, "source.image"},
		{"image flag", map[string]any{"name": "a", "source": map[string]any{"type": "image", "image": "--privileged"}}, "source.image"},
		{"compose p2", map[string]any{"name": "a", "source": map[string]any{"type": "compose"}}, "source.type"},
		{"host path volume", map[string]any{"name": "a", "source": img, "volumes": []map[string]string{{"name": "/var/run/docker.sock", "mount_path": "/data"}}}, "volumes"},
		{"system mount", map[string]any{"name": "a", "source": img, "volumes": []map[string]string{{"name": "data", "mount_path": "/proc/self"}}}, "volumes"},
		{"stateful replicas", map[string]any{"name": "a", "source": img, "stateful": true, "replicas": 2}, "replicas"},
		{"bad strategy", map[string]any{"name": "a", "source": img, "strategy": "yolo"}, "strategy"},
		{"canary pct", map[string]any{"name": "a", "source": img, "strategy": "canary", "canary_percent": 100}, "canary_percent"},
		{"health path", map[string]any{"name": "a", "source": img, "health": map[string]any{"path": "healthz"}}, "health.path"},
		{"memory", map[string]any{"name": "a", "source": img, "resources": map[string]any{"memory_mb": 1}}, "resources.memory_mb"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := c.do("POST", base, tc.body)
			var e errorBody
			json.Unmarshal(r.body, &e)
			if r.status != 422 || e.Error.Code != "invalid" || e.Error.Field != tc.field {
				t.Fatalf("got %d %s", r.status, r.body)
			}
		})
	}
	// Duplicate name -> 409.
	if r := c.do("POST", base, map[string]any{"name": "web frontend", "source": img}); r.status != 409 {
		t.Fatalf("dup: %d %s", r.status, r.body)
	}
	// Stateful forces recreate; check hints.
	var db core.Service
	c.must(201, "POST", base, map[string]any{"name": "db", "source": map[string]any{"type": "image", "image": "postgres:17"}, "port": 5432, "stateful": true,
		"volumes": []map[string]string{{"name": "pgdata", "mount_path": "/var/lib/postgresql/data"}}}, &db)
	if db.Strategy != core.StrategyRecreate {
		t.Fatal("stateful not recreate")
	}
	var hints list[Hint]
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+db.ID+"/check", nil, &hints)
	codes := map[string]bool{}
	for _, h := range hints.Items {
		codes[h.Code] = true
	}
	if !codes["stateful_recreate"] || !codes["no_health_path"] {
		t.Fatalf("hints %+v", hints)
	}

	// PATCH merges, keeps server-owned fields.
	var patched core.Service
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"replicas": 2, "id": "svc_evil", "org_id": "org_evil", "health": map[string]any{"timeout_seconds": 5}}, &patched)
	if patched.ID != w.svc || patched.OrgID != w.orgA || patched.Replicas != 2 || patched.Health.Path != "/healthz" || patched.Health.TimeoutSeconds != 5 {
		t.Fatalf("patch %+v", patched)
	}
	patched = core.Service{}
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"source": map[string]any{"type": "git", "repo_url": "https://github.com/acme/web"}}, &patched)
	if patched.Source.Image != "" || patched.Source.RepoURL == "" {
		t.Fatalf("type switch kept stale fields: %+v", patched.Source)
	}
	if r := c.do("PATCH", "/orgs/"+w.orgA+"/services/"+w.svc, map[string]any{"port": 0, "volumes": []map[string]string{{"name": "../x", "mount_path": "/x"}}}); r.status != 422 {
		t.Fatalf("patch validation: %d", r.status)
	}

	// Quotas: only a platform admin changes them; then they are enforced with 429.
	member := h.login("member@example.com", "member password")
	if r := member.do("PATCH", "/orgs/"+w.orgA, map[string]any{"max_services": 100}); r.status != 403 {
		t.Fatalf("member quota patch: %d", r.status)
	}
	c.must(200, "PATCH", "/orgs/"+w.orgA, map[string]any{"max_services": 3, "name": "Acme Two"}, nil)
	if r := c.do("POST", base, map[string]any{"name": "fourth", "source": img}); r.status != 429 || r.errCode() != "quota_exceeded" {
		t.Fatalf("quota: %d %s", r.status, r.body)
	}
	c.must(200, "PATCH", "/orgs/"+w.orgA, map[string]any{"max_services": 0, "max_memory_mb": 600}, nil)
	if r := c.do("POST", base, map[string]any{"name": "fourth", "source": img}); r.status != 429 {
		t.Fatalf("memory quota: %d %s", r.status, r.body)
	}

	// Listing shows per-environment status.
	var svcs list[serviceView]
	c.must(200, "GET", base, nil, &svcs)
	if len(svcs.Items) != 3 || len(svcs.Items[0].Environments) != 2 || svcs.Items[0].Environments[0].Status != core.DeployQueued {
		t.Fatalf("services %+v", svcs.Items)
	}

	// Delete stops instances first and refreshes routes.
	c.must(204, "DELETE", "/orgs/"+w.orgA+"/services/"+db.ID, nil, nil)
	if len(h.stopper.stopped) != 1 || h.stopper.stopped[0] != w.orgA+"/"+db.ID {
		t.Fatalf("stopper %v", h.stopper.stopped)
	}
	c.must(404, "GET", "/orgs/"+w.orgA+"/services/"+db.ID, nil, nil)
}

func TestVariablesWriteOnly(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	vpath := "/orgs/" + w.orgA + "/environments/" + w.prod + "/variables"

	var vars list[variableView]
	c.must(200, "GET", vpath, nil, &vars)
	if len(vars.Items) != 2 {
		t.Fatalf("vars %+v", vars)
	}
	for _, v := range vars.Items {
		switch v.Key {
		case "STRIPE_KEY":
			if v.Last4 != "8e7d" || v.ServiceID != "" {
				t.Fatalf("stripe %+v", v)
			}
			if v.Last4 != secretA[len(secretA)-2:] && v.Last4 != secretA[len(secretA)-4:] {
				t.Fatalf("last4 %q", v.Last4)
			}
		case "DATABASE_URL":
			if v.Last4 != "/app" || v.ServiceID != w.svc || !v.BuildTime {
				t.Fatalf("db url %+v", v)
			}
		}
	}

	// Errors never echo values, even when the request containing them is rejected.
	bad := []map[string]any{
		{"items": []map[string]any{{"key": "9lower", "value": secretA}}},
		{"items": []map[string]any{{"key": "berth_x", "value": secretA}}},
		{"items": []map[string]any{{"key": "BERTH_X", "value": secretA}}},
		{"items": []map[string]any{{"key": "A", "value": secretA}, {"key": "A", "value": secretA}}},
		{"items": []map[string]any{{"key": "A"}}},
		{"items": []map[string]any{{"key": "A", "value": strings.Repeat("x", 65<<10) + secretA}}},
		{"items": []map[string]any{{"key": "A", "value": secretA, "service_id": "svc_aaaaaaaaaaaaaaaaaaaa"}}},
	}
	for i, b := range bad {
		if r := c.do("PUT", vpath, b); r.status < 400 {
			t.Fatalf("bad %d accepted: %d", i, r.status)
		}
	}
	if r := c.do("PUT", vpath, `{"items":[{"key":"A","value":"`+secretA+`"`); r.status != 422 {
		t.Fatalf("malformed JSON: %d", r.status)
	}
	if r := c.do("PUT", vpath, `{"items":[{"key":"A","value":"`+strings.Repeat("y", 1<<20)+secretA+`"}]}`); r.status != 413 {
		t.Fatalf("too large: %d", r.status)
	}

	// Upsert keeps the id and changes last4.
	var up list[variableView]
	c.must(200, "PUT", vpath, map[string]any{"items": []map[string]any{{"key": "STRIPE_KEY", "value": secretA + "-rotated-ZZZZ"}}}, &up)
	if up.Items[0].ID != w.variable || up.Items[0].Last4 != "ZZZZ" {
		t.Fatalf("upsert %+v", up.Items[0])
	}

	// Copy production -> preview is server side.
	var cp struct {
		Items   []variableView `json:"items"`
		Missing []string       `json:"missing"`
	}
	c.must(200, "POST", "/orgs/"+w.orgA+"/environments/"+w.preview+"/variables/copy",
		map[string]any{"from_environment": w.prod, "keys": []string{"DATABASE_URL", "NOPE"}}, &cp)
	if len(cp.Items) != 1 || cp.Items[0].Key != "DATABASE_URL" || cp.Items[0].ServiceID != w.svc || len(cp.Missing) != 1 {
		t.Fatalf("copy %+v", cp)
	}
	// The copied value decrypts with the preview row's AAD (only secrets can check that).
	env, _, err := h.box.Resolve(context.Background(), h.db.Org(w.orgA), w.preview, w.svc)
	if err != nil || env["DATABASE_URL"] != secretB || len(env) != 1 {
		t.Fatalf("preview resolve: %v (%d keys)", err, len(env))
	}

	c.must(204, "DELETE", "/orgs/"+w.orgA+"/variables/"+w.variable, nil, nil)
	c.must(404, "DELETE", "/orgs/"+w.orgA+"/variables/"+w.variable, nil, nil)

	var auditLog list[core.AuditEntry]
	c.must(200, "GET", "/orgs/"+w.orgA+"/audit?limit=200", nil, &auditLog)
	actions := map[string]bool{}
	for _, e := range auditLog.Items {
		actions[e.Action] = true
	}
	for _, a := range []string{"variable.set", "variable.delete", "variable.copy", "service.create", "deployment.create", "domain.create", "member.add"} {
		if !actions[a] {
			t.Errorf("audit missing %s", a)
		}
	}

	for _, s := range []string{secretA, secretB, "hunter2"} {
		if h.rec.contains(s) {
			t.Fatalf("secret %q appeared in a response body", s)
		}
		if bytes.Contains(h.rawDB(), []byte(s)) {
			t.Fatalf("secret %q stored in plaintext", s)
		}
	}
}

func TestDeployments(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	o := "/orgs/" + w.orgA
	ctx := context.Background()

	// The first deployment of a public service created its generated domain.
	var doms list[core.Domain]
	c.must(200, "GET", o+"/services/"+w.svc+"/domains?environment="+w.prod, nil, &doms)
	var gen, custom bool
	for _, d := range doms.Items {
		gen = gen || (d.Generated && d.Hostname == "web-frontend-production.acmeinc.berth.test")
		custom = custom || d.Hostname == "shop.example.com"
	}
	if !gen || !custom || len(doms.Items) != 2 {
		t.Fatalf("domains %+v", doms.Items)
	}
	// Worker without public port gets none.
	c.must(200, "GET", o+"/services/"+w.svc2+"/domains", nil, &doms)
	if len(doms.Items) != 0 {
		t.Fatalf("worker domains %+v", doms.Items)
	}
	// Platform-domain names are reserved; the generated name for this pair is allowed (dup -> 409).
	if r := c.do("POST", o+"/services/"+w.svc+"/domains", map[string]string{"environment_id": w.prod, "hostname": "evil.acmeinc.berth.test"}); r.status != 422 {
		t.Fatalf("platform domain: %d", r.status)
	}
	if r := c.do("POST", o+"/services/"+w.svc+"/domains", map[string]string{"environment_id": w.prod, "hostname": "web-frontend-production.acmeinc.berth.test"}); r.status != 409 {
		t.Fatalf("generated dup: %d %s", r.status, r.body)
	}
	for _, hn := range []string{"localhost", "1.2.3.4", "*.example.com", "a..b.com", "-a.example.com"} {
		if r := c.do("POST", o+"/services/"+w.svc+"/domains", map[string]string{"environment_id": w.prod, "hostname": hn}); r.status != 422 {
			t.Fatalf("hostname %q: %d", hn, r.status)
		}
	}

	kicks := h.deploys.kickCount()
	var d2 core.Deployment
	c.must(201, "POST", o+"/services/"+w.svc+"/deployments", map[string]string{"environment_id": w.prod}, &d2)
	if h.deploys.kickCount() != kicks+1 || d2.Status != core.DeployQueued || d2.CreatedBy == "" {
		t.Fatalf("kick/queued %+v", d2)
	}
	// The newer deployment superseded the older queued one.
	var got struct {
		Deployment core.Deployment    `json:"deployment"`
		Events     []core.DeployEvent `json:"events"`
		Instances  []core.Instance    `json:"instances"`
	}
	c.must(200, "GET", o+"/deployments/"+w.dep, nil, &got)
	if got.Deployment.Status != core.DeployCancelled || len(got.Events) != 2 || got.Instances == nil {
		t.Fatalf("superseded %+v", got)
	}
	if r := c.do("POST", o+"/services/"+w.svc2+"/deployments", map[string]string{"environment_id": w.prod, "ref": "main; rm -rf"}); r.status != 422 {
		t.Fatalf("bad ref: %d", r.status)
	}
	if r := c.do("POST", o+"/services/"+w.svc+"/deployments", map[string]string{"environment_id": "env_aaaaaaaaaaaaaaaaaaaa"}); r.status != 404 {
		t.Fatalf("unknown env: %d", r.status)
	}

	// Rollback needs an image.
	if r := c.do("POST", o+"/deployments/"+w.dep2+"/rollback", nil); r.status != 422 {
		t.Fatalf("rollback without image: %d %s", r.status, r.body)
	}
	var rb core.Deployment
	c.must(201, "POST", o+"/deployments/"+w.dep+"/rollback", nil, &rb)
	if rb.RollbackOf != w.dep || rb.Image != "nginx:1.27" || rb.Trigger != "rollback" || rb.Status != core.DeployQueued {
		t.Fatalf("rollback %+v", rb)
	}

	// Cancel: CAS from queued/building/starting only.
	os := h.db.Org(w.orgA)
	if err := os.UpdateDeploymentStatus(ctx, rb.ID, core.DeployQueued, core.DeployBuilding, "", h.s.now()); err != nil {
		t.Fatal(err)
	}
	var cancelled core.Deployment
	c.must(200, "POST", o+"/deployments/"+rb.ID+"/cancel", nil, &cancelled)
	if cancelled.Status != core.DeployCancelled {
		t.Fatalf("cancel %+v", cancelled)
	}
	if r := c.do("POST", o+"/deployments/"+rb.ID+"/cancel", nil); r.status != 409 {
		t.Fatalf("double cancel: %d", r.status)
	}
	if err := os.UpdateDeploymentStatus(ctx, w.dep2, core.DeployQueued, core.DeploySwitching, "", h.s.now()); err != nil {
		t.Fatal(err)
	}
	if r := c.do("POST", o+"/deployments/"+w.dep2+"/cancel", nil); r.status != 409 {
		t.Fatalf("cancel while switching: %d", r.status)
	}

	var ds list[core.Deployment]
	c.must(200, "GET", o+"/services/"+w.svc+"/deployments?environment="+w.prod+"&limit=2", nil, &ds)
	if len(ds.Items) != 2 || ds.Items[0].ID != rb.ID {
		t.Fatalf("list newest first %+v", ds.Items)
	}
	if r := c.do("GET", o+"/services/"+w.svc+"/deployments?limit=0", nil); r.status != 422 {
		t.Fatalf("bad limit: %d", r.status)
	}

	if err := os.AppendBuildLog(ctx, w.dep, []byte("step 1/3\n")); err != nil {
		t.Fatal(err)
	}
	r := c.must(200, "GET", o+"/deployments/"+w.dep+"/build-log", nil, nil)
	if string(r.body) != "step 1/3\n" || !strings.HasPrefix(r.header.Get("Content-Type"), "text/plain") {
		t.Fatalf("build log %q %v", r.body, r.header)
	}
}

func TestDeploymentStream(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	res, ev := c.sse("/orgs/" + w.orgA + "/deployments/" + w.dep2 + "/stream")
	defer res.Body.Close()
	if res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("content type %q", res.Header.Get("Content-Type"))
	}
	if e := next(t, ev, true); e[0] != "status" || !strings.Contains(e[1], "queued") {
		t.Fatalf("first event %v", e)
	}
	// Heartbeat comments arrive while idle.
	if e := next(t, ev, false); e[0] != "comment" {
		t.Fatalf("heartbeat %v", e)
	}
	ch := h.deploys.sub(t, w.orgA, w.dep2)
	ch <- core.DeployUpdate{Status: core.DeployBuilding}
	ch <- core.DeployUpdate{BuildLog: []byte("line 1\nline 2\n")}
	ch <- core.DeployUpdate{Event: &core.DeployEvent{DeploymentID: w.dep2, Message: "pulled"}}
	ch <- core.DeployUpdate{Status: core.DeployFailed}
	want := []string{"status", "build_log", "event", "status"}
	for i, wnt := range want {
		e := next(t, ev, true)
		if e[0] != wnt {
			t.Fatalf("event %d = %v, want %s", i, e, wnt)
		}
		if wnt == "build_log" && !strings.Contains(e[1], `line 1\nline 2\n`) {
			t.Fatalf("build log data %q", e[1])
		}
	}
	if e := next(t, ev, true); e[0] != "closed" {
		t.Fatalf("stream not closed after terminal status: %v", e)
	}

	// A terminal deployment answers once and closes even without a notifier.
	h2 := newHarness(t)
	w2 := setupWorld(t, h2)
	h2.s.d.Deploys = nil // after setup: creating deployments needs the orchestrator
	h2.db.Org(w2.orgA).UpdateDeploymentStatus(context.Background(), w2.dep, core.DeployQueued, core.DeployFailed, "x", h2.s.now())
	res2, ev2 := w2.owner.sse("/orgs/" + w2.orgA + "/deployments/" + w2.dep + "/stream")
	defer res2.Body.Close()
	if e := next(t, ev2, true); e[0] != "status" || !strings.Contains(e[1], "failed") {
		t.Fatalf("terminal %v", e)
	}
	if e := next(t, ev2, true); e[0] != "closed" {
		t.Fatalf("terminal stream open: %v", e)
	}
	if r := w2.owner.do("GET", "/orgs/"+w2.orgA+"/deployments/"+w2.dep2+"/stream", nil); r.status != 503 || r.errCode() != "unavailable" {
		t.Fatalf("no notifier: %d %s", r.status, r.body)
	}
}

func TestLogsAndMetrics(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	res, ev := c.sse("/orgs/" + w.orgA + "/services/" + w.svc + "/logs?tail=50&follow=0")
	defer res.Body.Close()
	e := next(t, ev, true)
	if e[0] != "log" || !strings.Contains(e[1], "hello from "+w.svc) {
		t.Fatalf("log %v", e)
	}
	next(t, ev, true)
	if e := next(t, ev, true); e[0] != "closed" {
		t.Fatalf("not closed %v", e)
	}
	h.logs.mu.Lock()
	if h.logs.last.Tail != 50 || h.logs.last.Follow {
		t.Fatalf("opts %+v", h.logs.last)
	}
	h.logs.mu.Unlock()
	if r := c.do("GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/logs?instance=ins_nope", nil); r.status != 404 {
		t.Fatalf("unknown instance: %d", r.status)
	}

	// Follow stream ends when the client goes away (fake closes on ctx done).
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", h.srv.URL+"/api/v1/orgs/"+w.orgA+"/services/"+w.svc+"/logs", nil)
	fres, err := (&http.Client{Jar: c.hc.Jar}).Do(req)
	if err != nil || fres.StatusCode != 200 {
		t.Fatalf("follow: %v", err)
	}
	cancel()
	fres.Body.Close()

	os := h.db.Org(w.orgA)
	in := &core.Instance{DeploymentID: w.dep, State: core.InstanceHealthy}
	if err := os.CreateInstance(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	h.db.System().PutMetrics(context.Background(), []store.MetricPoint{{OrgID: w.orgA, InstanceID: in.ID, At: h.s.now().Add(-10 * 60e9), CPUMilli: 7}})
	var m list[instanceMetrics]
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/metrics", nil, &m)
	if len(m.Items) != 1 || len(m.Items[0].Points) != 1 || m.Items[0].Points[0].CPUMilli != 7 {
		t.Fatalf("metrics %+v", m)
	}

	h2 := newHarness(t, func(d *Deps) { d.Logs = nil })
	w2 := setupWorld(t, h2)
	if r := w2.owner.do("GET", "/orgs/"+w2.orgA+"/services/"+w2.svc+"/logs", nil); r.status != 503 {
		t.Fatalf("no log source: %d", r.status)
	}
}

func TestNodesAndStubs(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	var ns list[core.Node]
	c.must(200, "GET", "/nodes", nil, &ns)
	if r := c.do("POST", "/nodes/join-tokens", map[string]bool{"ingress": true}); r.status != 503 {
		t.Fatalf("join token without NodeAdmin: %d", r.status)
	}
	if r := c.do("DELETE", "/nodes/nod_aaaaaaaaaaaaaaaaaaaa", nil); r.status != 404 {
		t.Fatalf("delete unknown node: %d", r.status)
	}
	member := h.login("member@example.com", "member password")
	if r := member.do("GET", "/nodes", nil); r.status != 403 {
		t.Fatalf("non-admin nodes: %d", r.status)
	}
	// A second org's owner is not a platform admin either.
	var org2 core.Org
	member.must(201, "POST", "/orgs", map[string]string{"name": "Acme Inc"}, &org2)
	if len(org2.Slug) != 6 || !ids.OrgSlug(org2.Slug) {
		t.Fatalf("slug clash not resolved: %q", org2.Slug)
	}
	if r := member.do("GET", "/nodes", nil); r.status != 403 {
		t.Fatalf("second org owner is admin: %d", r.status)
	}

	// GitHub and preview routes (P1) and the P2 routes are implemented; github_test.go and
	// p2_test.go cover them.
	if r := c.do("GET", "/nope", nil); r.status != 404 || r.errCode() != "not_found" {
		t.Fatalf("unknown route: %d %s", r.status, r.body)
	}
}

func TestMembers(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	c := w.owner
	o := "/orgs/" + w.orgA
	var ms list[memberView]
	c.must(200, "GET", o+"/members", nil, &ms)
	if len(ms.Items) != 2 || strings.Contains(string(c.do("GET", o+"/members", nil).body), "argon2") {
		t.Fatalf("members %+v", ms)
	}
	if r := c.do("POST", o+"/members", map[string]string{"email": "ghost@example.com", "role": "member"}); r.status != 404 {
		t.Fatalf("unknown user: %d", r.status)
	}
	if r := c.do("POST", o+"/members", map[string]string{"email": "member@example.com", "role": "member"}); r.status != 409 {
		t.Fatalf("dup member: %d", r.status)
	}
	if r := c.do("POST", o+"/members", map[string]string{"email": "member@example.com", "role": "admin"}); r.status != 422 {
		t.Fatalf("bad role: %d", r.status)
	}
	// Owner is the last owner.
	var me struct {
		User core.User `json:"user"`
	}
	c.must(200, "GET", "/me", nil, &me)
	if r := c.do("PATCH", o+"/members/"+me.User.ID, map[string]string{"role": "member"}); r.status != 409 {
		t.Fatalf("demote last owner: %d", r.status)
	}
	if r := c.do("DELETE", o+"/members/"+me.User.ID, nil); r.status != 409 {
		t.Fatalf("remove last owner: %d", r.status)
	}
	c.must(200, "PATCH", o+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	viewer := h.login("member@example.com", "member password")
	if r := viewer.do("POST", o+"/projects", map[string]string{"name": "v"}); r.status != 403 {
		t.Fatalf("viewer write: %d", r.status)
	}
	c.must(204, "DELETE", o+"/members/"+w.member, nil, nil)
	if r := viewer.do("GET", o, nil); r.status != 404 {
		t.Fatalf("removed member still sees org: %d", r.status)
	}
}

// routeTable lists every API route as (method, pattern) by walking the router, so new routes
// are covered by the cross-org and viewer tests automatically.
func routeTable(t *testing.T, s *server) [][2]string {
	t.Helper()
	var out [][2]string
	err := chi.Walk(s.routes().(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.ReplaceAll(route, "/*", "")
		if len(route) > 1 {
			route = strings.TrimSuffix(route, "/")
		}
		out = append(out, [2]string{method, route})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func fill(route string, ids map[string]string) string {
	for k, v := range ids {
		route = strings.ReplaceAll(route, "{"+k+"}", v)
	}
	return strings.TrimPrefix(route, "/api/v1")
}

func TestCrossOrgAccess(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)

	// User B owns org B with its own objects.
	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	var projB struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects", map[string]string{"name": "B"}, &projB)
	var svcB core.Service
	b.must(201, "POST", "/orgs/"+orgB.ID+"/projects/"+projB.Project.ID+"/services",
		map[string]any{"name": "b", "source": map[string]any{"type": "image", "image": "nginx"}}, &svcB)

	insA := &core.Instance{DeploymentID: w.dep, NodeID: "nod_a", ContainerID: "ctr_a", State: core.InstanceHealthy}
	if err := h.db.Org(w.orgA).CreateInstance(context.Background(), insA); err != nil {
		t.Fatal(err)
	}
	sbxA := &core.Sandbox{
		Name: "sbx-a", Template: "python", Image: "python:3.12-slim", NodeID: "nod_a", ContainerID: "ctr_sbx_a",
		Status: core.SandboxRunning, CPUMilli: 1000, MemoryMB: 512, DiskMB: 2048, PidsLimit: 128,
		NetworkMode: core.SandboxNetworkInternet, RuntimeMode: core.SandboxRuntimeRunsc, RootfsMode: core.SandboxRootfsReadonly,
		IdleTimeoutSeconds: 900,
	}
	if err := h.db.Org(w.orgA).CreateSandbox(context.Background(), sbxA); err != nil {
		t.Fatal(err)
	}
	snapA := &core.SandboxSnapshot{
		SandboxID: sbxA.ID, Name: "snap-a", Template: "python", Image: "python:3.12-slim",
		StorageKey: "berth/sandboxes/a/snap.tar.gz.enc", SHA256: "abc", SizeBytes: 10,
	}
	if err := h.db.Org(w.orgA).CreateSandboxSnapshot(context.Background(), snapA); err != nil {
		t.Fatal(err)
	}
	profA := &core.RunnerProfile{
		Name: "runner-a", MatchLabels: []string{"berth-a"}, ExecutionMode: core.RunnerModeSandbox,
		CPUMilli: 1000, MemoryMB: 1024, TimeoutMinutes: 30, Enabled: true,
	}
	if err := h.db.Org(w.orgA).CreateRunnerProfile(context.Background(), profA); err != nil {
		t.Fatal(err)
	}
	jobA := &core.RunnerJob{
		ProfileID: profA.ID, GitHubRepoFullName: "acme/app", GitHubJobID: 4242, GitHubRunID: 1001,
		ExecutionMode: core.RunnerModeSandbox, Status: core.RunnerJobQueued, Labels: []string{"berth-a"},
	}
	if err := h.db.Org(w.orgA).CreateRunnerJob(context.Background(), jobA); err != nil {
		t.Fatal(err)
	}
	idsA := map[string]string{
		"instance": insA.ID, "project": w.project, "env": w.prod, "service": w.svc, "variable": w.variable, "domain": w.domain,
		"deployment": w.dep, "user": w.member, "template": "postgres", "node": "nod_aaaaaaaaaaaaaaaaaaaa",
		"destination": "otd_aaaaaaaaaaaaaaaaaaaa", "trace": "0123456789abcdef0123456789abcdef",
		"sandbox": sbxA.ID, "snapshot": snapA.ID, "port": "3000", "source": w.svc, "target": w.svc2, "redirect": "red_aaaaaaaaaaaaaaaaaaaa",
		"profile": profA.ID, "job": jobA.ID,
	}
	// One body that would be valid for any write if the ids were B's, so a 404 can only come
	// from the id lookup, never from validation.
	body := map[string]any{
		"name": "x", "role": "viewer", "email": "b@example.com", "environment_id": w.prod, "hostname": "cross.example.com", "service_id": w.svc,
		"source_service_id": w.svc, "target_service_id": w.svc2,
		"items": []map[string]any{{"key": "K", "value": "v", "service_id": w.svc}}, "from_environment": w.prod, "keys": []string{"K"},
		"source": map[string]any{"type": "image", "image": "nginx"},
		"cmd": "echo hi", "path": "/home/user/x.txt", "content": "x", "idle_timeout_seconds": 600, "container_port": 3000,
		"source_path": "/old-cross", "target_url": "/new-cross", "status_code": 301,
	}

	routes := routeTable(t, h.s)
	if len(routes) < 50 {
		t.Fatalf("route walk found only %d routes", len(routes))
	}
	tested := 0
	for _, rt := range routes {
		method, route := rt[0], rt[1]
		// Signed webhook endpoints carry an org ID but do not use session roles.
		if !strings.HasPrefix(route, apiPrefix+"/orgs/{org}") {
			continue
		}
		t.Run(method+" "+route, func(t *testing.T) {
			// 1. B addressing org A directly: not a member -> 404.
			idsA["org"] = w.orgA
			if r := b.do(method, fill(route, idsA), body); r.status != 404 || r.errCode() != "not_found" {
				t.Fatalf("B on org A: %d %s", r.status, r.body)
			}
			// 2. B in its own org with A's object ids -> 404 for every route that takes one.
			if strings.Count(route, "{") < 2 || strings.Contains(route, "{template}") && !strings.Contains(route, "{project}") {
				return
			}
			idsA["org"] = orgB.ID
			if r := b.do(method, fill(route, idsA), body); r.status != 404 || r.errCode() != "not_found" {
				t.Fatalf("B with A's ids: %d %s", r.status, r.body)
			}
		})
		tested++
	}
	if tested < 40 {
		t.Fatalf("only %d org routes tested", tested)
	}

	// Nothing of A changed.
	var dep struct {
		Deployment core.Deployment `json:"deployment"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/deployments/"+w.dep, nil, &dep)
	if dep.Deployment.Status != core.DeployQueued {
		t.Fatalf("A's deployment changed: %+v", dep.Deployment)
	}
	for _, p := range []string{"/projects/" + w.project, "/services/" + w.svc} {
		w.owner.must(200, "GET", "/orgs/"+w.orgA+p, nil, nil)
	}
	var vars list[variableView]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables", nil, &vars)
	if len(vars.Items) != 2 {
		t.Fatalf("A's variables changed: %+v", vars.Items)
	}
	var doms list[core.Domain]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"/domains", nil, &doms)
	if len(doms.Items) != 2 {
		t.Fatalf("A's domains changed: %+v", doms.Items)
	}
	var ms list[memberView]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/members", nil, &ms)
	if len(ms.Items) != 2 {
		t.Fatal("A's members changed")
	}
	// B's own lists hold nothing of A.
	var bp list[core.Project]
	b.must(200, "GET", "/orgs/"+orgB.ID+"/projects", nil, &bp)
	if len(bp.Items) != 1 || bp.Items[0].ID != projB.Project.ID {
		t.Fatalf("B projects %+v", bp.Items)
	}
	if h.rec.contains(secretA) || h.rec.contains(secretB) {
		t.Fatal("secret leaked")
	}
}

func TestViewerCannotWrite(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	viewer := h.login("member@example.com", "member password")
	ids := map[string]string{
		"org": w.orgA, "project": w.project, "env": w.prod, "service": w.svc, "variable": w.variable, "domain": w.domain,
		"deployment": w.dep, "user": w.member, "template": "postgres", "source": w.svc, "target": w.svc2,
	}
	ownerOnlyReads := map[string]bool{"/api/v1/orgs/{org}/audit": true, "/api/v1/orgs/{org}/registry-credentials": true, "/api/v1/orgs/{org}/registry-credentials/{credential}": true, "/api/v1/orgs/{org}/services/{service}/build/integration": true, "/api/v1/orgs/{org}/services/{service}/build/workflow": true}
	n := 0
	for _, rt := range routeTable(t, h.s) {
		method, route := rt[0], rt[1]
		// Signed webhook endpoints carry an org ID but do not use session roles.
		if !strings.HasPrefix(route, apiPrefix+"/orgs/{org}") {
			continue
		}
		if method == "GET" && !ownerOnlyReads[route] {
			continue
		}
		// Viewers run read-only analytics reports, DuckDB telemetry queries, feature flag evaluations and firewall previews by design.
		if strings.HasSuffix(route, "/analytics/reports") || strings.HasSuffix(route, "/analytics/reports/*") || strings.HasSuffix(route, "/telemetry/query") || strings.HasSuffix(route, "/flags/evaluate") || strings.HasSuffix(route, "/waf/api-routes/preview") {
			continue
		}
		n++
		r := viewer.do(method, fill(route, ids), "{}")
		if r.status != 403 || r.errCode() != "forbidden" {
			t.Errorf("viewer %s %s: %d %s", method, route, r.status, r.body)
		}
	}
	if n < 20 {
		t.Fatalf("only %d write routes", n)
	}
	// Reads work.
	for _, p := range []string{"", "/projects", "/projects/" + w.project + "/services", "/services/" + w.svc, "/environments/" + w.prod + "/variables"} {
		viewer.must(200, "GET", "/orgs/"+w.orgA+p, nil, nil)
	}
}
