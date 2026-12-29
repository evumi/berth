package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/d2"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/templates"
)

type p2Agents struct {
	mu   sync.Mutex
	cmds []*agentpb.RunBackup
}

func (a *p2Agents) Send(_ context.Context, _ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.mu.Lock()
	a.cmds = append(a.cmds, m.GetBackup())
	a.mu.Unlock()
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Backup{Backup: &agentpb.BackupResult{ObjectKey: m.GetBackup().GetObjectKey(), SizeBytes: 10}}}, nil
}

type noObjects struct{}

func (noObjects) List(context.Context, string, string) ([]backups.Object, error) { return nil, nil }
func (noObjects) Remove(context.Context, string, string) error                   { return nil }

func p2Harness(t *testing.T) (*harness, *world, *p2Agents) {
	h := newHarness(t)
	dbs := &databases.Manager{Store: h.db, Secrets: h.box}
	ag := &p2Agents{}
	h.s.d.D2 = &d2.Manager{Store: h.db, Databases: dbs}
	h.s.d.P2 = P2Deps{
		Databases: dbs,
		Backups:   backups.New(backups.Config{LookupIP: publicDNS, S3: func(*store.BackupTarget, string) (backups.ObjectStore, error) { return noObjects{}, nil }}, h.db, h.box, dbs, ag, nil),
		Notify:    notify.New(notify.Config{}, h.db, h.box),
	}
	return h, setupWorld(t, h), ag
}

