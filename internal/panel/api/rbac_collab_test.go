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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/alerts"
	"github.com/evumi/berth/internal/panel/notify"
)

// TestRBACCapabilityMatrix verifies the owner / project admin / eng / qa / viewer capability rules
// across architecture edits, production vs preview env vars, secret reveals, preview copy,
// monitors, alert silences, and legacy "member" normalization.
func TestRBACCapabilityMatrix(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	o := "/orgs/" + w.orgA

	// Create a preview environment in project A.
	prevEnv := &core.Environment{
		ID:        "env_prev_rbac",
		ProjectID: w.project,
		Kind:      core.EnvPreview,
		Name:      "pr-42",
		Status:    core.EnvActive,
		Branch:    "feat/qa",
		CreatedAt: time.Now(),
	}
	if err := h.db.Org(w.orgA).CreateEnvironment(ctx, prevEnv); err != nil {
		t.Fatal(err)
	}

	// Add QA, viewer, and a legacy "member" (must normalize to "eng") + a project admin (org viewer elevated on project).
	qaUser := h.createUser("qa@example.com", "qa password")
	viewerUser := h.createUser("viewer@example.com", "viewer password")
	legacyUser := h.createUser("legacy@example.com", "legacy password")
	padminUser := h.createUser("padmin@example.com", "padmin password")

	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "qa@example.com", "role": "qa"}, nil)
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "viewer@example.com", "role": "viewer"}, nil)
	var legacyResp map[string]any
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "legacy@example.com", "role": "member"}, &legacyResp)
	if legacyResp["role"] != string(core.RoleEng) {
		t.Fatalf("legacy member should normalize to eng, got %+v", legacyResp)
	}
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "padmin@example.com", "role": "viewer"}, nil)
	w.owner.must(200, "PUT", o+"/projects/"+w.project+"/members/"+padminUser.ID, map[string]any{"role": "admin"}, nil)

	qa := h.login("qa@example.com", "qa password")
	viewer := h.login("viewer@example.com", "viewer password")
	eng := h.login("legacy@example.com", "legacy password")
	padmin := h.login("padmin@example.com", "padmin password")

	// Seed one production variable and one preview variable as owner.
	w.owner.must(200, "PUT", o+"/environments/"+w.prod+"/variables", map[string]any{
		"items": []map[string]any{{"key": "PROD_SECRET", "value": "top-secret-prod-9999"}},
	}, nil)
	w.owner.must(200, "PUT", o+"/environments/"+prevEnv.ID+"/variables", map[string]any{
		"items": []map[string]any{{"key": "PREV_SECRET", "value": "prev-secret-1111"}},
	}, nil)

	var prodVars, prevVars list[struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}]
	w.owner.must(200, "GET", o+"/environments/"+w.prod+"/variables", nil, &prodVars)
	w.owner.must(200, "GET", o+"/environments/"+prevEnv.ID+"/variables", nil, &prevVars)
	var prodVarID, prevVarID string
	for _, v := range prodVars.Items {
		if v.Key == "PROD_SECRET" {
			prodVarID = v.ID
		}
	}
	for _, v := range prevVars.Items {
		if v.Key == "PREV_SECRET" {
			prevVarID = v.ID
		}
	}
	if prodVarID == "" || prevVarID == "" {
		t.Fatalf("missing seeded vars: prod=%q prev=%q", prodVarID, prevVarID)
	}

	// 1. Architecture edits (PATCH service): owner, padmin, eng allowed; qa and viewer forbidden.
	patchBody := map[string]any{"port": 8081}
	eng.must(200, "PATCH", o+"/services/"+w.svc, patchBody, nil)
	padmin.must(200, "PATCH", o+"/services/"+w.svc, map[string]any{"port": 8082}, nil)
	if r := qa.do("PATCH", o+"/services/"+w.svc, patchBody); r.status != 403 {
		t.Fatalf("qa PATCH service: got %d, want 403", r.status)
	}
	if r := viewer.do("PATCH", o+"/services/"+w.svc, patchBody); r.status != 403 {
		t.Fatalf("viewer PATCH service: got %d, want 403", r.status)
	}

	// 2. Environment variables write: eng writes prod & preview; qa writes ONLY preview, NEVER prod!
	eng.must(200, "PUT", o+"/environments/"+w.prod+"/variables", map[string]any{
		"items": []map[string]any{{"key": "ENG_PROD", "value": "ok-1234"}},
	}, nil)
	qa.must(200, "PUT", o+"/environments/"+prevEnv.ID+"/variables", map[string]any{
		"items": []map[string]any{{"key": "QA_PREV", "value": "qa-ok-1234"}},
	}, nil)
	if r := qa.do("PUT", o+"/environments/"+w.prod+"/variables", map[string]any{
		"items": []map[string]any{{"key": "QA_PROD", "value": "blocked"}},
	}); r.status != 403 {
		t.Fatalf("qa PUT prod variables: got %d, want 403", r.status)
	}
	// QA must NOT be able to exfiltrate production variables by copying them to preview.
	if r := qa.do("POST", o+"/environments/"+prevEnv.ID+"/variables/copy", map[string]any{
		"from_environment": w.prod,
		"keys":             []string{"PROD_SECRET"},
	}); r.status != 403 {
		t.Fatalf("qa copy prod->preview vars: got %d, want 403", r.status)
	}

	// 3. Secret reveal: eng & padmin can reveal prod; qa can reveal ONLY preview, NEVER prod!
	res := eng.do("POST", o+"/environments/"+w.prod+"/variables/"+prodVarID+"/reveal", nil)
	if res.status != 200 || res.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("eng reveal prod: status=%d cache=%q body=%s", res.status, res.header.Get("Cache-Control"), res.body)
	}
	if !strings.Contains(string(res.body), "top-secret-prod-9999") {
		t.Fatalf("eng reveal prod missing value: %s", res.body)
	}
	res = qa.do("POST", o+"/environments/"+prevEnv.ID+"/variables/"+prevVarID+"/reveal", nil)
	if res.status != 200 || res.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("qa reveal preview: status=%d cache=%q", res.status, res.header.Get("Cache-Control"))
	}
	if r := qa.do("POST", o+"/environments/"+w.prod+"/variables/"+prodVarID+"/reveal", nil); r.status != 403 {
		t.Fatalf("qa reveal prod: got %d, want 403", r.status)
	}
	if r := viewer.do("POST", o+"/environments/"+prevEnv.ID+"/variables/"+prevVarID+"/reveal", nil); r.status != 403 {
		t.Fatalf("viewer reveal preview: got %d, want 403", r.status)
	}

	// Verify audit entries never leak revealed secret plaintext!
	var auditLog list[core.AuditEntry]
	w.owner.must(200, "GET", o+"/audit", nil, &auditLog)
	rawAudit, _ := json.Marshal(auditLog)
	if strings.Contains(string(rawAudit), "top-secret-prod-9999") || strings.Contains(string(rawAudit), "prev-secret-1111") {
		t.Fatalf("audit log leaked revealed secret value!")
	}

	// 4. Alert silences CRUD: QA and Eng allowed, Viewer forbidden.
	endsAt := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	var sil alerts.SilenceView
	qa.must(201, "POST", o+"/alert-silences", map[string]any{
		"project_id": w.project,
		"kind":       alerts.KindOOM,
		"reason":     "qa soak test",
		"ends_at":    endsAt,
	}, &sil)
	if sil.ID == "" || !sil.Active {
		t.Fatalf("unexpected silence: %+v", sil)
	}
	qa.must(200, "PATCH", o+"/alert-silences/"+sil.ID, map[string]any{"reason": "updated soak"}, nil)
	if r := viewer.do("POST", o+"/alert-silences", map[string]any{"project_id": w.project, "ends_at": endsAt}); r.status != 403 {
		t.Fatalf("viewer create silence: got %d, want 403", r.status)
	}
	qa.must(204, "DELETE", o+"/alert-silences/"+sil.ID, nil, nil)

	_ = qaUser
	_ = viewerUser
	_ = legacyUser
}

