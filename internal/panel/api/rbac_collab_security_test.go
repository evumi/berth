package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/uptime"
)

// TestSharedDBLinkCrossProjectAndConsumerLeak covers P0-2:
// cross-project addLink/deleteLink authz and databaseView consumer ID filtering.
func TestSharedDBLinkCrossProjectAndConsumerLeak(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	o := "/orgs/" + w.orgA

	// Create Project B + service B.
	var projBResp struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", o+"/projects", map[string]any{"name": "Beta"}, &projBResp)
	projB := projBResp.Project
	var svcB core.Service
	w.owner.must(201, "POST", o+"/projects/"+projB.ID+"/services", map[string]any{
		"name": "svc-b", "source": map[string]any{"type": "image", "image": "nginx:1.25"},
	}, &svcB)

	// Create a shared Redis DB in Project A (like TestOrgShareAPI).
	dbA := createDatabase(t, w.owner, o+"/projects/"+w.project+"/services", "redis-shared", "redis")
	w.owner.must(200, "PUT", o+"/services/"+dbA.ID+"/org-share", map[string]any{"shared": true}, nil)

	// User 1: selected_projects member granted eng ONLY on Project A.
	uScoped := h.createUser("scoped_db@example.com", "scoped db pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{
		"email": uScoped.Email, "role": "eng", "access_scope": "selected_projects",
	}, nil)
	w.owner.must(200, "PUT", o+"/projects/"+w.project+"/members/"+uScoped.ID, map[string]any{"role": "eng"}, nil)
	scoped := h.login(uScoped.Email, "scoped db pass")

	// User 2: all_projects member with eng on Project A, downgraded to viewer on Project B.
	uDown := h.createUser("down_db@example.com", "down db pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": uDown.Email, "role": "eng"}, nil)
	w.owner.must(200, "PUT", o+"/projects/"+projB.ID+"/members/"+uDown.ID, map[string]any{"role": "viewer"}, nil)
	down := h.login(uDown.Email, "down db pass")

	// 1. Scoped user cannot link unauthorized Project B service (404, not 200 or 403).
	if r := scoped.do("POST", o+"/services/"+dbA.ID+"/links", map[string]any{"service_id": svcB.ID}); r.status != 404 {
		t.Fatalf("scoped cross-project addLink: got %d (%s), want 404", r.status, r.body)
	}
	// 2. Downgraded viewer on Project B cannot mutate Project B via addLink (403).
	if r := down.do("POST", o+"/services/"+dbA.ID+"/links", map[string]any{"service_id": svcB.ID}); r.status != 403 {
		t.Fatalf("downgraded viewer addLink to Project B: got %d (%s), want 403", r.status, r.body)
	}

	// Owner links svcB to dbA.
	w.owner.must(200, "POST", o+"/services/"+dbA.ID+"/links", map[string]any{"service_id": svcB.ID}, nil)

	// 3. databaseView as scoped user must NEVER leak svcB in link_to or shared_consumers!
	var view databaseView
	scoped.must(200, "GET", o+"/services/"+dbA.ID+"/links", nil, &view)
	if slices.Contains(view.LinkTo, svcB.ID) {
		t.Fatalf("databaseView leaked unauthorized consumer %s in LinkTo: %+v", svcB.ID, view.LinkTo)
	}
	for _, c := range view.SharedConsumers {
		if c.ServiceID == svcB.ID {
			t.Fatalf("databaseView leaked unauthorized consumer %s in SharedConsumers: %+v", svcB.ID, view.SharedConsumers)
		}
	}

	// 4. Scoped user gets 404 on deleteLink targeting svcB; downgraded Project B viewer gets 403.
	if r := scoped.do("DELETE", o+"/services/"+dbA.ID+"/links/"+svcB.ID, nil); r.status != 404 {
		t.Fatalf("scoped deleteLink on unauthorized consumer: got %d, want 404", r.status)
	}
	if r := down.do("DELETE", o+"/services/"+dbA.ID+"/links/"+svcB.ID, nil); r.status != 403 {
		t.Fatalf("downgraded viewer deleteLink on Project B consumer: got %d, want 403", r.status)
	}
	// Verify owner's link is still intact.
	links, err := h.db.Org(w.orgA).ServiceLinks(ctx, dbA.ID)
	must(t, err)
	if len(links) != 1 || links[0].ServiceID != svcB.ID {
		t.Fatalf("expected link to remain intact, got %+v", links)
	}
}

// TestProjectRoleOnExternalIngressAndDBImport covers P0-3:
// project-level elevation (org viewer + project eng/admin) and downgrade (org eng + project viewer).
func TestProjectRoleOnExternalIngressAndDBImport(t *testing.T) {
	h, w, _ := p2Harness(t)
	o := "/orgs/" + w.orgA
	pg := createDatabase(t, w.owner, o+"/projects/"+w.project+"/services", "pg-p03", "postgres")

	// Elevated user: org viewer + project eng.
	uElev := h.createUser("elev_ing@example.com", "elev ing pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": uElev.Email, "role": "viewer"}, nil)
	w.owner.must(200, "PUT", o+"/projects/"+w.project+"/members/"+uElev.ID, map[string]any{"role": "eng"}, nil)
	elev := h.login(uElev.Email, "elev ing pass")

	// Downgraded user: org eng + project viewer.
	uDown := h.createUser("down_ing@example.com", "down ing pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": uDown.Email, "role": "eng"}, nil)
	w.owner.must(200, "PUT", o+"/projects/"+w.project+"/members/"+uDown.ID, map[string]any{"role": "viewer"}, nil)
	down := h.login(uDown.Email, "down ing pass")

	ingPath := o + "/services/" + pg.ID + "/external-access/ingress"
	impPath := o + "/services/" + pg.ID + "/imports"

	// Elevated project eng is allowed (GET ingress -> 200; PUT ingress -> 409 because external access is off, NOT 403; GET imports -> 503 because importer unattached, NOT 403).
	elev.must(200, "GET", ingPath, nil, nil)
	if r := elev.do("PUT", ingPath, map[string]any{"enabled": true, "nodes": []string{"n1"}}); r.status == 403 {
		t.Fatalf("elevated project eng blocked on PUT external-access/ingress: %d %s", r.status, r.body)
	}
	if r := elev.do("GET", impPath, nil); r.status == 403 {
		t.Fatalf("elevated project eng blocked on GET imports: %d %s", r.status, r.body)
	}

	// Downgraded project viewer is blocked (403) on both GET/PUT ingress and GET imports.
	down.must(403, "GET", ingPath, nil, nil)
	down.must(403, "PUT", ingPath, map[string]any{"enabled": false}, nil)
	down.must(403, "GET", impPath, nil, nil)
}