func TestDatabaseService(t *testing.T) {
	h, w, ag := p2Harness(t)
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	var db databaseView
	c.must(201, "POST", base, map[string]any{"name": "main-db", "public": true, "port": 80, "replicas": 3,
		"source": map[string]any{"type": "database", "database_kind": "postgres", "image": "evil/image:1"}, "link_to": []string{w.svc}}, &db)
	if db.Public || db.Port != 5432 || !db.Stateful || db.Replicas != 3 || db.Strategy != core.StrategyRolling || db.Source.Image != "postgres:17.11-alpine" ||
		db.URLKey != "POSTGRES_URL" || len(db.LinkTo) != 1 || db.LinkTo[0] != w.svc || db.BackupHour != -1 || db.BackupSchedule.Enabled || db.Resources.MemoryMB != 512 {
		t.Fatalf("database %+v", db)
	}
	// Credentials and the URL are variables: listed with last4, never with values.
	r := c.must(200, "GET", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables", nil, nil)
	if !strings.Contains(string(r.body), `"key":"POSTGRES_URL"`) || !strings.Contains(string(r.body), `"key":"POSTGRES_PASSWORD"`) ||
		strings.Contains(string(r.body), "postgres://") {
		t.Fatalf("variables %s", r.body)
	}
	if strings.Contains(string(h.rawDB()), "postgres://app:") {
		t.Fatal("the connection URL is stored in plain text")
	}
	// Never public, never a domain.
	if r := c.do("POST", "/orgs/"+w.orgA+"/services/"+db.ID+"/domains", map[string]string{"environment_id": w.prod, "hostname": "db.example.com"}); r.status != 422 {
		t.Fatalf("domain on a database: %d %s", r.status, r.body)
	}
	var patched core.Service
	c.must(200, "PATCH", "/orgs/"+w.orgA+"/services/"+db.ID, map[string]any{"public": true, "volumes": []map[string]string{}}, &patched)
	if patched.Public || len(patched.Volumes) != 1 {
		t.Fatalf("patch made the database public or dropped its volume: %+v", patched)
	}
	c.must(422, "POST", base, map[string]any{"name": "x", "source": map[string]any{"type": "database", "database_kind": "oracle"}}, nil)
	c.must(422, "POST", base, map[string]any{"name": "y", "source": map[string]any{"type": "database", "database_kind": "postgres", "database_version": "9"}}, nil)

	// Link a second app later.
	var v databaseView
	c.must(200, "POST", "/orgs/"+w.orgA+"/services/"+db.ID+"/links", map[string]string{"service_id": w.svc2}, &v)
	if len(v.LinkTo) != 2 {
		t.Fatalf("links %+v", v.LinkTo)
	}
	c.must(204, "DELETE", "/orgs/"+w.orgA+"/services/"+db.ID+"/links/"+w.svc2, nil, nil)
	c.must(422, "POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/links", map[string]string{"service_id": w.svc2}, nil) // not a database

	// Backups: target first (owner only, write-only secret), then a live instance.
	member := h.login("member@example.com", "member password")
	tgt := map[string]any{"endpoint": "https://s3.example.com", "bucket": "acme-backups", "access_key": "AKIA", "secret_key": "s3-very-secret-key-1234"}
	member.must(403, "PUT", "/orgs/"+w.orgA+"/backup-target", tgt, nil)
	r = c.must(200, "PUT", "/orgs/"+w.orgA+"/backup-target", tgt, nil)
	if strings.Contains(string(r.body), "s3-very-secret") || !strings.Contains(string(r.body), `"secret_key_last4":"1234"`) {
		t.Fatalf("target %s", r.body)
	}
	if strings.Contains(string(h.rawDB()), "s3-very-secret-key") {
		t.Fatal("S3 secret stored in plain text")
	}
	if r := c.do("POST", "/orgs/"+w.orgA+"/services/"+db.ID+"/backups", nil); r.status != 422 || !strings.Contains(string(r.body), "not running") {
		t.Fatalf("backup of a stopped database: %d %s", r.status, r.body)
	}
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual"}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{DeploymentID: dep.ID, NodeID: "nod_1", ContainerID: "ctr_1", State: core.InstanceHealthy}); err != nil {
		t.Fatal(err)
	}
	var b struct {
		ID, Status, ObjectKey string
	}
	r = c.must(201, "POST", "/orgs/"+w.orgA+"/services/"+db.ID+"/backups", nil, &b)
	if !strings.Contains(string(r.body), `"status":"running"`) || !strings.HasPrefix(string(r.body), "{") {
		t.Fatalf("backup %s", r.body)
	}
	h.s.d.P2.Backups.Wait()
	var list list[map[string]any]
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+db.ID+"/backups", nil, &list)
	if len(list.Items) != 1 || list.Items[0]["status"] != "succeeded" || !strings.HasPrefix(list.Items[0]["object_key"].(string), w.orgA+"/"+db.ID+"/") {
		t.Fatalf("backups %+v", list.Items)
	}
	if len(ag.cmds) != 1 || ag.cmds[0].GetContainerId() != "ctr_1" || ag.cmds[0].GetDbEnv()["PGPASSWORD"] == "" {
		t.Fatalf("agent command %v", ag.cmds)
	}
	c.must(200, "PUT", "/orgs/"+w.orgA+"/services/"+db.ID+"/backup-schedule", map[string]int{"hour": -1}, nil)
	c.must(422, "PUT", "/orgs/"+w.orgA+"/services/"+db.ID+"/backup-schedule", map[string]int{"hour": 24}, nil)
	c.must(200, "GET", "/orgs/"+w.orgA+"/backup-target", nil, nil)
	c.must(204, "DELETE", "/orgs/"+w.orgA+"/backup-target", nil, nil)
	c.must(404, "GET", "/orgs/"+w.orgA+"/backup-target", nil, nil)
}