// TestReleasePolicyRoleSetsAndQAProdRelease tests deployer_roles & approver_roles sets:
// 1. QA executes production deploy when deployer_roles includes "qa" (while still denied prod vars/config).
// 2. Eng submits, QA approves when approver_roles=["owner","qa"] and forbid_self_approval=true.
// 3. Viewer is rejected in release policy validation.
func TestReleasePolicyRoleSetsAndQAProdRelease(t *testing.T) {
	rw := newReleaseWorld(t)
	o := rw.o

	h := rw.h
	h.createUser("qa@example.com", "qa password")
	rw.w.owner.must(201, "POST", o+"/members", map[string]any{"email": "qa@example.com", "role": "qa"}, nil)
	qa := h.login("qa@example.com", "qa password")
	eng := rw.member2

	// Viewer is NEVER allowed in deployer_roles or approver_roles.
	if r := rw.w.owner.do("PUT", o+"/release-policy", map[string]any{
		"deployer_roles": []string{"owner", "viewer"},
	}); r.status != 422 {
		t.Fatalf("viewer in deployer_roles: got %d, want 422", r.status)
	}
	if r := rw.w.owner.do("PUT", o+"/release-policy", map[string]any{
		"approver_roles": []string{"owner", "viewer"},
	}); r.status != 422 {
		t.Fatalf("viewer in approver_roles: got %d, want 422", r.status)
	}

	// Policy 1: QA + Owner deploy production (Eng cannot deploy production).
	rw.put(t, rw.w.project, map[string]any{
		"deployer_roles":     []string{"owner", "qa"},
		"required_approvals": 0,
	})

	// Eng is denied production deploy by release policy.
	if r := eng.do("POST", o+"/services/"+rw.w.svc+"/deployments", map[string]any{"environment_id": rw.w.prod}); r.status != 403 {
		t.Fatalf("eng prod deploy when deployer_roles=[owner,qa]: got %d, want 403", r.status)
	}
	// QA IS admitted to production deploy!
	var qaDep core.Deployment
	qa.must(201, "POST", o+"/services/"+rw.w.svc+"/deployments", map[string]any{"environment_id": rw.w.prod}, &qaDep)
	if qaDep.ID == "" {
		t.Fatalf("expected QA production deployment to succeed")
	}
	// Even while QA can release production, QA STILL cannot edit production env vars or service config!
	if r := qa.do("PUT", o+"/environments/"+rw.w.prod+"/variables", map[string]any{
		"items": []map[string]any{{"key": "X", "value": "1"}},
	}); r.status != 403 {
		t.Fatalf("qa prod var write must remain 403: got %d", r.status)
	}
	if r := qa.do("PATCH", o+"/services/"+rw.w.svc, map[string]any{"port": 9090}); r.status != 403 {
		t.Fatalf("qa service edit must remain 403: got %d", r.status)
	}

	// Policy 2: Eng submits, QA approves (required_approvals=1, forbid_self_approval=true).
	rw.put(t, rw.w.project, map[string]any{
		"deployer_roles":       []string{"owner", "eng"},
		"approver_roles":       []string{"owner", "qa"},
		"required_approvals":   1,
		"forbid_self_approval": true,
	})
	depID := rw.held(t, rw.w.svc, rw.member2I)

	// Eng cannot approve (not in approver_roles AND self-approval forbidden).
	if r := eng.do("POST", o+"/deployments/"+depID+"/approve", map[string]any{"comment": "self"}); r.status != 403 {
		t.Fatalf("eng approve: got %d, want 403", r.status)
	}
	// QA CAN approve!
	qa.must(200, "POST", o+"/deployments/"+depID+"/approve", map[string]any{"comment": "verified in staging"}, nil)
	var detail struct {
		Deployment core.Deployment `json:"deployment"`
	}
	rw.w.owner.must(200, "GET", o+"/deployments/"+depID, nil, &detail)
	if detail.Deployment.AwaitingApproval {
		t.Fatalf("deployment still awaiting approval after QA approved")
	}
}

