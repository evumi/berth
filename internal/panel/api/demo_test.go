package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/demo"
	"github.com/evumi/berth/internal/panel/sandboxes"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

type demoSandboxStub struct {
	SandboxesManager
	items map[string]*core.Sandbox
}

func (f *demoSandboxStub) Get(_ context.Context, _, id string) (*core.Sandbox, error) {
	if s, ok := f.items[id]; ok {
		cp := *s
		return &cp, nil
	}
	return nil, core.ErrNotFound
}

func (f *demoSandboxStub) Create(_ context.Context, orgID, _ string, in sandboxes.CreateInput) (*core.Sandbox, error) {
	return &core.Sandbox{
		ID:                 "sbx_created",
		OrgID:              orgID,
		ProjectID:          in.ProjectID,
		MemoryMB:           in.MemoryMB,
		CPUMilli:           in.CPUMilli,
		DiskMB:             in.DiskMB,
		PidsLimit:          in.PidsLimit,
		IdleTimeoutSeconds: in.IdleTimeoutSeconds,
		StorageMode:        in.StorageMode,
		LifecycleMode:      in.LifecycleMode,
		IdleAction:         in.IdleAction,
		RuntimeMode:        in.RuntimeMode,
	}, nil
}

func (f *demoSandboxStub) Fork(_ context.Context, orgID, _, _ string, in sandboxes.ForkInput) (*core.Sandbox, error) {
	return &core.Sandbox{
		ID:                 "sbx_forked",
		OrgID:              orgID,
		ProjectID:          in.ProjectID,
		MemoryMB:           in.MemoryMB,
		CPUMilli:           in.CPUMilli,
		DiskMB:             in.DiskMB,
		IdleTimeoutSeconds: in.IdleTimeoutSeconds,
		StorageMode:        in.StorageMode,
		LifecycleMode:      in.LifecycleMode,
		IdleAction:         in.IdleAction,
	}, nil
}

type demoStorageStub struct {
	ObjectStorage
}

type recClient struct {
	handler http.Handler
	cookies map[string]*http.Cookie
	remote  string
}

func newRecClient(h http.Handler, remote string) *recClient {
	return &recClient{handler: h, cookies: map[string]*http.Cookie{}, remote: remote}
}

func (c *recClient) do(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "http://panel.test/api/v1"+path, &buf)
	req.RemoteAddr = c.remote
	if body != nil || method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, ck := range c.cookies {
		req.AddCookie(ck)
	}
	if ck := c.cookies[auth.CSRFCookie]; ck != nil && method != http.MethodGet && method != http.MethodHead {
		req.Header.Set(auth.CSRFHeader, ck.Value)
	}
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	for _, ck := range rec.Result().Cookies() {
		if ck.MaxAge < 0 {
			delete(c.cookies, ck.Name)
		} else {
			c.cookies[ck.Name] = ck
		}
	}
	return rec
}