// TestSelectedProjectsMonitorScopeEscapeAndOrgWideQuota covers P0-4:
// detaching project monitor into org-wide monitor, 404 on org-wide monitor, and org-wide quota enforcement.
func TestSelectedProjectsMonitorScopeEscapeAndOrgWideQuota(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	o := "/orgs/" + w.orgA

	// Create Project B + hidden service, then cap org MaxServices at the exact current total.
	var projBResp struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", o+"/projects", map[string]any{"name": "HiddenProj"}, &projBResp)
	projB := projBResp.Project
	w.owner.must(201, "POST", o+"/projects/"+projB.ID+"/services", map[string]any{
		"name": "hidden-svc", "source": map[string]any{"type": "image", "image": "nginx:1.25"},
	}, nil)
	var quotaNow quotaView
	w.owner.must(200, "GET", o+"/quota", nil, &quotaNow)
	maxSvcs := quotaNow.Usage.Services
	must(t, h.db.Org(w.orgA).UpdateOrg(ctx, store.OrgUpdate{MaxServices: &maxSvcs}))

	// Selected-projects user granted eng ONLY on Project A.
	uScoped := h.createUser("scoped_p04@example.com", "scoped p04 pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{
		"email": uScoped.Email, "role": "eng", "access_scope": "selected_projects",
	}, nil)
	w.owner.must(200, "PUT", o+"/projects/"+w.project+"/members/"+uScoped.ID, map[string]any{"role": "eng"}, nil)
	scoped := h.login(uScoped.Email, "scoped p04 pass")

	// 1. Org-wide quota must account for HiddenProj's service: creating a 3rd service in Project A fails with quota!
	if r := scoped.do("POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "over-quota-svc", "source": map[string]any{"type": "image", "image": "nginx:1.25"},
	}); r.status == 201 {
		t.Fatalf("selected_projects user bypassed org-wide MaxServices=2 quota!")
	}

	// 2. Owner creates an org-wide monitor (service_id == ""). Scoped user gets 404 on GET, PUT, and DELETE.
	var orgMon uptime.Monitor
	w.owner.must(201, "POST", o+"/uptime/monitors", map[string]any{
		"name": "Org Wide", "url": "https://example.com/health",
	}, &orgMon)
	scoped.must(404, "GET", o+"/uptime/monitors/"+orgMon.ID, nil, nil)
	scoped.must(404, "PATCH", o+"/uptime/monitors/"+orgMon.ID, map[string]any{"name": "Hijack"}, nil)
	scoped.must(404, "DELETE", o+"/uptime/monitors/"+orgMon.ID, nil, nil)

	// 3. Scoped user creates a project-scoped monitor on w.svc, then tries to detach it to org-wide (service_id: "").
	var svcMon uptime.Monitor
	scoped.must(201, "POST", o+"/uptime/monitors", map[string]any{
		"name": "Proj A Monitor", "url": "https://example.com/a", "service_id": w.svc, "environment_id": w.prod,
	}, &svcMon)
	scoped.must(403, "PATCH", o+"/uptime/monitors/"+svcMon.ID, map[string]any{
		"name": "Escaped Org Monitor", "url": "https://example.com/a", "service_id": "", "environment_id": "",
	}, nil)
}

// TestSilenceScopeFailClosedAndIncidentsPagination covers P0-5 (API) and P1-8.
func TestSilenceScopeFailClosedAndIncidentsPagination(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	o := "/orgs/" + w.orgA

	// Create Project B + service B + alert rule on service B.
	var projBResp struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", o+"/projects", map[string]any{"name": "ProjB"}, &projBResp)
	projB := projBResp.Project
	var svcB core.Service
	w.owner.must(201, "POST", o+"/projects/"+projB.ID+"/services", map[string]any{
		"name": "svc-b", "source": map[string]any{"type": "image", "image": "nginx:1.25"},
	}, &svcB)
	var ruleB alerts.Rule
	w.owner.must(201, "POST", o+"/alerts/rules", map[string]any{
		"kind": "cpu", "service_id": svcB.ID, "threshold": 80,
	}, &ruleB)

	// Selected-projects QA granted ONLY on Project A.
	uScoped := h.createUser("scoped_sil@example.com", "scoped sil pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{
		"email": uScoped.Email, "role": "qa", "access_scope": "selected_projects",
	}, nil)
	w.owner.must(200, "PUT", o+"/projects/"+w.project+"/members/"+uScoped.ID, map[string]any{"role": "qa"}, nil)
	scoped := h.login(uScoped.Email, "scoped sil pass")

	// P0-5: Creating a silence referencing Project B's rule_id must fail closed with 404 (never become org-wide!).
	ends := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	scoped.must(404, "POST", o+"/alert-silences", map[string]any{
		"rule_id": ruleB.ID, "reason": "attempt bypass", "ends_at": ends,
	}, nil)
	// Even passing own project_id alongside unauthorized rule_id must fail closed with 404.
	scoped.must(404, "POST", o+"/alert-silences", map[string]any{
		"project_id": w.project, "rule_id": ruleB.ID, "reason": "mismatched", "ends_at": ends,
	}, nil)

	// Owner creates a rule-scoped silence on ruleB; scoped user must get 404 on PATCH & DELETE.
	var silB alerts.SilenceView
	w.owner.must(201, "POST", o+"/alert-silences", map[string]any{
		"rule_id": ruleB.ID, "reason": "owner maint", "ends_at": ends,
	}, &silB)
	if silB.ProjectID != projB.ID {
		t.Fatalf("rule-scoped silence did not derive/persist ProjectID: got %q want %q", silB.ProjectID, projB.ID)
	}
	scoped.must(404, "PATCH", o+"/alert-silences/"+silB.ID, map[string]any{"reason": "tamper", "ends_at": ends}, nil)
	scoped.must(404, "DELETE", o+"/alert-silences/"+silB.ID, nil, nil)

	// P1-8: Seed 5 newer incidents in Project B and 2 older incidents in Project A; scoped user with limit=2 reaches BOTH Project A incidents!
	base := time.Now().UTC().Add(-time.Hour)
	os := h.db.Org(w.orgA)
	for i := 0; i < 2; i++ {
		must(t, os.PutAlertIncident(ctx, &store.AlertIncident{
			ID: fmt.Sprintf("inc_a_%d", i), RuleID: ruleB.ID, Kind: "cpu", State: store.IncidentFiring,
			ProjectID: w.project, ServiceID: w.svc, TargetKey: fmt.Sprintf("a:%d", i),
			TargetName: "proj A", StartedAt: base.Add(time.Duration(i) * time.Minute),
		}))
	}
	for i := 0; i < 5; i++ {
		must(t, os.PutAlertIncident(ctx, &store.AlertIncident{
			ID: fmt.Sprintf("inc_b_%d", i), RuleID: ruleB.ID, Kind: "cpu", State: store.IncidentFiring,
			ProjectID: projB.ID, ServiceID: svcB.ID, TargetKey: fmt.Sprintf("b:%d", i),
			TargetName: "proj B", StartedAt: base.Add(time.Duration(10+i) * time.Minute),
		}))
	}
	var page1 list[alerts.Incident]
	scoped.must(200, "GET", o+"/alerts/incidents?limit=2", nil, &page1)
	if len(page1.Items) != 2 {
		t.Fatalf("expected scoped user to reach 2 older Project A incidents past 5 newer Project B ones, got %d: %+v", len(page1.Items), page1.Items)
	}
	for _, inc := range page1.Items {
		if inc.ProjectID != w.project {
			t.Fatalf("leaked unauthorized incident: %+v", inc)
		}
	}
}