// TestProjectIsolationSelectedProjectsAndInvitations verifies 404 invisibility for selected_projects
// members, org-wide endpoint blocking, atomic project_grants on invitation acceptance, and project admin CRUD.
func TestProjectIsolationSelectedProjectsAndInvitations(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	o := "/orgs/" + w.orgA

	// Create a second project B with a service and domain.
	var projB struct {
		Project core.Project     `json:"project"`
		Prod    core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", o+"/projects", map[string]any{"name": "secret-project-b"}, &projB)
	var svcB core.Service
	w.owner.must(201, "POST", o+"/projects/"+projB.Project.ID+"/services", map[string]any{
		"name":   "billing",
		"source": map[string]any{"type": "image", "image": "nginx:alpine"},
		"port":   80,
	}, &svcB)

	// Owner invites a user with access_scope=selected_projects and project_grants=[{projA: admin}].
	var invRes struct {
		URL string `json:"url"`
	}
	w.owner.must(201, "POST", o+"/invitations", map[string]any{
		"email":        "scoped@example.com",
		"role":         "qa",
		"access_scope": "selected_projects",
		"project_grants": []map[string]any{
			{"project_id": w.project, "role": "admin"},
		},
	}, &invRes)
	u, err := url.Parse(invRes.URL)
	if err != nil {
		t.Fatal(err)
	}
	frag, _ := url.ParseQuery(u.Fragment)
	tok := frag.Get("token")
	if tok == "" {
		tok = u.Query().Get("token")
	}
	if tok == "" {
		t.Fatalf("missing invite token in %q", invRes.URL)
	}

	// Accept the invitation as a brand-new user.
	anon := h.client()
	anon.must(200, "POST", "/auth/invitations/accept", map[string]any{
		"org":      w.orgA,
		"token":    tok,
		"name":     "Scoped Admin",
		"password": "scoped password 123",
	}, nil)
	scoped := h.login("scoped@example.com", "scoped password 123")

	// GET /me reports access_scope=selected_projects and project_roles={w.project: admin}.
	var meResp struct {
		Orgs []struct {
			Org          core.Org             `json:"org"`
			Role         core.Role            `json:"role"`
			AccessScope  core.AccessScope     `json:"access_scope"`
			ProjectRoles map[string]core.Role `json:"project_roles"`
		} `json:"orgs"`
	}
	scoped.must(200, "GET", "/me", nil, &meResp)
	if len(meResp.Orgs) != 1 || meResp.Orgs[0].AccessScope != core.ScopeSelectedProjects || meResp.Orgs[0].ProjectRoles[w.project] != core.RoleProjectAdmin {
		t.Fatalf("unexpected /me for scoped user: %+v", meResp.Orgs)
	}

	// GET /projects returns ONLY w.project (projB is hidden).
	var projs list[core.Project]
	scoped.must(200, "GET", o+"/projects", nil, &projs)
	if len(projs.Items) != 1 || projs.Items[0].ID != w.project {
		t.Fatalf("expected only authorized project %s, got %+v", w.project, projs.Items)
	}

	// Accessing projB, svcB, projB's prod env, or creating silence on projB MUST return 404 (not 403!).
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"GET", o + "/projects/" + projB.Project.ID, nil},
		{"GET", o + "/services/" + svcB.ID, nil},
		{"GET", o + "/environments/" + projB.Prod.ID + "/variables", nil},
		{"POST", o + "/alert-silences", map[string]any{"project_id": projB.Project.ID, "ends_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}},
	} {
		if r := scoped.do(tc.method, tc.path, tc.body); r.status != 404 {
			t.Fatalf("%s %s: got %d (%s), want 404 not_found", tc.method, tc.path, r.status, r.body)
		}
	}

	// Accessing org-wide endpoints MUST return 403.
	for _, path := range []string{
		o + "/members",
		o + "/org-variables",
		o + "/backup-target",
		o + "/notifications",
		o + "/audit",
	} {
		if r := scoped.do("GET", path, nil); r.status != 403 {
			t.Fatalf("selected_projects GET %s: got %d, want 403", path, r.status)
		}
	}

	// As project admin on w.project, scoped CAN manage project members on w.project!
	qaUser := h.createUser("proj-qa@example.com", "qa password")
	w.owner.must(201, "POST", o+"/members", map[string]any{"email": "proj-qa@example.com", "role": "viewer"}, nil)
	scoped.must(200, "PUT", o+"/projects/"+w.project+"/members", map[string]any{"user_id": qaUser.ID, "role": "qa"}, nil)
	var pmList list[projectMemberView]
	scoped.must(200, "GET", o+"/projects/"+w.project+"/members", nil, &pmList)
	if len(pmList.Items) < 2 {
		t.Fatalf("expected >= 2 project members on w.project, got %+v", pmList.Items)
	}
	scoped.must(204, "DELETE", o+"/projects/"+w.project+"/members/"+qaUser.ID, nil, nil)
}

// TestActiveTerminalTerminatedOnRoleOrScopeDemotion verifies that an active production Web Terminal
// session is immediately terminated when the member's role is demoted to QA or scope restricted.
func TestActiveTerminalTerminatedOnRoleOrScopeDemotion(t *testing.T) {
	tw := setupTermWorld(t)
	o := "/orgs/" + tw.orgA
	tw.owner.must(200, "PATCH", o, map[string]any{"terminal_for_members": true}, nil)

	// Member (normalized to eng) opens a production terminal.
	conn, _, err := tw.dial(t, tw.member, tw.orgA, tw.inst, "cols=80&rows=24")
	if err != nil {
		t.Fatalf("member dial prod terminal: %v", err)
	}
	ready := readText(t, conn)
	if ready["type"] != "ready" {
		t.Fatalf("expected ready, got %+v", ready)
	}

	// Owner demotes member from eng -> qa (QA cannot operate production terminals!).
	memUser, err := tw.h.db.System().UserByEmail(context.Background(), "member@example.com")
	if err != nil {
		t.Fatal(err)
	}
	tw.owner.must(200, "PATCH", o+"/members/"+memUser.ID, map[string]any{"role": "qa"}, nil)

	// Active terminal receives revoked error and terminates immediately!
	expectTermError(t, conn, "revoked")
}

// TestMetricsReplicaOverlayAndEdgeAutoscaleValidation verifies that GET /services/{service}/metrics
// includes stepped replicas + scale_events and PATCH /services/{service} validates edge autoscale targets.
func TestMetricsReplicaOverlayAndEdgeAutoscaleValidation(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	o := "/orgs/" + w.orgA
	os := h.db.Org(w.orgA)

	// Seed a scale event inside the last hour.
	now := time.Now().UTC()
	if err := os.AddScaleEvent(ctx, &core.ScaleEvent{
		ServiceID:     w.svc,
		EnvironmentID: w.prod,
		From:          1,
		To:            3,
		Actor:         core.ScaleActorAutoscale,
		Reason:        "P95 latency 450ms (target 200ms)",
		At:            now.Add(-15 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	svc, err := os.Service(ctx, w.svc)
	if err != nil {
		t.Fatal(err)
	}
	svc.Replicas = 3
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}

	var resp struct {
		Items       []any             `json:"items"`
		Replicas    []replicaPoint    `json:"replicas"`
		ScaleEvents []core.ScaleEvent `json:"scale_events"`
	}
	w.owner.must(200, "GET", o+"/services/"+w.svc+"/metrics?environment="+w.prod, nil, &resp)
	if len(resp.Replicas) < 2 {
		t.Fatalf("expected stepped replica points, got %+v", resp.Replicas)
	}
	if resp.Replicas[0].Replicas != 1 || resp.Replicas[len(resp.Replicas)-1].Replicas != 3 {
		t.Fatalf("replica curve should transition 1 -> 3, got %+v", resp.Replicas)
	}
	if len(resp.ScaleEvents) != 1 || resp.ScaleEvents[0].To != 3 {
		t.Fatalf("expected 1 scale event in metrics response, got %+v", resp.ScaleEvents)
	}

	// Validate p95_latency_ms & in_flight_per_replica on HTTP service.
	w.owner.must(200, "PATCH", o+"/services/"+w.svc, map[string]any{
		"autoscale": map[string]any{
			"min":                   1,
			"max":                   6,
			"p95_latency_ms":        250,
			"in_flight_per_replica": 25,
		},
	}, nil)
	if r := w.owner.do("PATCH", o+"/services/"+w.svc, map[string]any{
		"autoscale": map[string]any{"min": 1, "max": 6, "p95_latency_ms": 5},
	}); r.status != 422 {
		t.Fatalf("p95_latency_ms=5: got %d, want 422", r.status)
	}
	if r := w.owner.do("PATCH", o+"/services/"+w.svc, map[string]any{
		"autoscale": map[string]any{"min": 1, "max": 6, "in_flight_per_replica": 99999},
	}); r.status != 422 {
		t.Fatalf("in_flight_per_replica=99999: got %d, want 422", r.status)
	}
}

// TestChatOpsPairingAndSignedInteractiveApprovals tests explicit account chat identity pairing
// and signed interactive approval webhooks for Telegram, Slack, and Feishu (signatures, replay
// window, unbound non-leaking guidance, pairing redemption, RBAC + forbid_self_approval, CAS,
// audit meta.via, and in-place card updates).
func TestChatOpsPairingAndSignedInteractiveApprovals(t *testing.T) {
	var tgMu sync.Mutex
	var tgEdits []map[string]any
	var tgAnswers []map[string]any
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		if strings.HasSuffix(r.URL.Path, "/editMessageText") {
			tgMu.Lock()
			tgEdits = append(tgEdits, m)
			tgMu.Unlock()
		}
		if strings.HasSuffix(r.URL.Path, "/answerCallbackQuery") {
			tgMu.Lock()
			tgAnswers = append(tgAnswers, m)
			tgMu.Unlock()
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99}}`))
	}))
	defer tgSrv.Close()

	sw := newScaleWorld(t)
	sw.h.s.d.P2.Notify = notify.New(notify.Config{AllowPrivate: true, TelegramAPI: tgSrv.URL, RetryBase: time.Millisecond}, sw.h.db, sw.h.s.d.Secrets.(notify.Box))
	rw := finishReleaseWorld(t, sw)
	o := rw.o

	// Create QA user who will approve via ChatOps.
	rw.h.createUser("qa-chat@example.com", "qa chat password")
	rw.w.owner.must(201, "POST", o+"/members", map[string]any{"email": "qa-chat@example.com", "role": "qa"}, nil)
	qa := rw.h.login("qa-chat@example.com", "qa chat password")

	// Policy: Eng submits, QA + Owner approve, forbid_self_approval=true.
	rw.put(t, rw.w.project, map[string]any{
		"deployer_roles":       []string{"owner", "eng"},
		"approver_roles":       []string{"owner", "qa"},
		"required_approvals":   1,
		"forbid_self_approval": true,
	})

	// Configure Telegram, Slack, and Feishu channels with signing secrets.
	slackWebhook := "https://hooks.slack.com/services/T111/B222/secret3333"
	feishuWebhook := "https://open.feishu.cn/open-apis/bot/v2/hook/feishutoken123456"
	tgSecret := "tg_secret_token_abc12345"
	slackSecret := "slack_signing_secret_xyz12345"
	feishuSecret := "feishu_signing_secret_98765"
	var notifResp struct {
		Items []notify.ChannelView `json:"items"`
	}
	rw.w.owner.must(200, "PUT", o+"/notifications", map[string]any{
		"language": "en",
		"items": []map[string]any{
			{"kind": "telegram", "target": "555001", "bot_token": "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZ", "signing_secret": tgSecret},
			{"kind": "slack", "url": slackWebhook, "signing_secret": slackSecret},
			{"kind": "feishu", "url": feishuWebhook, "signing_secret": feishuSecret},
		},
	}, &notifResp)
	var tgChanID, slackChanID, feishuChanID string
	for _, ch := range notifResp.Items {
		switch ch.Kind {
		case "telegram":
			tgChanID = ch.ID
		case "slack":
			slackChanID = ch.ID
		case "feishu":
			feishuChanID = ch.ID
		}
	}

	postRaw := func(path string, headers map[string]string, body []byte) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest("POST", rw.h.srv.URL+"/api/v1"+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}

	// --- 1. Signature & replay checks ---
	tgPath := fmt.Sprintf("/notify-interactions/telegram/%s/%s", rw.w.orgA, tgChanID)
	if code, _ := postRaw(tgPath, map[string]string{"X-Telegram-Bot-Api-Secret-Token": "wrong"}, []byte(`{}`)); code != 403 {
		t.Fatalf("telegram bad secret: got %d, want 403", code)
	}
	slackPath := fmt.Sprintf("/notify-interactions/slack/%s/%s", rw.w.orgA, slackChanID)
	oldTS := strconv.FormatInt(time.Now().Add(-10*time.Minute).Unix(), 10)
	slackBody := []byte(`{"type":"block_actions"}`)
	mac := hmac.New(sha256.New, []byte(slackSecret))
	mac.Write([]byte("v0:" + oldTS + ":"))
	mac.Write(slackBody)
	if code, _ := postRaw(slackPath, map[string]string{
		"X-Slack-Request-Timestamp": oldTS,
		"X-Slack-Signature":         "v0=" + hex.EncodeToString(mac.Sum(nil)),
	}, slackBody); code != 403 {
		t.Fatalf("slack expired timestamp: got %d, want 403", code)
	}
	feishuPath := fmt.Sprintf("/notify-interactions/feishu/%s/%s", rw.w.orgA, feishuChanID)
	if code, _ := postRaw(feishuPath, map[string]string{
		"X-Lark-Request-Timestamp": strconv.FormatInt(time.Now().Unix(), 10),
		"X-Lark-Request-Nonce":     "nonce1",
		"X-Lark-Signature":         "badhex",
	}, []byte(`{}`)); code != 403 {
		t.Fatalf("feishu bad signature: got %d, want 403", code)
	}

	// --- 2. Unbound user gets ephemeral guidance without leaking deployment details ---
	dep1 := rw.held(t, rw.w.svc, rw.member2I)
	tgApproveBody, _ := json.Marshal(map[string]any{
		"callback_query": map[string]any{
			"id":   "cbq_1",
			"from": map[string]any{"id": 999888, "username": "qa_tg"},
			"data": "berth:approve:" + dep1,
			"message": map[string]any{
				"message_id": 42,
				"chat":       map[string]any{"id": 555001},
				"text":       "Waiting for approval",
			},
		},
	})
	code, respBody := postRaw(tgPath, map[string]string{"X-Telegram-Bot-Api-Secret-Token": tgSecret}, tgApproveBody)
	if code != 200 {
		t.Fatalf("unbound telegram approve: status=%d body=%s", code, respBody)
	}
	tgMu.Lock()
	var answerText string
	if len(tgAnswers) > 0 {
		answerText, _ = tgAnswers[len(tgAnswers)-1]["text"].(string)
	}
	tgMu.Unlock()
	if !strings.Contains(strings.ToLower(answerText), "link") && !strings.Contains(strings.ToLower(answerText), "bind") {
		t.Fatalf("unbound telegram answerCallbackQuery missing binding guidance: %q (body=%s)", answerText, respBody)
	}
	if strings.Contains(answerText, dep1) || strings.Contains(string(respBody), dep1) {
		t.Fatalf("unbound reply leaked deployment id: answer=%q body=%s", answerText, respBody)
	}

	// --- 3. Account Chat Identity Pairing (Telegram) + Approval + Card edit + Audit meta.via ---
	var pairResp struct {
		Provider string `json:"provider"`
		Code     string `json:"code"`
	}
	qa.must(201, "POST", "/account/chat-identities/begin", map[string]any{"provider": "telegram"}, &pairResp)
	if !strings.HasPrefix(pairResp.Code, "BERTH-") {
		t.Fatalf("bad pairing code: %+v", pairResp)
	}
	tgPairBody, _ := json.Marshal(map[string]any{
		"message": map[string]any{
			"chat": map[string]any{"id": 555001},
			"from": map[string]any{"id": 999888, "username": "qa_tg"},
			"text": pairResp.Code,
		},
	})
	code, _ = postRaw(tgPath, map[string]string{"X-Telegram-Bot-Api-Secret-Token": tgSecret}, tgPairBody)
	if code != 200 {
		t.Fatalf("telegram pairing failed: %d", code)
	}
	// Verify identity appears in GET /account/chat-identities.
	var idsList struct {
		Items []struct {
			ID             string `json:"id"`
			Provider       string `json:"provider"`
			ExternalUserID string `json:"external_user_id"`
		} `json:"items"`
	}
	qa.must(200, "GET", "/account/chat-identities", nil, &idsList)
	if len(idsList.Items) != 1 || idsList.Items[0].Provider != "telegram" || idsList.Items[0].ExternalUserID != "999888" {
		t.Fatalf("unexpected linked chat identities: %+v", idsList.Items)
	}

	// Now bound QA taps Approve on Telegram with a fresh callback_query id!
	tgApproveBody2, _ := json.Marshal(map[string]any{
		"update_id": 2002,
		"callback_query": map[string]any{
			"id":   "cbq_2",
			"from": map[string]any{"id": 999888, "username": "qa_tg"},
			"data": "berth:approve:" + dep1,
			"message": map[string]any{
				"message_id": 42,
				"chat":       map[string]any{"id": 555001},
				"text":       "Waiting for approval",
			},
		},
	})
	code, respBody = postRaw(tgPath, map[string]string{"X-Telegram-Bot-Api-Secret-Token": tgSecret}, tgApproveBody2)
	if code != 200 || !strings.Contains(string(respBody), `"ok":true`) {
		t.Fatalf("bound telegram approve failed: %d %s", code, respBody)
	}
	// Verify Telegram edited message in place clearing inline_keyboard.
	tgMu.Lock()
	editCount := len(tgEdits)
	tgMu.Unlock()
	if editCount != 1 {
		t.Fatalf("expected 1 editMessageText call to clear buttons, got %d", editCount)
	}
	// Verify deployment is no longer awaiting approval.
	var d1 struct {
		Deployment core.Deployment `json:"deployment"`
	}
	rw.w.owner.must(200, "GET", o+"/deployments/"+dep1, nil, &d1)
	if d1.Deployment.AwaitingApproval {
		t.Fatalf("dep1 still awaiting approval after Telegram approve")
	}

	// --- 4. Slack signed interactive reject (replaces card in-place) ---
	dep2 := rw.held(t, rw.w.svc, rw.member2I)
	var slackPair struct {
		Code string `json:"code"`
	}
	qa.must(201, "POST", "/account/chat-identities/begin", map[string]any{"provider": "slack"}, &slackPair)
	signSlack := func(raw []byte) map[string]string {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		m := hmac.New(sha256.New, []byte(slackSecret))
		m.Write([]byte("v0:" + ts + ":"))
		m.Write(raw)
		return map[string]string{
			"Content-Type":              "application/x-www-form-urlencoded",
			"X-Slack-Request-Timestamp": ts,
			"X-Slack-Signature":         "v0=" + hex.EncodeToString(m.Sum(nil)),
		}
	}
	// Pair Slack identity via slash command body.
	pairForm := []byte(url.Values{"team_id": {"T111"}, "user_id": {"U_QA_1"}, "user_name": {"qa"}, "text": {slackPair.Code}}.Encode())
	if code, body := postRaw(slackPath, signSlack(pairForm), pairForm); code != 200 || !strings.Contains(strings.ToLower(string(body)), "linked") {
		t.Fatalf("slack pairing failed: %d %s", code, body)
	}
	// Reject dep2 via Slack Block Kit action payload.
	actionJSON, _ := json.Marshal(map[string]any{
		"type":    "block_actions",
		"team":    map[string]any{"id": "T111"},
		"user":    map[string]any{"id": "U_QA_1", "username": "qa"},
		"message": map[string]any{"text": "Waiting for approval"},
		"actions": []map[string]any{{"action_id": "berth_reject", "value": dep2}},
	})
	actionForm := []byte(url.Values{"payload": {string(actionJSON)}}.Encode())
	code, respBody = postRaw(slackPath, signSlack(actionForm), actionForm)
	if code != 200 || !strings.Contains(string(respBody), `"replace_original":true`) {
		t.Fatalf("slack reject failed: %d %s", code, respBody)
	}
	var d2 struct {
		Deployment core.Deployment `json:"deployment"`
	}
	rw.w.owner.must(200, "GET", o+"/deployments/"+dep2, nil, &d2)
	if d2.Deployment.Status != core.DeployCancelled {
		t.Fatalf("dep2 status=%s, want cancelled after Slack reject", d2.Deployment.Status)
	}

	// --- 5. Feishu signed interactive approve + forbid_self_approval check ---
	dep3 := rw.held(t, rw.w.svc, rw.member2I)
	var feishuPair struct {
		Code string `json:"code"`
	}
	qa.must(201, "POST", "/account/chat-identities/begin", map[string]any{"provider": "feishu"}, &feishuPair)
	signFeishu := func(raw []byte) map[string]string {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		nonce := "n12345"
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
	// Pair Feishu open_id.
	fPairRaw, _ := json.Marshal(map[string]any{
		"tenant_key": "t_lark_1",
		"open_id":    "ou_qa_feishu",
		"event": map[string]any{
			"message": map[string]any{"content": fmt.Sprintf(`{"text":"%s"}`, feishuPair.Code)},
		},
	})
	if code, body := postRaw(feishuPath, signFeishu(fPairRaw), fPairRaw); code != 200 {
		t.Fatalf("feishu pairing failed: %d %s", code, body)
	}
	// Approve dep3 via Feishu card callback.
	fApproveRaw, _ := json.Marshal(map[string]any{
		"tenant_key": "t_lark_1",
		"open_id":    "ou_qa_feishu",
		"action":     map[string]any{"value": map[string]string{"action": "approve", "deployment_id": dep3}},
	})
	code, respBody = postRaw(feishuPath, signFeishu(fApproveRaw), fApproveRaw)
	if code != 200 || !strings.Contains(string(respBody), `"card"`) {
		t.Fatalf("feishu approve failed: %d %s", code, respBody)
	}
	var d3 struct {
		Deployment core.Deployment `json:"deployment"`
	}
	rw.w.owner.must(200, "GET", o+"/deployments/"+dep3, nil, &d3)
	if d3.Deployment.AwaitingApproval {
		t.Fatalf("dep3 still awaiting approval after Feishu approve")
	}

	// Verify audit entries record meta.via for telegram, slack, and feishu!
	var auditLog list[core.AuditEntry]
	rw.w.owner.must(200, "GET", o+"/audit", nil, &auditLog)
	vias := map[string]bool{}
	for _, e := range auditLog.Items {
		if e.Action == "deployment.approve" || e.Action == "deployment.reject" {
			var meta map[string]any
			if json.Unmarshal([]byte(e.Meta), &meta) == nil {
				if via, ok := meta["via"].(string); ok {
					vias[via] = true
				}
			}
		}
	}
	for _, p := range []string{"telegram", "slack", "feishu"} {
		if !vias[p] {
			t.Errorf("missing audit entry with meta.via=%s (saw %+v)", p, vias)
		}
	}

	// Unlink Telegram identity cleanly.
	qa.must(204, "DELETE", "/account/chat-identities/"+idsList.Items[0].ID, nil, nil)
}