func TestComposeImport(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	path := "/orgs/" + w.orgA + "/projects/" + w.project + "/compose"
	doc := `
services:
  api:
    image: ghcr.io/acme/api:2.1.0
    ports: ["8080:3000"]
    environment:
      JWT_SECRET: compose-file-secret-value
    privileged: true
  cache:
    image: redis:7.4.11-alpine
    volumes: [cache-data:/data]
volumes:
  cache-data: {}
`
	var dry importResult
	c.must(200, "POST", path+"?dry_run=1", map[string]string{"compose_yaml": doc}, &dry)
	if len(dry.Planned) != 2 || len(dry.Services) != 0 || strings.Contains(string(c.do("POST", path+"?dry_run=1", map[string]string{"compose_yaml": doc}).body), "compose-file-secret") {
		t.Fatalf("dry run %+v", dry)
	}
	svcs, _ := h.db.Org(w.orgA).Services(context.Background(), w.project)
	if len(svcs) != 2 {
		t.Fatalf("dry run created services: %d", len(svcs))
	}
	var res importResult
	r := c.must(201, "POST", path, map[string]string{"compose_yaml": doc}, &res)
	if strings.Contains(string(r.body), "compose-file-secret") {
		t.Fatal("variable value echoed")
	}
	if len(res.Services) != 2 || len(res.Warnings) < 2 {
		t.Fatalf("result %+v", res)
	}
	byName := map[string]core.Service{}
	for _, s := range res.Services {
		byName[s.Name] = s
	}
	if api := byName["api"]; api.Port != 3000 || !api.Public || api.Source.Image != "ghcr.io/acme/api:2.1.0" {
		t.Fatalf("api %+v", api)
	}
	if cache := byName["cache"]; !cache.Stateful || cache.Strategy != core.StrategyRecreate || cache.Volumes[0].Name != "cache-data" {
		t.Fatalf("cache %+v", cache)
	}
	vars := c.must(200, "GET", "/orgs/"+w.orgA+"/environments/"+w.prod+"/variables", nil, nil)
	if !strings.Contains(string(vars.body), `"key":"JWT_SECRET"`) || strings.Contains(string(vars.body), "compose-file-secret") {
		t.Fatalf("variables %s", vars.body)
	}
	if strings.Contains(string(h.rawDB()), "compose-file-secret-value") {
		t.Fatal("compose value stored in plain text")
	}
	// Importing the same names again conflicts; bind mounts and build-only services are refused.
	if r := c.do("POST", path, map[string]string{"compose_yaml": doc}); r.status != 422 || !strings.Contains(string(r.body), "already exists") {
		t.Fatalf("re-import: %d %s", r.status, r.body)
	}
	if r := c.do("POST", path, map[string]string{"compose_yaml": "services:\n  x:\n    image: a:1\n    volumes: ['/:/host']\n"}); r.status != 422 || !strings.Contains(string(r.body), "bind mount") {
		t.Fatalf("bind mount: %d %s", r.status, r.body)
	}
	if r := c.do("POST", path, map[string]string{"compose_yaml": "services:\n  x:\n    build: .\n"}); r.status != 422 || !strings.Contains(string(r.body), "repo_url") {
		t.Fatalf("build only: %d %s", r.status, r.body)
	}
	var built importResult
	c.must(201, "POST", path, map[string]any{"compose_yaml": "services:\n  worker2:\n    build: ./w\n", "repo_url": "https://github.com/acme/mono"}, &built)
	if built.Services[0].Source.Type != core.SourceGit || built.Services[0].Source.Subdir != "w" {
		t.Fatalf("built %+v", built.Services[0])
	}
	// Images are validated like the service API does.
	if r := c.do("POST", path, map[string]string{"compose_yaml": "services:\n  y:\n    image: 'Not An Image!'\n"}); r.status != 422 {
		t.Fatalf("bad image: %d %s", r.status, r.body)
	}
}

// Importing needs only projects:write, so it must not deploy: that takes the deploy scope.
func TestComposeImportDoesNotDeploy(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	var got importResult
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/compose", map[string]any{
		"compose_yaml": "services:\n  web:\n    image: nginx:1.27\n    ports: ['80']\n", "auto_deploy": true}, &got)
	if len(got.Services) != 1 {
		t.Fatalf("services = %d, want 1", len(got.Services))
	}
	ds, err := h.db.Org(w.orgA).Deployments(context.Background(), got.Services[0].ID, w.prod, 10)
	must(t, err)
	if len(ds) != 0 {
		t.Fatalf("the import queued %d deployments", len(ds))
	}
}

func TestComposeAndTemplateQuota(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	if err := h.db.Org(w.orgA).UpdateQuotas(context.Background(), &core.Org{Name: "Acme Inc", MaxServices: 3}); err != nil {
		t.Fatal(err)
	}
	doc := "services:\n  a:\n    image: a:1\n  b:\n    image: b:1\n"
	r := c.do("POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/compose", map[string]string{"compose_yaml": doc})
	if r.status != 429 || r.errCode() != "quota_exceeded" || !strings.Contains(string(r.body), "limit of 3 services") {
		t.Fatalf("compose quota: %d %s", r.status, r.body)
	}
	r = c.do("POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/templates/evumi", map[string]any{"variables": map[string]string{"APP_URL": "https://analytics.example.com"}})
	if r.status != 429 {
		t.Fatalf("template quota: %d %s", r.status, r.body)
	}
	// Memory quota on deployment creation after lowering the limit.
	if err := h.db.Org(w.orgA).UpdateQuotas(context.Background(), &core.Org{Name: "Acme Inc", MaxMemoryMB: 100}); err != nil {
		t.Fatal(err)
	}
	r = c.do("POST", "/orgs/"+w.orgA+"/services/"+w.svc+"/deployments", map[string]string{"environment_id": w.prod})
	if r.status != 429 || !strings.Contains(string(r.body), "cannot deploy") {
		t.Fatalf("deployment quota: %d %s", r.status, r.body)
	}
}