func TestDemoModeEndToEndAndGuardrails(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	box, err := secrets.New(key, db.System())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	demoMgr := demo.New(demo.Config{
		Enabled:    true,
		DefaultTTL: 4 * time.Hour,
		Store:      db,
		Keys:       box,
		Now:        func() time.Time { return now },
	})
	sbxStub := &demoSandboxStub{items: map[string]*core.Sandbox{}}
	h := New(Deps{
		Store:         db,
		Secrets:       box,
		Deploys:       &fakeDeploys{},
		Routes:        &fakeRoutes{},
		Certs:         &fakeRoutes{},
		Stopper:       &fakeStopper{},
		Sandboxes:     sbxStub,
		ObjectStorage: &demoStorageStub{},
		BaseDomain:    "demo.berth.test",
		PublicIP:      "203.0.113.10",
		Demo:          demoMgr,
		Clock:         func() time.Time { return now },
	})

	admin := newRecClient(h, "198.51.100.1:12345")
	visitor := newRecClient(h, "198.51.100.2:12345")

	// 1. Initial setup creates First Org and platform admin.
	rec := admin.do(t, http.MethodPost, "/setup", map[string]string{
		"email":    "admin@berth.test",
		"password": "admin-password-123",
		"name":     "Admin",
		"org_name": "Admin Org",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("setup = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Public auth methods expose demo_mode; registration is forced off.
	rec = visitor.do(t, http.MethodGet, "/auth/methods", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("methods = %d %s", rec.Code, rec.Body.String())
	}
	var methods struct {
		DemoMode       bool `json:"demo_mode"`
		DemoTTLSeconds int  `json:"demo_ttl_seconds"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &methods)
	if !methods.DemoMode || methods.DemoTTLSeconds != 14400 {
		t.Fatalf("unexpected methods: %+v", methods)
	}
	rec = visitor.do(t, http.MethodGet, "/auth/registration", nil)
	var regStatus struct {
		AllowRegistration bool `json:"allow_registration"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &regStatus)
	if regStatus.AllowRegistration {
		t.Fatal("registration must be disabled in demo mode")
	}
	rec = visitor.do(t, http.MethodPost, "/auth/register", map[string]string{
		"email": "u@example.com", "password": "password1234", "name": "U", "org_name": "U Org",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("register = %d, want 403", rec.Code)
	}

	// 3. One-click demo login skips argon2id and returns Demo Org + short 6h session.
	rec = visitor.do(t, http.MethodPost, "/auth/demo-login", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("demo-login = %d %s", rec.Code, rec.Body.String())
	}
	var loginOut struct {
		DemoOrgID      string `json:"demo_org_id"`
		DemoTTLSeconds int    `json:"demo_ttl_seconds"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &loginOut)
	if loginOut.DemoOrgID == "" || loginOut.DemoTTLSeconds != 14400 {
		t.Fatalf("unexpected demo-login output: %+v", loginOut)
	}
	sessCookie := visitor.cookies[auth.SessionCookie]
	if sessCookie == nil || sessCookie.Expires.Sub(now) != auth.DemoSessionTTL {
		t.Fatalf("demo session cookie expiry = %v, want %v from now", sessCookie, auth.DemoSessionTTL)
	}

	// 4. Platform admin creates a showcase project in Demo Org and marks it demo_protected.
	rec = admin.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/projects", map[string]string{"name": "Official Showcase"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create showcase = %d %s", rec.Code, rec.Body.String())
	}
	var showcaseResp struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &showcaseResp)
	showcaseID := showcaseResp.Project.ID

	rec = admin.do(t, http.MethodPatch, "/orgs/"+loginOut.DemoOrgID+"/projects/"+showcaseID, map[string]any{"demo_protected": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("protect showcase = %d %s", rec.Code, rec.Body.String())
	}
	var patchedShowcase core.Project
	_ = json.Unmarshal(rec.Body.Bytes(), &patchedShowcase)
	if !patchedShowcase.DemoProtected {
		t.Fatal("expected demo_protected=true on patched showcase")
	}

	// Add a service + secret variable inside the protected showcase project.
	rec = admin.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/projects/"+showcaseID+"/services", map[string]any{
		"name": "Showcase Web", "kind": "http", "port": 80, "public": true,
		"source": map[string]any{"type": "image", "image": "nginx:alpine"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create showcase service = %d %s", rec.Code, rec.Body.String())
	}
	var showcaseSvc core.Service
	_ = json.Unmarshal(rec.Body.Bytes(), &showcaseSvc)
	rec = admin.do(t, http.MethodPut, "/orgs/"+loginOut.DemoOrgID+"/environments/"+showcaseResp.Env.ID+"/variables", map[string]any{
		"items": []map[string]any{{"key": "API_SECRET", "value": "top-secret-showcase-token"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("put showcase variable = %d %s", rec.Code, rec.Body.String())
	}
	vars, err := db.Org(loginOut.DemoOrgID).Variables(context.Background(), showcaseResp.Env.ID)
	if err != nil || len(vars) != 1 {
		t.Fatalf("vars = %d, err = %v", len(vars), err)
	}

	// 5. Visitor /me shows demo metadata and viewer role on the protected showcase project.
	rec = visitor.do(t, http.MethodGet, "/me", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/me = %d %s", rec.Code, rec.Body.String())
	}
	var meOut struct {
		PlatformAdmin  bool `json:"platform_admin"`
		DemoMode       bool `json:"demo_mode"`
		DemoUser       bool `json:"demo_user"`
		DemoTTLSeconds int  `json:"demo_ttl_seconds"`
		Orgs           []struct {
			Org          core.Org             `json:"org"`
			Role         core.Role            `json:"role"`
			ProjectRoles map[string]core.Role `json:"project_roles"`
		} `json:"orgs"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &meOut)
	if meOut.PlatformAdmin || !meOut.DemoMode || !meOut.DemoUser || len(meOut.Orgs) != 1 || meOut.Orgs[0].Role != core.RoleEng {
		t.Fatalf("unexpected demo /me: %+v", meOut)
	}
	if meOut.Orgs[0].ProjectRoles[showcaseID] != core.RoleViewer {
		t.Fatalf("expected viewer role on protected showcase, got %+v", meOut.Orgs[0].ProjectRoles)
	}

	// 6. Visitor can read showcase, but cannot edit, delete, deploy, or reveal its secrets.
	if r := visitor.do(t, http.MethodGet, "/orgs/"+loginOut.DemoOrgID+"/projects/"+showcaseID+"/services", nil); r.Code != http.StatusOK {
		t.Fatalf("read showcase services = %d", r.Code)
	}
	if r := visitor.do(t, http.MethodPatch, "/orgs/"+loginOut.DemoOrgID+"/projects/"+showcaseID, map[string]any{"name": "Hacked"}); r.Code != http.StatusForbidden {
		t.Fatalf("patch showcase = %d, want 403", r.Code)
	}
	if r := visitor.do(t, http.MethodDelete, "/orgs/"+loginOut.DemoOrgID+"/projects/"+showcaseID, nil); r.Code != http.StatusForbidden {
		t.Fatalf("delete showcase = %d, want 403", r.Code)
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/services/"+showcaseSvc.ID+"/deployments", map[string]any{}); r.Code != http.StatusForbidden {
		t.Fatalf("deploy showcase = %d, want 403", r.Code)
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/environments/"+showcaseResp.Env.ID+"/variables/"+vars[0].ID+"/reveal", map[string]any{}); r.Code != http.StatusForbidden {
		t.Fatalf("reveal showcase secret = %d, want 403", r.Code)
	}

	// 7. Visitor can create a temporary project and deploy any public Docker image within caps.
	rec = visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/projects", map[string]string{"name": "Visitor Playground"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("visitor create project = %d %s", rec.Code, rec.Body.String())
	}
	var tempResp struct {
		Project core.Project `json:"project"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &tempResp)
	tempID := tempResp.Project.ID

	// Visitor cannot mark their own project demo_protected.
	if r := visitor.do(t, http.MethodPatch, "/orgs/"+loginOut.DemoOrgID+"/projects/"+tempID, map[string]any{"demo_protected": true}); r.Code != http.StatusForbidden {
		t.Fatalf("visitor toggle demo_protected = %d, want 403", r.Code)
	}

	// Arbitrary public Docker image succeeds within caps.
	rec = visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/projects/"+tempID+"/services", map[string]any{
		"name": "Custom Image App", "kind": "http", "port": 8080, "public": true,
		"source": map[string]any{"type": "image", "image": "ghcr.io/example/public-demo:latest"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("visitor create public image service = %d %s", rec.Code, rec.Body.String())
	}
	var tempSvc core.Service
	_ = json.Unmarshal(rec.Body.Bytes(), &tempSvc)

	// Guardrails: oversized memory/cpu/replicas, custom domains, public ports are blocked.
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/projects/"+tempID+"/services", map[string]any{
		"name": "Huge RAM", "kind": "http", "port": 80,
		"resources": map[string]any{"memory_mb": 4096},
		"source":    map[string]any{"type": "image", "image": "nginx:alpine"},
	}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("oversized memory = %d, want 422", r.Code)
	}
	// The quota counts reservations, so a visitor must reserve the whole limit.
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/projects/"+tempID+"/services", map[string]any{
		"name": "Overcommit", "kind": "http", "port": 80,
		"resources": map[string]any{"memory_mb": 1024, "memory_request_mb": 256},
		"source":    map[string]any{"type": "image", "image": "nginx:alpine"},
	}); r.Code != http.StatusUnprocessableEntity || !strings.Contains(r.Body.String(), "memory_request_mb") {
		t.Fatalf("small reservation = %d (%s), want 422", r.Code, r.Body.String())
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/projects/"+tempID+"/services", map[string]any{
		"name": "Many Replicas", "kind": "http", "port": 80, "replicas": 4,
		"source": map[string]any{"type": "image", "image": "nginx:alpine"},
	}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("replicas > 1 = %d, want 422", r.Code)
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/services/"+tempSvc.ID+"/domains", map[string]any{
		"hostname": "evil.example.com",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("custom domain in demo = %d, want 403", r.Code)
	}
	if r := visitor.do(t, http.MethodPut, "/orgs/"+loginOut.DemoOrgID+"/services/"+tempSvc.ID+"/public-ports", map[string]any{
		"ports": []map[string]any{{"container_port": 8080, "protocol": "tcp"}},
	}); r.Code != http.StatusForbidden {
		t.Fatalf("public ports in demo = %d, want 403", r.Code)
	}

	// 8. Account anti-takeover, anti-escape, and showcase exfiltration/overwrite guardrails.
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPatch, "/account/profile", map[string]string{"name": "Hijacked"}},
		{http.MethodPut, "/account/email", map[string]string{"email": "hacker@example.com"}},
		{http.MethodPost, "/account/password", map[string]string{"new_password": "new-password-123"}},
		{http.MethodPost, "/orgs", map[string]string{"name": "Escape Org"}},
		{http.MethodPost, "/orgs/" + loginOut.DemoOrgID + "/org-variables", map[string]string{"key": "FOO", "value": "bar"}},
		{http.MethodPost, "/orgs/" + loginOut.DemoOrgID + "/uptime/monitors", map[string]any{"name": "probe", "url": "https://example.com"}},
		{http.MethodPost, "/orgs/" + loginOut.DemoOrgID + "/alert-silences", map[string]any{"reason": "noise"}},
		{http.MethodPost, "/orgs/" + loginOut.DemoOrgID + "/alerts/incidents/inc_1/acknowledge", nil},
		{http.MethodPost, "/orgs/" + loginOut.DemoOrgID + "/github/connect", map[string]any{}},
		{http.MethodPost, "/orgs/" + loginOut.DemoOrgID + "/runner-jobs/job1/cancel", map[string]any{}},
		{http.MethodPost, "/orgs/" + loginOut.DemoOrgID + "/sandboxes/sbx_tmp/snapshots", map[string]any{"name": "snap"}},
		{http.MethodDelete, "/orgs/" + loginOut.DemoOrgID + "/sandboxes/snapshots/snap1", nil},
		{http.MethodPost, "/orgs/" + loginOut.DemoOrgID + "/projects/" + tempID + "/storage/domains", map[string]any{"hostname": "files.evil.example.com", "kind": "endpoint"}},
		{http.MethodPost, "/orgs/" + loginOut.DemoOrgID + "/export", map[string]any{
			"project_ids":    []string{showcaseID},
			"include_values": true,
			"passphrase":     "attacker-passphrase-1234",
		}},
		{http.MethodGet, "/platform/demo", nil},
	} {
		r := visitor.do(t, tc.method, tc.path, tc.body)
		if r.Code != http.StatusForbidden {
			t.Fatalf("%s %s as demo user = %d (%s), want 403", tc.method, tc.path, r.Code, r.Body.String())
		}
	}

	// Portable import cannot overwrite a protected showcase project, import oversized services,
	// or add custom domains in demo mode.
	importDoc := map[string]any{
		"apiVersion": "berth.dev/v1",
		"kind":       "BerthExport",
		"projects": []map[string]any{
			{
				"slug": showcaseResp.Project.Slug,
				"name": "Overwritten Showcase",
				"services": []map[string]any{
					{
						"slug": "injected", "name": "Injected", "kind": "http", "port": 80,
						"source": map[string]any{"type": "image", "image": "nginx:alpine"},
					},
				},
			},
			{
				"slug": "imported-temp",
				"name": "Imported Temp",
				"services": []map[string]any{
					{
						"slug": "huge-svc", "name": "Huge Svc", "kind": "http", "port": 80,
						"resources": map[string]any{"memory_mb": 4096, "cpu_milli": 500},
						"source":    map[string]any{"type": "image", "image": "nginx:alpine"},
					},
					{
						"slug": "ok-svc", "name": "OK Svc", "kind": "http", "port": 80,
						"source": map[string]any{"type": "image", "image": "nginx:alpine"},
					},
				},
				"environments": []map[string]any{
					{
						"name":    "production",
						"domains": []map[string]any{{"service": "ok-svc", "hostname": "evil.example.com"}},
					},
				},
			},
		},
	}
	rec = visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/import", map[string]any{
		"document": importDoc,
		"conflict": "overwrite",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("portable import = %d %s", rec.Code, rec.Body.String())
	}
	// Showcase project must still have only its original 1 service and original name.
	if pNow, err := db.Org(loginOut.DemoOrgID).Project(context.Background(), showcaseID); err != nil || pNow.Name != "Official Showcase" {
		t.Fatalf("showcase mutated by import: %+v, err=%v", pNow, err)
	}
	if svcsNow, err := db.Org(loginOut.DemoOrgID).Services(context.Background(), showcaseID); err != nil || len(svcsNow) != 1 {
		t.Fatalf("showcase services mutated by import: %d, err=%v", len(svcsNow), err)
	}
	// Imported temp project must NOT contain huge-svc or evil.example.com.
	allProjs, _ := db.Org(loginOut.DemoOrgID).Projects(context.Background())
	for _, pp := range allProjs {
		if pp.Slug != "imported-temp" {
			continue
		}
		svcs, _ := db.Org(loginOut.DemoOrgID).Services(context.Background(), pp.ID)
		for _, sv := range svcs {
			if sv.Slug == "huge-svc" {
				t.Fatal("oversized service imported in demo mode")
			}
		}
		doms, _ := db.Org(loginOut.DemoOrgID).ProjectDomains(context.Background(), pp.ID)
		for _, dm := range doms {
			if dm.Hostname == "evil.example.com" {
				t.Fatal("custom domain imported in demo mode")
			}
		}
		// Clean up imported-temp so counts below stay deterministic.
		_ = db.Org(loginOut.DemoOrgID).DeleteProject(context.Background(), pp.ID)
	}

	// Org-level sandbox routes enforce demo_protected project read-only boundaries and strict demo clamps.
	sbxStub.items["sbx_showcase"] = &core.Sandbox{ID: "sbx_showcase", OrgID: loginOut.DemoOrgID, ProjectID: showcaseID, MemoryMB: 512, CPUMilli: 1000}
	sbxStub.items["sbx_large"] = &core.Sandbox{ID: "sbx_large", OrgID: loginOut.DemoOrgID, MemoryMB: 2048, CPUMilli: 2000, DiskMB: 2048}
	sbxStub.items["sbx_std"] = &core.Sandbox{ID: "sbx_std", OrgID: loginOut.DemoOrgID, MemoryMB: 512, CPUMilli: 1000, RuntimeMode: core.SandboxRuntimeStandard}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes", map[string]any{"name": "s1", "project_id": showcaseID, "template": "base"}); r.Code != http.StatusForbidden {
		t.Fatalf("create sandbox in protected showcase = %d (%s), want 403", r.Code, r.Body.String())
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes", map[string]any{"name": "from-snap", "from_snapshot_id": "snap_1"}); r.Code != http.StatusForbidden {
		t.Fatalf("create sandbox from snapshot in demo = %d (%s), want 403", r.Code, r.Body.String())
	}
	// A request above a limit is refused with demo_limit, never reduced in silence.
	wantDemoLimit := func(r *httptest.ResponseRecorder, status int, field string) {
		t.Helper()
		var e struct {
			Error struct{ Code, Field string }
		}
		_ = json.Unmarshal(r.Body.Bytes(), &e)
		if r.Code != status || e.Error.Code != "demo_limit" || e.Error.Field != field {
			t.Fatalf("got %d %s, want %d demo_limit on %q", r.Code, r.Body.String(), status, field)
		}
	}
	for field, v := range map[string]any{
		"cpu_milli": 2000, "memory_mb": 2048, "disk_mb": 10240, "pids_limit": 512, "idle_timeout_seconds": 7200,
		"storage_mode": "volume", "lifecycle_mode": "persistent", "idle_action": "stop", "runtime_mode": "standard",
		"template": "bosun-codex",
	} {
		body := map[string]any{"name": "big", "template": "base"}
		body[field] = v
		wantDemoLimit(visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes", body), http.StatusUnprocessableEntity, field)
	}
	// Values left out come from the limits, not from a larger template (code-interpreter: 2000m/2048MB/1024MB).
	rec = visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes", map[string]any{
		"name":     "agent-tpl",
		"template": "code-interpreter",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create clamped sandbox = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	var clampedSbx core.Sandbox
	_ = json.Unmarshal(rec.Body.Bytes(), &clampedSbx)
	if clampedSbx.CPUMilli != demo.MaxSandboxCPUMilli || clampedSbx.MemoryMB != demo.MaxSandboxMemoryMB ||
		clampedSbx.DiskMB != demo.MaxSandboxDiskMB || clampedSbx.PidsLimit != demo.MaxSandboxPids ||
		clampedSbx.IdleTimeoutSeconds != int(demo.MaxSandboxTTL.Seconds()) ||
		clampedSbx.StorageMode != core.SandboxStorageTmpfs || clampedSbx.LifecycleMode != core.SandboxLifecycleEphemeral ||
		clampedSbx.IdleAction != core.SandboxIdleKill || clampedSbx.RuntimeMode != core.SandboxRuntimeRunsc {
		t.Fatalf("created sandbox not clamped properly: %+v", clampedSbx)
	}
	// Small explicit memory_mb=128 with omitted disk_mb must clamp disk_mb to 75% tmpfs cap (96 MB), not 256 MB.
	rec = visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes", map[string]any{
		"name": "tiny-mem", "template": "alpine", "memory_mb": 128, "cpu_milli": 250,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create tiny sandbox = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	var tinySbx core.Sandbox
	_ = json.Unmarshal(rec.Body.Bytes(), &tinySbx)
	if tinySbx.MemoryMB != 128 || tinySbx.CPUMilli != 250 || tinySbx.DiskMB != core.MaxSandboxTmpfsDiskMB(128) {
		t.Fatalf("tiny sandbox unexpectedly modified: %+v", tinySbx)
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes/sbx_large/pause", map[string]any{}); r.Code != http.StatusForbidden {
		t.Fatalf("pause sandbox in demo = %d (%s), want 403", r.Code, r.Body.String())
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes/sbx_large/revert", map[string]any{"snapshot_id": "snap_1"}); r.Code != http.StatusForbidden {
		t.Fatalf("revert sandbox in demo = %d (%s), want 403", r.Code, r.Body.String())
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes/sbx_std/fork", map[string]any{}); r.Code != http.StatusForbidden {
		t.Fatalf("fork standard-runtime sandbox in demo = %d (%s), want 403", r.Code, r.Body.String())
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes/sbx_showcase/exec", map[string]any{"cmd": []string{"id"}}); r.Code != http.StatusForbidden {
		t.Fatalf("exec in protected showcase sandbox = %d (%s), want 403", r.Code, r.Body.String())
	}
	if r := visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes/sbx_large/fork", map[string]any{"project_id": showcaseID}); r.Code != http.StatusForbidden {
		t.Fatalf("fork into protected showcase = %d (%s), want 403", r.Code, r.Body.String())
	}
	wantDemoLimit(visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes/sbx_large/fork", map[string]any{"storage_mode": "volume"}), http.StatusUnprocessableEntity, "storage_mode")
	wantDemoLimit(visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes/sbx_large/fork", map[string]any{"disk_mb": 4096}), http.StatusUnprocessableEntity, "disk_mb")
	wantDemoLimit(visitor.do(t, http.MethodPatch, "/orgs/"+loginOut.DemoOrgID+"/sandboxes/sbx_large/timeout", map[string]any{"idle_timeout_seconds": 7200}), http.StatusUnprocessableEntity, "idle_timeout_seconds")
	rec = visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/sandboxes/sbx_large/fork", map[string]any{})
	if rec.Code != http.StatusCreated {
		t.Fatalf("fork org sandbox = %d (%s), want 201", rec.Code, rec.Body.String())
	}
	var forkedSbx core.Sandbox
	_ = json.Unmarshal(rec.Body.Bytes(), &forkedSbx)
	if forkedSbx.MemoryMB != demo.MaxSandboxMemoryMB || forkedSbx.CPUMilli != demo.MaxSandboxCPUMilli ||
		forkedSbx.DiskMB != demo.MaxSandboxDiskMB || forkedSbx.IdleTimeoutSeconds != int(demo.MaxSandboxTTL.Seconds()) ||
		forkedSbx.StorageMode != core.SandboxStorageTmpfs || forkedSbx.LifecycleMode != core.SandboxLifecycleEphemeral ||
		forkedSbx.IdleAction != core.SandboxIdleKill {
		t.Fatalf("forked sandbox not clamped: %+v", forkedSbx)
	}

	// Platform admin cannot toggle demo_protected on a project outside Demo Org (First Org).
	firstOrgID, err := db.System().FirstOrgID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rec = admin.do(t, http.MethodPost, "/orgs/"+firstOrgID+"/projects", map[string]string{"name": "First Org App"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create first-org project = %d %s", rec.Code, rec.Body.String())
	}
	var firstProjResp struct {
		Project core.Project `json:"project"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &firstProjResp)
	if r := admin.do(t, http.MethodPatch, "/orgs/"+firstOrgID+"/projects/"+firstProjResp.Project.ID, map[string]any{"demo_protected": true}); r.Code != http.StatusUnprocessableEntity {
		t.Fatalf("demo_protected on first org = %d (%s), want 422", r.Code, r.Body.String())
	}

	// A selected_projects member of Demo Org without a grant on showcaseID must NOT gain visibility.
	scopedUser := &core.User{ID: "usr_scoped_demo", Email: "scoped@berth.test", Name: "Scoped", CreatedAt: now}
	if err := db.System().CreateUser(context.Background(), scopedUser); err != nil {
		t.Fatal(err)
	}
	if err := db.Org(loginOut.DemoOrgID).AddMemberWithScope(context.Background(), scopedUser.ID, core.RoleEng, core.ScopeSelectedProjects); err != nil {
		t.Fatal(err)
	}
	scopedTok := "scoped-session-token-123"
	if err := db.System().CreateSession(context.Background(), auth.HashToken(scopedTok), scopedUser.ID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	scopedClient := newRecClient(h, "198.51.100.3:12345")
	scopedClient.cookies[auth.SessionCookie] = &http.Cookie{Name: auth.SessionCookie, Value: scopedTok}
	if r := scopedClient.do(t, http.MethodGet, "/orgs/"+loginOut.DemoOrgID+"/projects/"+showcaseID, nil); r.Code != http.StatusNotFound {
		t.Fatalf("selected_projects user saw ungranted showcase = %d (%s), want 404", r.Code, r.Body.String())
	}
	rec = scopedClient.do(t, http.MethodGet, "/me", nil)
	var scopedMe struct {
		Orgs []struct {
			Org          core.Org             `json:"org"`
			ProjectRoles map[string]core.Role `json:"project_roles"`
		} `json:"orgs"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &scopedMe)
	if len(scopedMe.Orgs) != 1 || scopedMe.Orgs[0].ProjectRoles[showcaseID] != "" {
		t.Fatalf("selected_projects /me leaked showcase role: %+v", scopedMe)
	}

	// Admin cannot create a password reset link for the shared demo account.
	demoUserID := demoMgr.DemoUserID()
	if r := admin.do(t, http.MethodPost, "/platform/accounts/users/"+demoUserID+"/reset-password", map[string]any{}); r.Code != http.StatusForbidden {
		t.Fatalf("reset password for demo user = %d, want 403", r.Code)
	}

	// Database external-access host ports are blocked for non-admins in demo mode.
	dbSvc := &core.Service{
		ProjectID: tempID, Slug: "temp-pg", Name: "Temp PG",
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"},
		Kind:   core.ServiceHTTP, Port: 5432, CreatedAt: now,
	}
	if err := db.Org(loginOut.DemoOrgID).CreateService(context.Background(), dbSvc); err != nil {
		t.Fatal(err)
	}
	if r := visitor.do(t, http.MethodPut, "/orgs/"+loginOut.DemoOrgID+"/services/"+dbSvc.ID+"/external-access", map[string]any{"enabled": true}); r.Code != http.StatusForbidden {
		t.Fatalf("external-access in demo = %d (%s), want 403", r.Code, r.Body.String())
	}
	// Remove extra temp-pg so cleanup count assertion below stays exact (1 service in tempID).
	_ = db.Org(loginOut.DemoOrgID).DeleteService(context.Background(), dbSvc.ID)

	// auth.ErrHashCanceled maps to 503 (never 500).
	if mapped := mapError(auth.ErrHashCanceled); mapped.Status != http.StatusServiceUnavailable {
		t.Fatalf("ErrHashCanceled status = %d, want 503", mapped.Status)
	}
	// Double-slash / trailing-slash path variants cannot reach POST /orgs either.
	for _, p := range []string{"//orgs", "/orgs/"} {
		r := visitor.do(t, http.MethodPost, p, map[string]string{"name": "Slash Escape"})
		if r.Code != http.StatusForbidden && r.Code != http.StatusNotFound && r.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s as demo user = %d (%s), want refusal", p, r.Code, r.Body.String())
		}
	}

	// 9. Platform admin manages demo TTL and triggers immediate cleanup.
	rec = admin.do(t, http.MethodGet, "/platform/demo", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /platform/demo = %d %s", rec.Code, rec.Body.String())
	}
	var status demo.Status
	_ = json.Unmarshal(rec.Body.Bytes(), &status)
	if !status.Enabled || !status.Initialized || status.ProtectedProjects != 1 || status.TemporaryProjects != 1 {
		t.Fatalf("unexpected /platform/demo status: %+v", status)
	}

	rec = admin.do(t, http.MethodPut, "/platform/demo", map[string]int{"ttl_seconds": 10800})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /platform/demo = %d %s", rec.Code, rec.Body.String())
	}
	if demoMgr.TTL() != 3*time.Hour {
		t.Fatalf("TTL = %v, want 3h", demoMgr.TTL())
	}

	rec = admin.do(t, http.MethodPost, "/platform/demo/cleanup", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /platform/demo/cleanup = %d %s", rec.Code, rec.Body.String())
	}
	var rep demo.SweepReport
	_ = json.Unmarshal(rec.Body.Bytes(), &rep)
	if rep.ProjectsDeleted != 1 || rep.ServicesDeleted != 1 {
		t.Fatalf("unexpected cleanup report: %+v", rep)
	}
	// Showcase project survives; visitor project is gone.
	if r := admin.do(t, http.MethodGet, "/orgs/"+loginOut.DemoOrgID+"/projects/"+showcaseID, nil); r.Code != http.StatusOK {
		t.Fatalf("showcase missing after cleanup: %d", r.Code)
	}
	if r := admin.do(t, http.MethodGet, "/orgs/"+loginOut.DemoOrgID+"/projects/"+tempID, nil); r.Code != http.StatusNotFound {
		t.Fatalf("temp project still exists after cleanup: %d", r.Code)
	}

	// 10. Visitor can also self-delete a temporary project they create.
	rec = visitor.do(t, http.MethodPost, "/orgs/"+loginOut.DemoOrgID+"/projects", map[string]string{"name": "Self Delete"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create self-delete project = %d", rec.Code)
	}
	var sdResp struct {
		Project core.Project `json:"project"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &sdResp)
	if r := visitor.do(t, http.MethodDelete, "/orgs/"+loginOut.DemoOrgID+"/projects/"+sdResp.Project.ID, nil); r.Code != http.StatusNoContent && r.Code != http.StatusOK {
		t.Fatalf("visitor delete own temp project = %d %s", r.Code, r.Body.String())
	}
}

func TestDemoLoginIPRateLimitDoesNotAffectOtherIPs(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.New(make([]byte, 32), db.System())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	demoMgr := demo.New(demo.Config{Enabled: true, Store: db, Keys: box, Now: func() time.Time { return now }})
	h := New(Deps{Store: db, Secrets: box, Demo: demoMgr, Clock: func() time.Time { return now }})

	admin := newRecClient(h, "198.51.100.1:1000")
	if r := admin.do(t, http.MethodPost, "/setup", map[string]string{
		"email": "a@b.test", "password": "password1234", "name": "A", "org_name": "Org A",
	}); r.Code != http.StatusCreated {
		t.Fatalf("setup = %d", r.Code)
	}

	spammer := newRecClient(h, "203.0.113.50:1000")
	got429 := false
	for range 35 {
		r := spammer.do(t, http.MethodPost, "/auth/demo-login", map[string]any{})
		if r.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
		if r.Code != http.StatusOK {
			t.Fatalf("unexpected status %d: %s", r.Code, r.Body.String())
		}
	}
	if !got429 {
		t.Fatal("expected single IP to hit 429 on demo-login")
	}

	// A different visitor IP still signs in immediately.
	freshVisitor := newRecClient(h, "203.0.113.99:1000")
	if r := freshVisitor.do(t, http.MethodPost, "/auth/demo-login", map[string]any{}); r.Code != http.StatusOK {
		t.Fatalf("fresh visitor IP blocked: %d %s", r.Code, r.Body.String())
	}
}

func TestLegacyPasswordHashTransparentRehashOnLogin(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	box, err := secrets.New(make([]byte, 32), db.System())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h := New(Deps{Store: db, Secrets: box, Clock: func() time.Time { return now }})

	// Create a legacy account hashed with different parameters than current DefaultParams.
	legacyHash, err := auth.HashPasswordWithParams(context.Background(), "legacy-pass-1234", auth.Params{
		Memory: 4096, Time: 2, Threads: 2, SaltLen: 16, KeyLen: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !auth.NeedsRehash(legacyHash) {
		t.Fatalf("expected legacy hash %q to need rehash", legacyHash)
	}
	u := &core.User{ID: "usr_legacy_rehash", Email: "legacy@berth.test", Name: "Legacy", PasswordHash: legacyHash, CreatedAt: now}
	if err := db.System().CreateUser(context.Background(), u); err != nil {
		t.Fatal(err)
	}

	c := newRecClient(h, "198.51.100.77:12345")
	if r := c.do(t, http.MethodPost, "/auth/login", map[string]string{
		"email": "legacy@berth.test", "password": "legacy-pass-1234",
	}); r.Code != http.StatusOK {
		t.Fatalf("legacy login = %d %s", r.Code, r.Body.String())
	}
	updated, err := db.System().UserByID(context.Background(), u.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.PasswordHash == legacyHash {
		t.Fatal("expected legacy hash to be transparently upgraded on login")
	}
	if auth.NeedsRehash(updated.PasswordHash) {
		t.Fatalf("upgraded hash still needs rehash: %q", updated.PasswordHash)
	}
	// Second login with upgraded hash must still succeed.
	c2 := newRecClient(h, "198.51.100.78:12345")
	if r := c2.do(t, http.MethodPost, "/auth/login", map[string]string{
		"email": "legacy@berth.test", "password": "legacy-pass-1234",
	}); r.Code != http.StatusOK {
		t.Fatalf("upgraded login = %d %s", r.Code, r.Body.String())
	}

	// Concurrent dual-tab login for the same legacy account must both succeed even while one
	// transparently migrates the stored password hash.
	u2 := &core.User{ID: "usr_legacy_dual", Email: "legacy-dual@berth.test", Name: "Legacy Dual", PasswordHash: legacyHash, CreatedAt: now}
	if err := db.System().CreateUser(context.Background(), u2); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	start := make(chan struct{})
	for i := range 2 {
		wg.Go(func() {
			client := newRecClient(h, "198.51.100.8"+string(rune('0'+i))+":12345")
			<-start
			r := client.do(t, http.MethodPost, "/auth/login", map[string]string{
				"email": "legacy-dual@berth.test", "password": "legacy-pass-1234",
			})
			codes[i] = r.Code
		})
	}
	close(start)
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Fatalf("concurrent legacy login #%d = %d, want 200 (codes=%v)", i, code, codes)
		}
	}
	u2Now, err := db.System().UserByID(context.Background(), u2.ID)
	if err != nil || auth.NeedsRehash(u2Now.PasswordHash) {
		t.Fatalf("dual-login legacy user not upgraded cleanly: err=%v hash=%q", err, u2Now.PasswordHash)
	}
}