// TestOrgWideLeaksApproveEnvFallbackAndP2Guards covers P0-6, P0-7, P2-20, P2-21, P2-25, and P2-26.
func TestOrgWideLeaksApproveEnvFallbackAndP2Guards(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	o := "/orgs/" + w.orgA

	var projBResp struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", o+"/projects", map[string]any{"name": "SecretB"}, &projBResp)
	projB := projBResp.Project
	dbB := createDatabase(t, w.owner, o+"/projects/"+projB.ID+"/services", "pg-secret-b", "postgres")
	var svcB core.Service
	w.owner.must(201, "POST", o+"/projects/"+projB.ID+"/services", map[string]any{
		"name": "app-secret-b", "source": map[string]any{"type": "image", "image": "nginx:1.25"},
	}, &svcB)

	// Selected-projects eng on Project A only.
	uScoped := h.createUser("scoped_p06@example.com", "scoped p06 pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{
		"email": uScoped.Email, "role": "eng", "access_scope": "selected_projects",
	}, nil)
	w.owner.must(200, "PUT", o+"/projects/"+w.project+"/members/"+uScoped.ID, map[string]any{"role": "eng"}, nil)
	scoped := h.login(uScoped.Email, "scoped p06 pass")

	// P0-6a: org-wide analytics providers, analytics connections, and legacy project HTTPS blocked with 403.
	scoped.must(403, "GET", o+"/analytics/providers", nil, nil)
	scoped.must(403, "GET", o+"/analytics/connections", nil, nil)
	scoped.must(403, "GET", o+"/projects/"+w.project+"/https", nil, nil)

	// P0-6b: inheritedVariables strips unauthorized ProjectIDs and ServiceIDs for selected_projects members.
	w.owner.must(201, "POST", o+"/org-variables", map[string]any{
		"key": "SHARED_KEY", "value": "val1234", "scope": "selected",
		"project_ids": []string{w.project, projB.ID},
		"service_ids": []string{w.svc, svcB.ID},
	}, nil)
	var inherited list[struct {
		Key        string   `json:"key"`
		ProjectIDs []string `json:"project_ids"`
		ServiceIDs []string `json:"service_ids"`
	}]
	scoped.must(200, "GET", o+"/services/"+w.svc+"/inherited-variables", nil, &inherited)
	if len(inherited.Items) != 1 {
		t.Fatalf("expected 1 inherited var, got %+v", inherited.Items)
	}
	if slices.Contains(inherited.Items[0].ProjectIDs, projB.ID) || slices.Contains(inherited.Items[0].ServiceIDs, svcB.ID) {
		t.Fatalf("inheritedVariables leaked unauthorized project/service IDs: %+v", inherited.Items[0])
	}

	// P0-6c: installTemplate validates databases.<prefix>.service_id through scopedOrg (404 on dbB).
	scoped.must(404, "POST", o+"/projects/"+w.project+"/templates/umami", map[string]any{
		"databases": map[string]any{"DATABASE": map[string]any{"mode": "existing", "service_id": dbB.ID}},
	}, nil)

	// P0-7: approvePreview when Previews == nil falls back to approveEnvironment which MUST check checkEnvWrite!
	h.s.d.Previews = nil
	pendingPrev := &core.Environment{
		ID: "env_pending_p07", ProjectID: w.project, Kind: core.EnvPreview,
		Name: "pr-99", Status: core.EnvPending, Branch: "fork-pr", CreatedAt: time.Now(),
	}
	must(t, h.db.Org(w.orgA).CreateEnvironment(ctx, pendingPrev))
	uViewer := h.createUser("viewer_p07@example.com", "viewer p07 pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": uViewer.Email, "role": "viewer"}, nil)
	viewer := h.login(uViewer.Email, "viewer p07 pass")
	uQA := h.createUser("qa_p07@example.com", "qa p07 pass")
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": uQA.Email, "role": "qa"}, nil)
	qa := h.login(uQA.Email, "qa p07 pass")

	// Viewer cannot approve pending preview (403); QA CAN approve preview (200).
	viewer.must(403, "POST", o+"/environments/"+pendingPrev.ID+"/approve", nil, nil)
	qa.must(200, "POST", o+"/environments/"+pendingPrev.ID+"/approve", nil, nil)

	// P2-25: putProjectMember rejects creating project overrides for org owner (422).
	ownUser, err := h.db.System().UserByEmail(ctx, "owner@example.com")
	must(t, err)
	w.owner.must(422, "PUT", o+"/projects/"+w.project+"/members/"+ownUser.ID, map[string]any{"role": "viewer"}, nil)

	// P2-26: canConnect rejects selected_projects eng even though role is eng.
	scoped.must(403, "POST", o+"/github/connect", map[string]any{}, nil)
	{
		var authErr error
		m, err := h.db.System().Membership(ctx, w.orgA, uScoped.ID)
		must(t, err)
		if m.AccessScope != core.ScopeSelectedProjects {
			t.Fatalf("expected selected_projects scope, got %q", m.AccessScope)
		}
		r2 := httptest.NewRequest("GET", "/", nil)
		r2.AddCookie(scoped.sessionCookie(t))
		var ran bool
		h.s.mw.LoadUser(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			ran = true
			authErr = h.s.canConnect(r)(r.Context(), w.orgA)
		})).ServeHTTP(httptest.NewRecorder(), r2)
		if !ran || authErr == nil {
			t.Fatalf("expected canConnect to reject selected_projects member, ran=%v err=%v", ran, authErr)
		}
	}

	// P2-21: denied deploy (QA deploying production) must NOT create a generated domain!
	var freshSvc core.Service
	w.owner.must(201, "POST", o+"/projects/"+w.project+"/services", map[string]any{
		"name": "nodomain-svc", "source": map[string]any{"type": "image", "image": "nginx:1.25"},
	}, &freshSvc)
	h.s.d.BaseDomain = "apps.example.com"
	h.s.d.Deploys = &fakeDeploys{}
	qa.must(403, "POST", o+"/services/"+freshSvc.ID+"/deployments", map[string]any{"environment_id": w.prod}, nil)
	doms, err := h.db.Org(w.orgA).Domains(ctx, freshSvc.ID, w.prod)
	must(t, err)
	if len(doms) != 0 {
		t.Fatalf("denied QA production deploy created generated domains: %+v", doms)
	}

	// P2-20: invitationMailFor renders QA role & selected_projects wording in both languages.
	msg := invitationMailFor("Alice", "Acme", core.RoleQA, core.ScopeSelectedProjects, "https://panel.example.com/invite")
	if !strings.Contains(msg.Blocks[0].Text, "QA") || !strings.Contains(msg.Blocks[0].Text, "所授权的项目") {
		t.Fatalf("zh QA scoped invite wording unexpected: %q", msg.Blocks[0].Text)
	}
	if !strings.Contains(msg.English.Blocks[0].Text, "QA engineer") || !strings.Contains(msg.English.Blocks[0].Text, "granted access to") {
		t.Fatalf("en QA scoped invite wording unexpected: %q", msg.English.Blocks[0].Text)
	}
}