// TestPublicTemplatesEndpoint verifies the unauthenticated read-only catalog route:
// returns all catalog templates, advertises public caching with ETag/304, never leaks
// raw compose definitions, and refuses non-GET writes.
func TestPublicTemplatesEndpoint(t *testing.T) {
	h := newHarness(t)
	anon := h.client()

	res := anon.do("GET", "/public/templates", nil)
	if res.status != http.StatusOK {
		t.Fatalf("GET /public/templates = %d (%s)", res.status, res.body)
	}
	if got := res.header.Get("Cache-Control"); got != publicTemplatesCacheControl {
		t.Fatalf("Cache-Control = %q, want %q", got, publicTemplatesCacheControl)
	}
	etag := res.header.Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag header")
	}
	if strings.Contains(string(res.body), `"compose":`) {
		t.Fatal("public template response leaked compose field")
	}
	var cat list[templates.Template]
	res.json(t, &cat)
	if len(cat.Items) != len(templates.All()) || len(cat.Items) == 0 {
		t.Fatalf("catalog items = %d, want %d", len(cat.Items), len(templates.All()))
	}

	req, err := http.NewRequest("GET", h.srv.URL+apiPrefix+"/public/templates", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("If-None-Match", etag)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", resp.StatusCode)
	}

	anon.must(http.StatusMethodNotAllowed, "POST", "/public/templates", map[string]any{}, nil)
}

