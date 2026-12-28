package api

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/updates"
)

func TestProjectsIncludeSummaryAndNavSummary(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	if err := os.UpdateDeploymentStatus(ctx, w.dep, core.DeployQueued, core.DeployLive, "", h.s.now()); err != nil {
		t.Fatal(err)
	}

	var got list[projectWithSummary]
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects?include=summary", nil, &got)
	if len(got.Items) != 1 {
		t.Fatalf("projects = %d, want 1", len(got.Items))
	}
	sum := got.Items[0].Summary
	// w.dep is live while w.dep2 is still queued -> worst status is deploying.
	if sum.ServiceCount != 2 || sum.WorstStatus != "deploying" || !sum.Deploying || sum.PreviewCount != 1 || sum.ProdURL != "https://shop.example.com" {
		t.Fatalf("unexpected mixed project summary: %+v", sum)
	}

	if err := os.UpdateDeploymentStatus(ctx, w.dep2, core.DeployQueued, core.DeployLive, "", h.s.now()); err != nil {
		t.Fatal(err)
	}
	got = list[projectWithSummary]{}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects?include=summary", nil, &got)
	sum = got.Items[0].Summary
	if sum.ServiceCount != 2 || sum.WorstStatus != "live" || sum.Deploying || sum.PreviewCount != 1 || sum.ProdURL != "https://shop.example.com" {
		t.Fatalf("unexpected live project summary: %+v", sum)
	}

	// A newer scale deployment (TriggerScale -> superseded) must not override the live status.
	scaleDep := &core.Deployment{
		ServiceID:     w.svc,
		EnvironmentID: w.prod,
		Trigger:       core.TriggerScale,
		Status:        core.DeploySuperseded,
		CreatedAt:     h.s.now().Add(time.Second),
	}
	if err := os.CreateDeployment(ctx, scaleDep); err != nil {
		t.Fatal(err)
	}
	got = list[projectWithSummary]{}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/projects?include=summary", nil, &got)
	sum = got.Items[0].Summary
	if sum.WorstStatus != "live" || sum.Deploying {
		t.Fatalf("scale event masked live summary: %+v", sum)
	}

	var nav struct {
		PendingApprovals int  `json:"pending_approvals"`
		FiringAlerts     int  `json:"firing_alerts"`
		NodeWarnings     int  `json:"node_warnings"`
		UpdateAvailable  bool `json:"update_available"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/nav-summary", nil, &nav)
	if nav.PendingApprovals != 0 || nav.FiringAlerts != 0 {
		t.Fatalf("unexpected nav summary: %+v", nav)
	}
}

func TestGetServiceIncludeStatusProjectEnvs(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	var got struct {
		ID                  string             `json:"id"`
		Environments        []envStatus        `json:"environments"`
		Project             *core.Project      `json:"project"`
		ProjectEnvironments []core.Environment `json:"project_environments"`
	}
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"?include=status,project,environments", nil, &got)
	if got.ID != w.svc || got.Project == nil || got.Project.ID != w.project || len(got.ProjectEnvironments) != 2 || len(got.Environments) != 2 {
		t.Fatalf("unexpected service detail include response: %+v", got)
	}
}

func TestBuildLogImmutableETagAndGzipCompression(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	os := h.db.Org(w.orgA)
	bigLog := []byte(strings.Repeat("step building bundle output line 0123456789\n", 80))
	if err := os.AppendBuildLog(ctx, w.dep, bigLog); err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateDeploymentStatus(ctx, w.dep, core.DeployQueued, core.DeployLive, "", h.s.now()); err != nil {
		t.Fatal(err)
	}

	baseURL, err := url.Parse(h.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	cookies := w.owner.hc.Jar.Cookies(baseURL)

	// Request with Accept-Encoding: gzip verifies selective compression + immutable ETag.
	req := httptest.NewRequest("GET", apiPrefix+"/orgs/"+w.orgA+"/deployments/"+w.dep+"/build-log", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.srv.Config.Handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected gzip encoding, got %q", rec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("expected immutable Cache-Control, got %q", rec.Header().Get("Cache-Control"))
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag on terminal build log")
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(zr)
	_ = zr.Close()
	if err != nil || string(plain) != string(bigLog) {
		t.Fatalf("decompressed mismatch: len=%d err=%v", len(plain), err)
	}

	// Conditional 304 check.
	req304 := httptest.NewRequest("GET", apiPrefix+"/orgs/"+w.orgA+"/deployments/"+w.dep+"/build-log", nil)
	req304.Header.Set("If-None-Match", etag)
	for _, c := range cookies {
		req304.AddCookie(c)
	}
	rec304 := httptest.NewRecorder()
	h.srv.Config.Handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("expected 304, got %d", rec304.Code)
	}
}

func TestOrgEventsSSEAndBatchDeployments(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", h.srv.URL+apiPrefix+"/orgs/"+w.orgA+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := w.owner.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("sse status = %d", resp.StatusCode)
	}

	sc := bufio.NewScanner(resp.Body)
	readEvent := func() (string, string) {
		var ev, data string
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if ev != "" || data != "" {
					return ev, data
				}
				continue
			}
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				ev = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			}
		}
		return ev, data
	}

	ev, _ := readEvent()
	if ev != "ready" {
		t.Fatalf("first event = %q, want ready", ev)
	}

	// Trigger batch deployment and observe invalidate SSE event.
	var batchResp list[struct {
		ServiceID    string `json:"service_id"`
		DeploymentID string `json:"deployment_id"`
		Error        string `json:"error"`
	}]
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/deployments/batch", map[string]any{
		"items": []map[string]any{
			{"service_id": w.svc, "environment_id": w.prod},
		},
	}, &batchResp)
	if len(batchResp.Items) != 1 || batchResp.Items[0].DeploymentID == "" || batchResp.Items[0].Error != "" {
		t.Fatalf("unexpected batch response: %+v", batchResp)
	}

	ev, data := readEvent()
	if ev != "invalidate" {
		t.Fatalf("second event = %q, want invalidate", ev)
	}
	var gotEv orgEvent
	if err := json.Unmarshal([]byte(data), &gotEv); err != nil {
		t.Fatal(err)
	}
	if gotEv.Kind != "deployment" || gotEv.ProjectID != w.project || gotEv.ServiceID != w.svc {
		t.Fatalf("unexpected invalidate payload: %+v", gotEv)
	}
}

func TestBatchDeploymentsMatchesSingleCreateGuards(t *testing.T) {
	ctx := context.Background()

	h := newHarness(t)
	w := setupWorld(t, h)
	os := h.db.Org(w.orgA)

	// 1. Deploys == nil must return 503 unavailable just like single createDeployment.
	origDeploys := h.s.d.Deploys
	h.s.d.Deploys = nil
	resp := w.owner.do("POST", "/orgs/"+w.orgA+"/deployments/batch", map[string]any{
		"items": []map[string]any{{"service_id": w.svc, "environment_id": w.prod}},
	})
	h.s.d.Deploys = origDeploys
	if resp.status != http.StatusServiceUnavailable {
		t.Fatalf("batch with nil deploys status = %d, want 503 body=%s", resp.status, resp.body)
	}

	// 2. Create paused service, upload-only static site, and inline Worker service with saved doc.
	pausedSvc := &core.Service{
		ProjectID: w.project,
		Slug:      "paused-api",
		Name:      "Paused API",
		Source:    core.Source{Type: core.SourceImage, Image: "nginx:1.27"},
		Port:      80,
		Paused:    true,
	}
	pausedSvc.Defaults()
	if err := os.CreateService(ctx, pausedSvc); err != nil {
		t.Fatal(err)
	}
	if err := os.SetServicePaused(ctx, pausedSvc.ID, h.s.now()); err != nil {
		t.Fatal(err)
	}

	uploadStatic := &core.Service{
		ProjectID: w.project,
		Slug:      "upload-site",
		Name:      "Upload Site",
		Kind:      core.ServiceKindStatic,
		Source:    core.Source{Type: core.SourceStatic},
	}
	uploadStatic.Defaults()
	if err := os.CreateService(ctx, uploadStatic); err != nil {
		t.Fatal(err)
	}

	workerSvc := &core.Service{
		ProjectID: w.project,
		Slug:      "edge-worker",
		Name:      "Edge Worker",
		Source:    core.Source{Type: core.SourceWorker},
	}
	workerSvc.Defaults()
	if err := os.CreateService(ctx, workerSvc); err != nil {
		t.Fatal(err)
	}
	doc := &store.WorkerDocument{
		OrgID:     w.orgA,
		ProjectID: w.project,
		ServiceID: workerSvc.ID,
		Revision:  "rev_pinned_abc123",
		Files:     []store.WorkerFile{{Path: "src/index.ts", Content: "export default { fetch() { return new Response('ok') } }"}},
		CreatedAt: h.s.now(),
	}
	if err := os.PutWorkerDocument(ctx, doc, ""); err != nil {
		t.Fatal(err)
	}

	var batchResp list[struct {
		ServiceID    string `json:"service_id"`
		DeploymentID string `json:"deployment_id"`
		Error        string `json:"error"`
	}]
	w.owner.must(200, "POST", "/orgs/"+w.orgA+"/deployments/batch", map[string]any{
		"items": []map[string]any{
			{"service_id": pausedSvc.ID, "environment_id": w.prod},
			{"service_id": uploadStatic.ID, "environment_id": w.prod},
			{"service_id": workerSvc.ID, "environment_id": w.prod},
		},
	}, &batchResp)
	if len(batchResp.Items) != 3 {
		t.Fatalf("items = %d, want 3", len(batchResp.Items))
	}
	if batchResp.Items[0].DeploymentID != "" || !strings.Contains(strings.ToLower(batchResp.Items[0].Error), "paused") {
		t.Fatalf("paused service should fail: %+v", batchResp.Items[0])
	}
	if batchResp.Items[1].DeploymentID != "" || !strings.Contains(batchResp.Items[1].Error, "static site has no Git repository") {
		t.Fatalf("upload static service should fail: %+v", batchResp.Items[1])
	}
	if batchResp.Items[2].DeploymentID == "" || batchResp.Items[2].Error != "" {
		t.Fatalf("worker service should succeed: %+v", batchResp.Items[2])
	}
	workerDep, err := os.Deployment(ctx, batchResp.Items[2].DeploymentID)
	if err != nil {
		t.Fatal(err)
	}
	if workerDep.CommitSHA != "rev_pinned_abc123" {
		t.Fatalf("worker deployment CommitSHA = %q, want rev_pinned_abc123", workerDep.CommitSHA)
	}

	// 3. Per-project authorization: user with eng on project A and viewer on project B
	// passes route-level requireNonViewer, but batch must block project B as viewer.
	var projB struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Billing"}, &projB)
	var svcB core.Service
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects/"+projB.Project.ID+"/services", map[string]any{
		"name": "billing-api", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80,
	}, &svcB)

	mixedUser := h.createUser("mixed@example.com", "mixed password long")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]any{
		"email":        "mixed@example.com",
		"role":         "viewer",
		"access_scope": "selected_projects",
	}, nil)
	if err := os.PutProjectMembership(ctx, &core.ProjectMembership{ProjectID: w.project, UserID: mixedUser.ID, Role: core.RoleEng}); err != nil {
		t.Fatal(err)
	}
	if err := os.PutProjectMembership(ctx, &core.ProjectMembership{ProjectID: projB.Project.ID, UserID: mixedUser.ID, Role: core.RoleViewer}); err != nil {
		t.Fatal(err)
	}
	mixed := h.login("mixed@example.com", "mixed password long")
	batchResp.Items = nil
	mixed.must(200, "POST", "/orgs/"+w.orgA+"/deployments/batch", map[string]any{
		"items": []map[string]any{
			{"service_id": w.svc, "environment_id": w.prod},
			{"service_id": svcB.ID, "environment_id": projB.Env.ID},
		},
	}, &batchResp)
	if len(batchResp.Items) != 2 {
		t.Fatalf("mixed items = %d, want 2", len(batchResp.Items))
	}
	if batchResp.Items[0].DeploymentID == "" || batchResp.Items[0].Error != "" {
		t.Fatalf("project A (eng) should deploy: %+v", batchResp.Items[0])
	}
	if batchResp.Items[1].DeploymentID != "" || !strings.Contains(strings.ToLower(batchResp.Items[1].Error), "viewer") {
		t.Fatalf("project B (viewer) must be forbidden: %+v", batchResp.Items[1])
	}
}

type fakeUpdatesAvailable struct{}

func (fakeUpdatesAvailable) Status(context.Context) updates.Status {
	return updates.Status{Available: true, Latest: "v9.9.9"}
}
func (fakeUpdatesAvailable) Check(context.Context) updates.Status {
	return updates.Status{Available: true, Latest: "v9.9.9"}
}
func (fakeUpdatesAvailable) UpdateSettings(context.Context, updates.SettingsPatch, string) (updates.Status, error) {
	return updates.Status{}, nil
}
func (fakeUpdatesAvailable) StartUpgrade(context.Context, string, bool, string) error { return nil }
func (fakeUpdatesAvailable) StartAgents(context.Context, []string, string) error      { return nil }

type failingAlertsStub struct{ Alerts }

func (failingAlertsStub) Incidents(context.Context, string, string, int, time.Time, string) ([]alerts.Incident, error) {
	return nil, errors.New("simulated alert store failure")
}

type failingProjectStore struct {
	store.Store
	failProject bool
}

type failingProjectOrgStore struct {
	store.OrgStore
	failProject bool
}

func (s failingProjectStore) Org(orgID string) store.OrgStore {
	return failingProjectOrgStore{OrgStore: s.Store.Org(orgID), failProject: s.failProject}
}

func (o failingProjectOrgStore) Project(ctx context.Context, id string) (*core.Project, error) {
	if o.failProject {
		return nil, errors.New("simulated project store failure")
	}
	return o.OrgStore.Project(ctx, id)
}

func TestCombinedEndpointsPreserveBearerScopesAndHandleStoreErrors(t *testing.T) {
	ctx := context.Background()
	h, op := oauthHarness(t)
	h.s.d.Updates = fakeUpdatesAvailable{}
	w := setupWorld(t, h)

	ownerUser, err := h.db.System().UserByEmail(ctx, "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.db.System().UpsertNode(ctx, &core.Node{
		ID:         "nod_offline1",
		Name:       "offline-node",
		Status:     core.NodeOffline,
		CertSerial: "ser_offline1",
	}); err != nil {
		t.Fatal(err)
	}

	type navOut struct {
		PendingApprovals int  `json:"pending_approvals"`
		FiringAlerts     int  `json:"firing_alerts"`
		NodeWarnings     int  `json:"node_warnings"`
		UpdateAvailable  bool `json:"update_available"`
	}

	// Cookie session for platform admin sees platform node warnings + update available.
	var nav navOut
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/nav-summary", nil, &nav)
	if nav.NodeWarnings != 1 || !nav.UpdateAvailable {
		t.Fatalf("cookie platform admin nav-summary = %+v, want NodeWarnings=1 UpdateAvailable=true", nav)
	}

	// Bearer token for platform admin with ONLY org:read must NOT leak platform node/update data.
	orgOnlyTok, _ := mintGrantToken(t, h, ownerUser.ID, "", []string{w.orgA}, []string{oauth.ScopeOrgRead})
	orgOnly := h.client()
	orgOnly.bearer = orgOnlyTok
	nav = navOut{}
	orgOnly.must(200, "GET", "/orgs/"+w.orgA+"/nav-summary", nil, &nav)
	if nav.NodeWarnings != 0 || nav.UpdateAvailable {
		t.Fatalf("org:read bearer leaked platform nav data: %+v", nav)
	}

	// Bearer token WITH active high-risk platform:admin sees platform nav data.
	platClient := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeOrgRead, oauth.ScopePlatformAdmin)
	nav = navOut{}
	platClient.must(200, "GET", "/orgs/"+w.orgA+"/nav-summary", nil, &nav)
	if nav.NodeWarnings != 1 || !nav.UpdateAvailable {
		t.Fatalf("platform:admin bearer nav-summary = %+v, want NodeWarnings=1 UpdateAvailable=true", nav)
	}

	// SSE with org:read-only bearer must filter out node (platform:admin) and deployment (services:read) events,
	// while still delivering alert (org:read) events.
	sseCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(sseCtx, "GET", h.srv.URL+apiPrefix+"/orgs/"+w.orgA+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+orgOnlyTok)
	req.Header.Set("Accept", "text/event-stream")
	sseResp, err := orgOnly.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != 200 {
		t.Fatalf("sse bearer status = %d", sseResp.StatusCode)
	}
	sc := bufio.NewScanner(sseResp.Body)
	readSSE := func() (string, string) {
		var ev, data string
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if ev != "" || data != "" {
					return ev, data
				}
				continue
			}
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				ev = v
			} else if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			}
		}
		return ev, data
	}
	if ev, _ := readSSE(); ev != "ready" {
		t.Fatalf("sse first event = %q, want ready", ev)
	}
	h.s.emitOrgEvent(w.orgA, orgEvent{Kind: "node"})
	h.s.emitOrgEvent(w.orgA, orgEvent{Kind: "deployment", ProjectID: w.project, ServiceID: w.svc})
	h.s.emitOrgEvent(w.orgA, orgEvent{Kind: "alert", ProjectID: w.project})
	ev, data := readSSE()
	if ev != "invalidate" {
		t.Fatalf("sse second event = %q, want invalidate", ev)
	}
	var gotEv orgEvent
	if err := json.Unmarshal([]byte(data), &gotEv); err != nil {
		t.Fatal(err)
	}
	if gotEv.Kind != "alert" {
		t.Fatalf("org:read bearer received unauthorized SSE event: %+v", gotEv)
	}

	// Service expansions (?include=project / ?include=environments) require projects:read.
	svcOnlyTok, _ := mintGrantToken(t, h, ownerUser.ID, "", []string{w.orgA}, []string{oauth.ScopeServicesRead})
	svcOnly := h.client()
	svcOnly.bearer = svcOnlyTok
	if r := svcOnly.do("GET", "/orgs/"+w.orgA+"/services/"+w.svc+"?include=project", nil); r.status != http.StatusForbidden {
		t.Fatalf("services:read bearer with include=project status = %d, want 403 body=%s", r.status, r.body)
	}
	if r := svcOnly.do("GET", "/orgs/"+w.orgA+"/services/"+w.svc+"?include=environments", nil); r.status != http.StatusForbidden {
		t.Fatalf("services:read bearer with include=environments status = %d, want 403 body=%s", r.status, r.body)
	}
	svcOnly.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"?include=status", nil, nil)

	bothTok, _ := mintGrantToken(t, h, ownerUser.ID, "", []string{w.orgA}, []string{oauth.ScopeServicesRead, oauth.ScopeProjectsRead})
	both := h.client()
	both.bearer = bothTok
	both.must(200, "GET", "/orgs/"+w.orgA+"/services/"+w.svc+"?include=status,project,environments", nil, nil)

	// Projects summary (?include=summary) requires services:read.
	projOnlyTok, _ := mintGrantToken(t, h, ownerUser.ID, "", []string{w.orgA}, []string{oauth.ScopeProjectsRead})
	projOnly := h.client()
	projOnly.bearer = projOnlyTok
	if r := projOnly.do("GET", "/orgs/"+w.orgA+"/projects?include=summary", nil); r.status != http.StatusForbidden {
		t.Fatalf("projects:read bearer with include=summary status = %d, want 403 body=%s", r.status, r.body)
	}
	both.must(200, "GET", "/orgs/"+w.orgA+"/projects?include=summary", nil, nil)

	// Storage errors must propagate instead of returning silent partial 200s.
	origAlerts := h.s.d.Alerts
	h.s.d.Alerts = failingAlertsStub{Alerts: origAlerts}
	if r := w.owner.do("GET", "/orgs/"+w.orgA+"/nav-summary", nil); r.status != http.StatusInternalServerError {
		t.Fatalf("nav-summary alert store failure status = %d, want 500 body=%s", r.status, r.body)
	}
	h.s.d.Alerts = origAlerts

	origStore := h.s.d.Store
	h.s.d.Store = failingProjectStore{Store: origStore, failProject: true}
	if r := w.owner.do("GET", "/orgs/"+w.orgA+"/services/"+w.svc+"?include=project", nil); r.status != http.StatusInternalServerError {
		t.Fatalf("getService include=project store failure status = %d, want 500 body=%s", r.status, r.body)
	}
	h.s.d.Store = origStore
}