func (c *client) sessionCookie(t *testing.T) *http.Cookie {
	t.Helper()
	u, err := url.Parse(c.h.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, ck := range c.hc.Jar.Cookies(u) {
		if ck.Name == auth.SessionCookie {
			return ck
		}
	}
	t.Fatal("missing session cookie")
	return nil
}

// TestConcurrentApproveAndRejectCAS covers P1-4:
// concurrent approve vs reject race strictly yields one 200 and one 409, with zero false notices.
func TestConcurrentApproveAndRejectCAS(t *testing.T) {
	rw := newReleaseWorld(t)
	o := rw.o

	// Add two distinct QA approvers.
	u1 := rw.h.createUser("appr1@example.com", "appr1 password")
	u2 := rw.h.createUser("appr2@example.com", "appr2 password")
	rw.w.owner.must(201, "POST", o+"/members", map[string]any{"email": u1.Email, "role": "qa"}, nil)
	rw.w.owner.must(201, "POST", o+"/members", map[string]any{"email": u2.Email, "role": "qa"}, nil)
	c1 := rw.h.login(u1.Email, "appr1 password")
	c2 := rw.h.login(u2.Email, "appr2 password")

	rw.put(t, rw.w.project, map[string]any{
		"deployer_roles":       []string{"owner", "eng"},
		"approver_roles":       []string{"owner", "qa"},
		"required_approvals":   1,
		"forbid_self_approval": true,
	})

	for round := 0; round < 8; round++ {
		depID := rw.held(t, rw.w.svc, rw.member2I)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var sApprove, sReject int
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			sApprove = c1.do("POST", o+"/deployments/"+depID+"/approve", nil).status
		}()
		go func() {
			defer wg.Done()
			<-start
			sReject = c2.do("POST", o+"/deployments/"+depID+"/reject", nil).status
		}()
		close(start)
		wg.Wait()

		if !((sApprove == 200 && sReject == 409) || (sApprove == 409 && sReject == 200)) {
			t.Fatalf("round %d: race statuses approve=%d reject=%d, want exactly one 200 and one 409", round, sApprove, sReject)
		}
		var depOut struct {
			Deployment core.Deployment `json:"deployment"`
		}
		rw.w.owner.must(200, "GET", o+"/deployments/"+depID, nil, &depOut)
		phases := rw.rel.phases(depID)
		if sApprove == 200 {
			if depOut.Deployment.Status != core.DeployQueued || depOut.Deployment.AwaitingApproval {
				t.Fatalf("round %d: approve won but dep=%+v", round, depOut.Deployment)
			}
			if !slices.Equal(phases, []string{"approved"}) {
				t.Fatalf("round %d: approve won but phases=%v", round, phases)
			}
		} else {
			if depOut.Deployment.Status != core.DeployCancelled || depOut.Deployment.AwaitingApproval {
				t.Fatalf("round %d: reject won but dep=%+v", round, depOut.Deployment)
			}
			if !slices.Equal(phases, []string{"rejected"}) {
				t.Fatalf("round %d: reject won but phases=%v (false approved notice!)", round, phases)
			}
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestChatOpsHardeningSlackEventsResponseURLAndFeishu covers P0-8, P1-11, and P2-22.
func TestChatOpsHardeningSlackEventsResponseURLAndFeishu(t *testing.T) {
	rw := newReleaseWorld(t)
	o := rw.o

	// Intercept Telegram API calls and Slack response_url callbacks.
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":10}}`))
	}))
	defer tgSrv.Close()
	rw.h.s.d.P2.Notify = notify.New(notify.Config{TelegramAPI: tgSrv.URL, AllowPrivate: true}, rw.h.db, rw.h.box)

	var slackRespMu sync.Mutex
	var slackRespURLs []string
	var slackRespBodies []map[string]any
	rw.h.s.chatSlackHTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		slackRespMu.Lock()
		slackRespURLs = append(slackRespURLs, req.URL.String())
		slackRespBodies = append(slackRespBodies, m)
		slackRespMu.Unlock()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Header: make(http.Header)}, nil
	})}

	// Create Project B + service B + release policy on both projects.
	var projBResp struct {
		Project core.Project `json:"project"`
	}
	rw.w.owner.must(201, "POST", o+"/projects", map[string]any{"name": "ProjB"}, &projBResp)
	projB := projBResp.Project
	envsB, err := rw.h.db.Org(rw.w.orgA).Environments(context.Background(), projB.ID)
	must(t, err)
	prodB := envsB[0].ID
	var svcB core.Service
	rw.w.owner.must(201, "POST", o+"/projects/"+projB.ID+"/services", map[string]any{
		"name": "svc-b", "source": map[string]any{"type": "image", "image": "nginx:1.25"},
	}, &svcB)
	qaUser := rw.h.createUser("qa_hard@example.com", "qa hard pass")
	rw.w.owner.must(201, "POST", o+"/members", map[string]any{"email": qaUser.Email, "role": "qa"}, nil)
	qa := rw.h.login(qaUser.Email, "qa hard pass")

	pol := map[string]any{
		"deployer_roles":       []string{"owner", "eng"},
		"approver_roles":       []string{"owner", "qa"},
		"required_approvals":   1,
		"forbid_self_approval": true,
	}
	rw.put(t, rw.w.project, pol)
	rw.put(t, projB.ID, pol)

	// Channels scoped ONLY to Project A!
	tgSecret := "tg_hard_secret_123456"
	slackSecret := "slack_hard_secret_123456"
	feishuSecret := "feishu_hard_secret_123456"
	var notifResp struct {
		Items []notify.ChannelView `json:"items"`
	}
	rw.w.owner.must(200, "PUT", o+"/notifications", map[string]any{
		"language": "en",
		"items": []map[string]any{
			{"kind": "telegram", "target": "777001", "bot_token": "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ", "signing_secret": tgSecret, "project_ids": []string{rw.w.project}},
			{"kind": "slack", "url": "https://hooks.slack.com/services/T1/B2/secret3333", "signing_secret": slackSecret, "project_ids": []string{rw.w.project}},
			{"kind": "feishu", "url": "https://open.feishu.cn/open-apis/bot/v2/hook/feishutoken999999", "signing_secret": feishuSecret, "project_ids": []string{rw.w.project}},
		},
	}, &notifResp)
	var tgID, slackID, feishuID string
	for _, ch := range notifResp.Items {
		switch ch.Kind {
		case "telegram":
			tgID = ch.ID
		case "slack":
			slackID = ch.ID
		case "feishu":
			feishuID = ch.ID
		}
	}

	postRaw := func(path string, headers map[string]string, body []byte) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest("POST", rw.h.srv.URL+"/api/v1"+path, bytes.NewReader(body))
		must(t, err)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		must(t, err)
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}
	signSlack := func(raw []byte, ct string) map[string]string {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		m := hmac.New(sha256.New, []byte(slackSecret))
		m.Write([]byte("v0:" + ts + ":"))
		m.Write(raw)
		return map[string]string{
			"Content-Type":              ct,
			"X-Slack-Request-Timestamp": ts,
			"X-Slack-Signature":         "v0=" + hex.EncodeToString(m.Sum(nil)),
		}
	}
	signFeishu := func(raw []byte, nonce string) map[string]string {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		sum := sha256.New()
		sum.Write([]byte(ts))
		sum.Write([]byte(nonce))
		sum.Write([]byte(feishuSecret))
		sum.Write(raw)
		return map[string]string{
			"Content-Type":             "application/json",
			"X-Lark-Request-Timestamp": ts,
			"X-Lark-Request-Nonce":     nonce,
			"X-Lark-Signature":         hex.EncodeToString(sum.Sum(nil)),
		}
	}

	tgPath := fmt.Sprintf("/notify-interactions/telegram/%s/%s", rw.w.orgA, tgID)
	slackPath := fmt.Sprintf("/notify-interactions/slack/%s/%s", rw.w.orgA, slackID)
	feishuPath := fmt.Sprintf("/notify-interactions/feishu/%s/%s", rw.w.orgA, feishuID)

	// 1. P2-22: Uniform 403 on unknown channel, provider mismatch, bad provider.
	for _, p := range []string{
		fmt.Sprintf("/notify-interactions/slack/%s/nch_does_not_exist", rw.w.orgA),
		fmt.Sprintf("/notify-interactions/slack/%s/%s", rw.w.orgA, tgID),
		fmt.Sprintf("/notify-interactions/unknown/%s/%s", rw.w.orgA, slackID),
	} {
		if code, _ := postRaw(p, nil, []byte(`{}`)); code != 403 {
			t.Fatalf("uniform 403 check for %s: got %d, want 403", p, code)
		}
	}

	// 2. P1-11: Slack url_verification + event_callback DM pairing + response_url delivery (and SSRF block).
	uvRaw := []byte(`{"type":"url_verification","challenge":"chal_xyz_123"}`)
	uvHdr := signSlack(uvRaw, "application/json")
	code, body := postRaw(slackPath, uvHdr, uvRaw)
	if code != 200 || !strings.Contains(string(body), `"chal_xyz_123"`) {
		t.Fatalf("slack url_verification failed: %d %s", code, body)
	}
	// P0-8: Replaying the exact same signed Slack request must return 403!
	if code, _ := postRaw(slackPath, uvHdr, uvRaw); code != 403 {
		t.Fatalf("slack replay check: got %d, want 403", code)
	}

	// Slack Events API DM pairing via event_callback.
	var slackPair struct{ Code string }
	qa.must(201, "POST", "/account/chat-identities/begin", map[string]any{"provider": "slack"}, &slackPair)
	evRaw, _ := json.Marshal(map[string]any{
		"type":    "event_callback",
		"team_id": "T_EV1",
		"event":   map[string]any{"type": "message", "user": "U_QA_EV", "text": "pair me " + slackPair.Code},
	})
	if code, body := postRaw(slackPath, signSlack(evRaw, "application/json"), evRaw); code != 200 || !strings.Contains(strings.ToLower(string(body)), "linked") {
		t.Fatalf("slack event_callback DM pairing failed: %d %s", code, body)
	}

	// P0-8: Channel scoped to Project A must reject approving a Project B deployment!
	depBObj := &core.Deployment{ServiceID: svcB.ID, EnvironmentID: prodB, Status: core.DeployQueued, Trigger: "manual", CreatedBy: rw.member2I}
	must(t, rw.h.db.Org(rw.w.orgA).CreateDeployment(context.Background(), depBObj))
	must(t, rw.h.db.Org(rw.w.orgA).SetDeploymentAwaiting(context.Background(), depBObj.ID, time.Now()))
	depB := depBObj.ID
	actBJSON, _ := json.Marshal(map[string]any{
		"type":         "block_actions",
		"team":         map[string]any{"id": "T_EV1"},
		"user":         map[string]any{"id": "U_QA_EV"},
		"response_url": "https://evil.example.com/steal", // invalid host must NOT be called!
		"actions":      []map[string]any{{"action_id": "berth_approve", "value": depB}},
	})
	actBForm := []byte(url.Values{"payload": {string(actBJSON)}}.Encode())
	if code, _ := postRaw(slackPath, signSlack(actBForm, "application/x-www-form-urlencoded"), actBForm); code != 200 {
		t.Fatalf("slack project-scope reject status=%d", code)
	}
	rw.h.s.chatSlackWG.Wait()
	slackRespMu.Lock()
	if len(slackRespURLs) != 0 {
		t.Fatalf("evil response_url should never be dialed, got %v", slackRespURLs)
	}
	slackRespMu.Unlock()
	var dBCheck struct{ Deployment core.Deployment }
	rw.w.owner.must(200, "GET", o+"/deployments/"+depB, nil, &dBCheck)
	if !dBCheck.Deployment.AwaitingApproval {
		t.Fatalf("Project A channel approved Project B deployment!")
	}

	// P1-11: Slack block_actions with valid https://hooks.slack.com/ response_url approves Project A and POSTs card!
	depA := rw.held(t, rw.w.svc, rw.member2I)
	validRespURL := "https://hooks.slack.com/actions/T_EV1/12345/secret"
	actAJSON, _ := json.Marshal(map[string]any{
		"type":         "block_actions",
		"team":         map[string]any{"id": "T_EV1"},
		"user":         map[string]any{"id": "U_QA_EV"},
		"response_url": validRespURL,
		"message":      map[string]any{"text": "Approval needed"},
		"actions":      []map[string]any{{"action_id": "berth_approve", "value": depA}},
	})
	actAForm := []byte(url.Values{"payload": {string(actAJSON)}}.Encode())
	if code, _ := postRaw(slackPath, signSlack(actAForm, "application/x-www-form-urlencoded"), actAForm); code != 200 {
		t.Fatalf("slack valid response_url approve status=%d", code)
	}
	rw.h.s.chatSlackWG.Wait()
	slackRespMu.Lock()
	if len(slackRespURLs) != 1 || slackRespURLs[0] != validRespURL || slackRespBodies[0]["replace_original"] != true {
		t.Fatalf("expected async POST to Slack response_url with replace_original=true, got urls=%v bodies=%+v", slackRespURLs, slackRespBodies)
	}
	slackRespMu.Unlock()

	// 3. P0-8: Telegram numeric chat ID verification + replay protection.
	var tgPair struct{ Code string }
	qa.must(201, "POST", "/account/chat-identities/begin", map[string]any{"provider": "telegram"}, &tgPair)
	tgPairRaw, _ := json.Marshal(map[string]any{
		"update_id": 9001,
		"message": map[string]any{
			"chat": map[string]any{"id": 777001},
			"from": map[string]any{"id": 444555, "username": "qa_tg"},
			"text": tgPair.Code,
		},
	})
	if code, _ := postRaw(tgPath, map[string]string{"X-Telegram-Bot-Api-Secret-Token": tgSecret}, tgPairRaw); code != 200 {
		t.Fatalf("telegram pair status=%d", code)
	}
	// Replay of update_id 9001 -> 403.
	if code, _ := postRaw(tgPath, map[string]string{"X-Telegram-Bot-Api-Secret-Token": tgSecret}, tgPairRaw); code != 403 {
		t.Fatalf("telegram update_id replay: got %d, want 403", code)
	}
	// Callback from wrong chat ID (999999 != 777001) must NOT approve depA2!
	depA2 := rw.held(t, rw.w.svc, rw.member2I)
	wrongChatRaw, _ := json.Marshal(map[string]any{
		"update_id": 9002,
		"callback_query": map[string]any{
			"id":   "cbq_wrong_chat",
			"from": map[string]any{"id": 444555},
			"data": "berth:approve:" + depA2,
			"message": map[string]any{
				"message_id": 10,
				"chat":       map[string]any{"id": 999999},
			},
		},
	})
	if code, _ := postRaw(tgPath, map[string]string{"X-Telegram-Bot-Api-Secret-Token": tgSecret}, wrongChatRaw); code != 200 {
		t.Fatalf("telegram wrong chat status=%d", code)
	}
	var dA2Check struct{ Deployment core.Deployment }
	rw.w.owner.must(200, "GET", o+"/deployments/"+depA2, nil, &dA2Check)
	if !dA2Check.Deployment.AwaitingApproval {
		t.Fatalf("telegram callback from mismatched chat_id approved deployment!")
	}

	// 4. P0-8: Feishu empty nonce rejected (403); empty open_id must NOT consume valid pairing code;
	// im.message.receive_v1 event.sender.sender_id.open_id pairs cleanly; replay rejected (403).
	var fPair struct{ Code string }
	qa.must(201, "POST", "/account/chat-identities/begin", map[string]any{"provider": "feishu"}, &fPair)
	if code, _ := postRaw(feishuPath, signFeishu([]byte(`{}`), ""), []byte(`{}`)); code != 403 {
		t.Fatalf("feishu empty nonce should be rejected 403, got %d", code)
	}
	// Message with missing open_id must NOT burn fPair.Code!
	fNoUserRaw, _ := json.Marshal(map[string]any{
		"header": map[string]any{"tenant_key": "tk_f1"},
		"event":  map[string]any{"message": map[string]any{"content": fmt.Sprintf(`{"text":"%s"}`, fPair.Code)}},
	})
	if code, _ := postRaw(feishuPath, signFeishu(fNoUserRaw, "nonce_nouser"), fNoUserRaw); code != 200 {
		t.Fatalf("feishu missing open_id status=%d", code)
	}
	// Now real Feishu im.message.receive_v1 with event.sender.sender_id.open_id succeeds with the SAME code!
	fRecvRaw, _ := json.Marshal(map[string]any{
		"header": map[string]any{"tenant_key": "tk_f1"},
		"event": map[string]any{
			"sender":  map[string]any{"sender_id": map[string]any{"open_id": "ou_sender_real"}},
			"message": map[string]any{"content": fmt.Sprintf(`{"text":"%s"}`, fPair.Code)},
		},
	})
	fRecvHdr := signFeishu(fRecvRaw, "nonce_recv1")
	if code, body := postRaw(feishuPath, fRecvHdr, fRecvRaw); code != 200 || !strings.Contains(strings.ToLower(string(body)), "linked") {
		t.Fatalf("feishu im.message.receive_v1 pairing failed: %d %s", code, body)
	}
	// Replaying the exact same Feishu request returns 403!
	if code, _ := postRaw(feishuPath, fRecvHdr, fRecvRaw); code != 403 {
		t.Fatalf("feishu replay: got %d, want 403", code)
	}

	// 5. P0-8: Rate limits on beginChatIdentityPairing (429) and redeemChatPairing brute-force.
	var hit429 bool
	for i := 0; i < 15; i++ {
		if r := rw.w.owner.do("POST", "/account/chat-identities/begin", map[string]any{"provider": "slack"}); r.status == 429 {
			hit429 = true
			break
		}
	}
	if !hit429 {
		t.Fatalf("expected beginChatIdentityPairing to rate limit with 429")
	}
	var hitRedeemLimit bool
	for i := 0; i < 8; i++ {
		bfRaw, _ := json.Marshal(map[string]any{
			"header": map[string]any{"tenant_key": "tk_f1"},
			"event": map[string]any{
				"sender":  map[string]any{"sender_id": map[string]any{"open_id": "ou_bruteforce"}},
				"message": map[string]any{"content": fmt.Sprintf(`{"text":"BERTH-AAAA%04d"}`, i)},
			},
		})
		_, body := postRaw(feishuPath, signFeishu(bfRaw, fmt.Sprintf("nonce_bf_%d", i)), bfRaw)
		if strings.Contains(strings.ToLower(string(body)), "too many pairing attempts") {
			hitRedeemLimit = true
			break
		}
	}
	if !hitRedeemLimit {
		t.Fatalf("expected redeemChatPairing brute-force rate limit to trigger")
	}
}