// TestEveryTemplateThroughAPI dry-runs every catalog template through the real service
// validation, then installs one.
func TestEveryTemplateThroughAPI(t *testing.T) {
	_, w, _ := p2Harness(t)
	c := w.owner
	var cat list[templates.Template]
	c.must(200, "GET", "/templates", nil, &cat)
	if len(cat.Items) != len(templates.All()) || len(cat.Items) == 0 {
		t.Fatalf("catalog %d", len(cat.Items))
	}
	for _, tpl := range cat.Items {
		if tpl.Source != templates.SourceBuiltin {
			t.Errorf("%s: source %q", tpl.ID, tpl.Source)
		}
		vars := map[string]string{}
		for _, v := range tpl.Variables {
			if v.Required {
				vars[v.Key] = "https://site.example.com"
				if v.Default != nil {
					vars[v.Key] = *v.Default
				}
			}
		}
		var res importResult
		c.must(200, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/templates/"+tpl.ID+"?dry_run=1", map[string]any{"variables": vars}, &res)
		if tpl.Kind == "git" {
			if res.Database != nil || res.D2 != (tpl.Database != nil) {
				t.Fatalf("%s: d2 %v, database %+v", tpl.ID, res.D2, res.Database)
			}
			continue
		}
		if len(res.Planned) != len(tpl.Services) || (tpl.Database != nil) != (res.Database != nil) {
			t.Fatalf("%s: %+v", tpl.ID, res)
		}
		// Every service has a port; internal ones (Evumi's analytics) are reached through a public one.
		public := false
		for _, p := range res.Planned {
			if p.Service.Port == 0 {
				t.Errorf("%s/%s: no port", tpl.ID, p.Service.Name)
			}
			public = public || p.Service.Public
		}
		if !public {
			t.Errorf("%s: no public service", tpl.ID)
		}
	}
	var res importResult
	r := c.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/templates/evumi", map[string]any{"variables": map[string]string{"APP_URL": "https://analytics.example.com"}}, &res)
	if len(res.Services) != 2 || res.Database == nil || res.Database.Source.DatabaseKind != "redis" || strings.Contains(string(r.body), "redis://") {
		t.Fatalf("evumi %s", r.body)
	}
	var v databaseView
	c.must(200, "GET", "/orgs/"+w.orgA+"/services/"+res.Database.ID+"/links", nil, &v)
	if v.BackupHour != -1 || v.BackupSchedule.Enabled || len(v.BackupSchedule.NextRuns) != 0 {
		t.Fatalf("template enabled backups: %+v", v.BackupSchedule)
	}
	if len(v.LinkTo) != 2 {
		t.Fatalf("links %+v", v)
	}
	for _, svc := range res.Services {
		if v.LinkTo[0] != svc.ID && v.LinkTo[1] != svc.ID {
			t.Fatalf("missing service link %s: %+v", svc.ID, v)
		}
	}
	c.must(422, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/templates/blog", map[string]any{}, nil) // Required email configuration.
	for _, id := range []string{"umami", "gitea", "n8n", "ghost", "metabase"} {
		c.must(404, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/templates/"+id, map[string]any{}, nil)
	}
	c.must(422, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/templates/memos", map[string]any{"variables": map[string]string{"NOPE": "1"}}, nil)
	c.must(404, "POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/templates/nope", map[string]any{}, nil)
}

func TestNotificationsAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	path := "/orgs/" + w.orgA + "/notifications"
	var st notify.Settings
	c.must(200, "GET", path, nil, &st)
	if st.Language != "zh" || len(st.Items) != 0 {
		t.Fatalf("defaults %+v", st)
	}
	member := h.login("member@example.com", "member password")
	body := map[string]any{"language": "en", "items": []map[string]any{
		{"kind": "slack", "url": "https://hooks.slack.com/services/T0/B0/slack-secret-token", "events": []string{"deployment.failed"}},
		{"kind": "webhook", "url": "https://hooks.example.com/berth?token=webhook-token-value", "signing_secret": "signing-secret-0123456789"},
	}}
	member.must(403, "PUT", path, body, nil)
	r := c.must(200, "PUT", path, body, &st)
	for _, s := range []string{"slack-secret-token", "webhook-token-value", "signing-secret", "hooks.slack.com"} {
		if strings.Contains(string(r.body), s) || strings.Contains(string(h.rawDB()), s) {
			t.Fatalf("%s leaked or stored in clear: %s", s, r.body)
		}
	}
	if st.Language != "en" || len(st.Items) != 2 || st.Items[0].SecretLast4 != "oken" {
		t.Fatalf("settings %+v", st)
	}
	member.must(200, "GET", path, nil, nil)
	c.must(422, "PUT", path, map[string]any{"items": []map[string]any{{"kind": "webhook", "url": "https://x.example.com"}}}, nil)
	c.must(422, "PUT", path, map[string]any{"items": []map[string]any{{"kind": "email", "target": "a@example.com"}}}, nil) // no SMTP

	// Deliveries carry no variable values: deployment failures come with the scrubbed reason.
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, 4096)
		n, _ := r.Body.Read(b)
		got <- string(b[:n])
	}))
	defer srv.Close()
	n := notify.New(notify.Config{AllowPrivate: true}, h.db, h.box)
	if _, err := n.Put(context.Background(), w.orgA, "en", []notify.ChannelInput{{Kind: "slack", URL: &srv.URL}}); err != nil {
		t.Fatal(err)
	}
	n.DeploymentFinished(w.orgA, core.Deployment{ID: w.dep}, core.Service{Name: "web", ProjectID: w.project}, core.Environment{Name: "production"},
		core.DeployFailed, "Instance x failed its health check: password=***.")
	n.Wait()
	msg := <-got
	if !strings.Contains(msg, "Deployment failed: Shop / web (production)") || strings.Contains(msg, secretA) {
		t.Fatalf("message %s", msg)
	}
}

// The settings page's example card: its own sandboxed document, readable by members.
func TestTelegramWidgetPreviewAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	member := h.login("member@example.com", "member password")
	path := "/orgs/" + w.orgA + "/notifications/telegram-preview"
	r := member.must(200, "GET", path+"?sample=failed&lang=en&scheme=dark", nil, nil)
	if ct := r.header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("content type %q", ct)
	}
	if csp := r.header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox allow-scripts") || !strings.Contains(csp, "frame-ancestors 'self'") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("csp %q", csp)
	}
	if !strings.Contains(string(r.body), `\"b\":\"Failed\"`) || !strings.Contains(string(r.body), "color-scheme:dark") {
		t.Fatalf("body %s", r.body)
	}
	for _, q := range []string{"?sample=nope&lang=en&scheme=dark", "?sample=live&lang=fr&scheme=dark", "?sample=live&lang=en&scheme=blue", ""} {
		member.must(422, "GET", path+q, nil, nil)
	}
	other := "/orgs/org_someoneelse/notifications/telegram-preview?sample=live&lang=en&scheme=light"
	if r := member.do("GET", other, nil); r.status == 200 {
		t.Fatalf("previewed in an org the member is not in: %d", r.status)
	}
}

func TestDatabaseBindingConflictMessage(t *testing.T) {
	msg := "database pg has no running primary in environment preview; deploy the database there before binding"
	err := fmt.Errorf("binding: %w", &databases.LinkConflictError{Message: msg})
	got := mapError(p2Error(err))
	if got.Status != 409 || got.Message != msg {
		t.Fatalf("binding conflict lost: %+v", got)
	}
	// Only typed safe errors may expose details, not raw store/agent messages.
	raw := mapError(p2Error(fmt.Errorf("private diagnostic: %w", core.ErrConflict)))
	if strings.Contains(raw.Message, "private diagnostic") {
		t.Fatal("internal error exposed")
	}
}

type templateConflictStore struct {
	store.Store
	failure error
}

func (s templateConflictStore) Tx(context.Context, func(store.Store) error) error { return s.failure }

func TestTemplateInstallPreservesBindingConflict(t *testing.T) {
	h, w, _ := p2Harness(t)
	msg := "this Redis instance has no free database index left for another application"
	h.s.d.Store = templateConflictStore{Store: h.db, failure: &databases.LinkConflictError{Message: msg}}
	r := w.owner.do("POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/templates/vaultwarden", map[string]any{"variables": map[string]string{"DOMAIN": "https://vault.example.com"}})
	if r.status != 409 || !strings.Contains(string(r.body), msg) || strings.Contains(string(r.body), "template's names") {
		t.Fatalf("binding error misreported: %d %s", r.status, r.body)
	}
}

// "Send test": owner only, scoped to the org, secrets never in the answer, throttled.
func TestNotificationTestAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	path := "/orgs/" + w.orgA + "/notifications"
	var st notify.Settings
	c.must(200, "PUT", path, map[string]any{"language": "en", "items": []map[string]any{
		// The harness refuses private targets: the send fails with a scrubbed reason.
		{"kind": "webhook", "url": "https://127.0.0.1:9/hook?token=webhook-secret-token", "signing_secret": "signing-secret-0123456789"},
	}}, &st)
	test := path + "/" + st.Items[0].ID + "/test"
	member := h.login("member@example.com", "member password")
	member.must(403, "POST", test, map[string]any{"event": "deployment.failed"}, nil)
	c.must(404, "POST", path+"/nch_nope/test", map[string]any{"event": "deployment.failed"}, nil)
	c.must(422, "POST", test, map[string]any{"event": "nope"}, nil)
	c.must(422, "POST", test, map[string]any{"event": "service.http_errors", "state": "closed"}, nil)
	c.must(422, "POST", test, map[string]any{"event": "deployment.live", "format": "widget"}, nil)
	var res notify.TestResult
	r := c.must(200, "POST", test, map[string]any{"event": "service.http_errors", "state": "resolved"}, &res)
	if res.OK || res.Error == "" || !res.Subscribed || strings.Contains(string(r.body), "webhook-secret-token") {
		t.Fatalf("result %s", r.body)
	}
	if r := member.do("POST", "/orgs/org_someoneelse/notifications/"+st.Items[0].ID+"/test", map[string]any{"event": "deployment.failed"}); r.status == 200 {
		t.Fatalf("tested a channel of another org: %d", r.status)
	}
	l, err := h.db.Org(w.orgA).AuditLog(context.Background(), 20, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range l {
		found = found || e.Action == "notifications.test"
	}
	if !found {
		t.Fatal("no audit record")
	}
	for range 10 {
		if r := c.do("POST", test, map[string]any{"event": "deployment.failed"}); r.status == 429 {
			return
		}
	}
	t.Fatal("never throttled")
}