// TestMainFeaturesRBACAndProjectIsolation verifies that routes merged from #166/#167/#168/#171
// (OTel, machine tokens, deploy hooks, status pages, backup settings, static sites) enforce
// PR #170's capability RBAC and selected_projects 404 invisibility.
func TestMainFeaturesRBACAndProjectIsolation(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	o := "/orgs/" + w.orgA
	projA := w.project
	svcA := w.svc

	var projBResp struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", o+"/projects", map[string]any{"name": "Beta"}, &projBResp)
	projB := projBResp.Project.ID
	var svcB core.Service
	w.owner.must(201, "POST", o+"/projects/"+projB+"/services", map[string]any{
		"name": "svc-b", "source": map[string]any{"type": "image", "image": "nginx:1.25"},
	}, &svcB)

	// Create static services in Project A and Project B (for static-upload checks).
	var staticA, staticB core.Service
	w.owner.must(201, "POST", o+"/projects/"+projA+"/services", map[string]any{
		"name": "site-a", "kind": "static", "port": 0, "public": true,
	}, &staticA)
	w.owner.must(201, "POST", o+"/projects/"+projB+"/services", map[string]any{
		"name": "site-b", "kind": "static", "port": 0, "public": true,
	}, &staticB)

	mkUser := func(email, role, scope string, grants map[string]string) *client {
		t.Helper()
		u := h.createUser(email, "pass-"+email)
		body := map[string]any{"email": u.Email, "role": role}
		if scope != "" {
			body["access_scope"] = scope
		}
		w.owner.must(201, "POST", o+"/members", body, nil)
		for pid, pr := range grants {
			w.owner.must(200, "PUT", o+"/projects/"+pid+"/members/"+u.ID, map[string]any{"role": pr}, nil)
		}
		return h.login(u.Email, "pass-"+email)
	}

	scoped := mkUser("scoped_integ@example.com", "eng", "selected_projects", map[string]string{projA: "eng"})
	qa := mkUser("qa_integ@example.com", "qa", "all_projects", nil)
	viewer := mkUser("viewer_integ@example.com", "viewer", "all_projects", nil)
	projViewer := mkUser("proj_viewer_integ@example.com", "eng", "all_projects", map[string]string{projA: "viewer"})

	// 1. Org-wide static-storage, otel-destinations, and status-pages block selected_projects with 403.
	scoped.must(403, "GET", o+"/static-storage", nil, nil)
	scoped.must(403, "GET", o+"/otel-destinations", nil, nil)
	qa.must(403, "GET", o+"/otel-destinations", nil, nil)
	viewer.must(403, "GET", o+"/otel-destinations", nil, nil)
	scoped.must(403, "GET", o+"/status-pages", nil, nil)
	scoped.must(403, "POST", o+"/status-pages", map[string]any{"slug": "scoped-sp", "title": "Scoped"}, nil)
	qa.must(403, "POST", o+"/status-pages", map[string]any{"slug": "qa-sp", "title": "QA"}, nil)
	viewer.must(403, "POST", o+"/status-pages", map[string]any{"slug": "view-sp", "title": "Viewer"}, nil)

	// 2. Static upload: selected_projects gets 404 on unauthorized Project B; viewers get 403.
	scoped.must(404, "POST", o+"/services/"+staticB.ID+"/static-upload", nil, nil)
	viewer.must(403, "POST", o+"/services/"+staticA.ID+"/static-upload", nil, nil)
	projViewer.must(403, "POST", o+"/services/"+staticA.ID+"/static-upload", nil, nil)
	scoped.must(404, "POST", o+"/services/"+staticB.ID+"/static-files", nil, nil)
	scoped.must(404, "PATCH", o+"/services/"+staticB.ID+"/static-files", nil, nil)
	scoped.must(404, "GET", o+"/services/"+staticB.ID+"/static-diff?from=a&to=b", nil, nil)
	scoped.must(404, "POST", o+"/services/"+staticB.ID+"/static-fork", map[string]string{"name": "hidden"}, nil)
	w.owner.must(404, "PATCH", o+"/services/"+staticA.ID, map[string]any{"static": map[string]any{
		"proxy_routes": []core.StaticProxyRoute{{Prefix: "/api/", ServiceID: svcB.ID}},
	}}, nil)
	viewer.must(403, "POST", o+"/services/"+staticA.ID+"/static-files", nil, nil)
	projViewer.must(403, "POST", o+"/services/"+staticA.ID+"/static-files", nil, nil)

	// 3. Deploy hooks: selected_projects gets 404 on Project B; QA and viewers get 403 on write; scoped eng on Project A succeeds.
	scoped.must(404, "GET", o+"/services/"+svcB.ID+"/deploy-hooks", nil, nil)
	scoped.must(404, "POST", o+"/services/"+svcB.ID+"/deploy-hooks", map[string]any{"name": "h-b"}, nil)
	qa.must(403, "POST", o+"/services/"+svcA+"/deploy-hooks", map[string]any{"name": "h-qa"}, nil)
	viewer.must(403, "POST", o+"/services/"+svcA+"/deploy-hooks", map[string]any{"name": "h-v"}, nil)
	projViewer.must(403, "POST", o+"/services/"+svcA+"/deploy-hooks", map[string]any{"name": "h-pv"}, nil)
	var hookResp struct {
		Hook struct{ ID string } `json:"hook"`
	}
	scoped.must(201, "POST", o+"/services/"+svcA+"/deploy-hooks", map[string]any{"name": "h-a"}, &hookResp)
	scoped.must(204, "DELETE", o+"/services/"+svcA+"/deploy-hooks/"+hookResp.Hook.ID, nil, nil)

	// 4. Backup settings: selected_projects gets 404 on Project B; QA and project-viewer get 403.
	scoped.must(404, "PUT", o+"/services/"+svcB.ID+"/backup-settings", map[string]any{"consistency_mode": "online"}, nil)
	qa.must(403, "PUT", o+"/services/"+svcA+"/backup-settings", map[string]any{"consistency_mode": "online"}, nil)
	projViewer.must(403, "PUT", o+"/services/"+svcA+"/backup-settings", map[string]any{"consistency_mode": "online"}, nil)

	// 5. Machine tokens accept canonical eng, legacy member (normalized to eng), qa, viewer; reject owner.
	scoped.must(403, "POST", o+"/machine-tokens", map[string]any{"name": "no", "role": "eng", "scopes": []string{"deploy"}, "expires_in_days": 7}, nil)
	for _, tc := range []struct {
		in   string
		want core.Role
	}{
		{"eng", core.RoleEng},
		{"member", core.RoleEng},
		{"qa", core.RoleQA},
		{"viewer", core.RoleViewer},
	} {
		var res struct {
			Token struct {
				ID   string    `json:"id"`
				Role core.Role `json:"role"`
			} `json:"token"`
		}
		w.owner.must(201, "POST", o+"/machine-tokens", map[string]any{
			"name": "tok-" + tc.in, "role": tc.in, "scopes": []string{"services:read"}, "expires_in_days": 7,
		}, &res)
		if res.Token.Role != tc.want {
			t.Fatalf("machine token role %q stored as %q, want %q", tc.in, res.Token.Role, tc.want)
		}
	}
	w.owner.must(422, "POST", o+"/machine-tokens", map[string]any{
		"name": "tok-owner", "role": "owner", "scopes": []string{"services:read"}, "expires_in_days": 7,
	}, nil)

	// 6. A project-scoped QA machine token authenticates through auth.RequireMember, reads its
	// scoped project, receives 404 on unauthorized projects, 403 on org-wide routes, and 403 on
	// architecture writes even when granted services:write scope.
	var qaTok struct {
		Secret string `json:"secret"`
	}
	w.owner.must(201, "POST", o+"/machine-tokens", map[string]any{
		"name":            "tok-qa-scoped",
		"role":            "qa",
		"project_id":      w.project,
		"scopes":          []string{"org:read", "projects:read", "services:read", "services:write", "deploy"},
		"expires_in_days": 7,
	}, &qaTok)
	qaBearer := w.owner.h.client()
	qaBearer.bearer = qaTok.Secret
	qaBearer.must(200, "GET", o+"/projects/"+w.project, nil, nil)
	qaBearer.must(404, "GET", o+"/projects/"+projB, nil, nil)
	qaBearer.must(403, "GET", o+"/members", nil, nil)
	qaBearer.must(403, "GET", o+"/static-storage", nil, nil)
	qaBearer.must(403, "POST", o+"/projects/"+w.project+"/services", map[string]any{"name": "qa-blocked", "kind": "static"}, nil)
}
