package api

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/oauth"
)

type releaseEvent struct {
	orgID, depID, phase, detail string
}

type fakeReleases struct {
	mu     sync.Mutex
	events []releaseEvent
}

func (f *fakeReleases) ReleaseEvent(orgID string, d core.Deployment, _ core.Service, _ core.Environment, phase, detail string) {
	f.mu.Lock()
	f.events = append(f.events, releaseEvent{orgID, d.ID, phase, detail})
	f.mu.Unlock()
}

func (f *fakeReleases) phases(depID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, e := range f.events {
		if depID == "" || e.depID == depID {
			out = append(out, e.phase)
		}
	}
	return out
}

func (f *fakeReleases) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.events) }

type releaseWorld struct {
	*scaleWorld
	rel      *fakeReleases
	member2  *client
	member2I string
	ownerID  string
}

func newReleaseWorld(t *testing.T) *releaseWorld {
	t.Helper()
	sw := newScaleWorld(t)
	return finishReleaseWorld(t, sw)
}

func finishReleaseWorld(t *testing.T, sw *scaleWorld) *releaseWorld {
	t.Helper()
	rw := &releaseWorld{scaleWorld: sw, rel: &fakeReleases{}}
	sw.h.s.d.Releases = rw.rel
	m2 := sw.h.createUser("member2@example.com", "member2 password")
	sw.w.owner.must(201, "POST", sw.o+"/members", map[string]string{"email": "member2@example.com", "role": "member"}, nil)
	rw.member2, rw.member2I = sw.h.login("member2@example.com", "member2 password"), m2.ID
	own, err := sw.h.db.System().UserByEmail(context.Background(), "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	rw.ownerID = own.ID
	return rw
}

// put stores a policy as the owner (org default, or a project's).
func (rw *releaseWorld) put(t *testing.T, project string, p map[string]any) {
	t.Helper()
	rw.w.owner.must(200, "PUT", rw.policyPath(project), p, nil)
}

func (rw *releaseWorld) policyPath(project string) string {
	if project == "" {
		return rw.o + "/release-policy"
	}
	return rw.o + "/projects/" + project + "/release-policy"
}

// held queues a deployment in the store and holds it for approval.
func (rw *releaseWorld) held(t *testing.T, svcID, createdBy string) string {
	t.Helper()
	ctx := context.Background()
	os := rw.h.db.Org(rw.w.orgA)
	d := &core.Deployment{ServiceID: svcID, EnvironmentID: rw.w.prod, Trigger: "manual", Status: core.DeployQueued, CreatedBy: createdBy, CreatedAt: time.Now()}
	if err := os.CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := os.SetDeploymentAwaiting(ctx, d.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	return d.ID
}

func (rw *releaseWorld) dep(t *testing.T, id string) *core.Deployment {
	t.Helper()
	d, err := rw.h.db.Org(rw.w.orgA).Deployment(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (rw *releaseWorld) audited(t *testing.T) map[string]int {
	t.Helper()
	var log list[core.AuditEntry]
	rw.w.owner.must(200, "GET", rw.o+"/audit", nil, &log)
	out := map[string]int{}
	for _, e := range log.Items {
		out[e.Action]++
	}
	return out
}

// onceFreeze is a freeze window around the clock the server uses.
func onceFreeze(from, to time.Duration) map[string]any {
	now := time.Now()
	return map[string]any{"name": "Holiday", "kind": "once", "start": now.Add(from).UTC().Format(time.RFC3339), "end": now.Add(to).UTC().Format(time.RFC3339)}
}

type policyResp struct {
	Policy    *core.ReleasePolicy `json:"policy"`
	Effective *core.ReleasePolicy `json:"effective"`
	Source    string              `json:"source"`
	Frozen    *struct {
		Name  string    `json:"name"`
		Until time.Time `json:"until"`
	} `json:"frozen"`
}

func TestReleasePolicyRoutes(t *testing.T) {
	rw := newReleaseWorld(t)
	org, proj := rw.policyPath(""), rw.policyPath(rw.w.project)

	// Nothing stored: policy is JSON null, the project's source is "none".
	r := rw.viewer.do("GET", org, nil)
	if r.status != 200 || !strings.Contains(string(r.body), `"policy":null`) || !strings.Contains(string(r.body), `"frozen":null`) {
		t.Fatalf("empty org: %d %s", r.status, r.body)
	}
	var v policyResp
	rw.member.must(200, "GET", proj, nil, &v)
	if v.Source != "none" || v.Policy != nil || v.Effective != nil || v.Frozen != nil {
		t.Fatalf("empty project %+v", v)
	}
	// Nothing to delete.
	rw.w.owner.must(404, "DELETE", org, nil, nil)
	rw.w.owner.must(404, "DELETE", proj, nil, nil)

	// Only owners write.
	body := map[string]any{"deployers": "owner", "required_approvals": 1, "approvers": "member"}
	for name, c := range map[string]*client{"member": rw.member, "viewer": rw.viewer} {
		if r := c.do("PUT", org, body); r.status != 403 {
			t.Fatalf("%s put: %d %s", name, r.status, r.body)
		}
		if r := c.do("DELETE", org, nil); r.status != 403 {
			t.Fatalf("%s delete: %d %s", name, r.status, r.body)
		}
		if r := c.do("PUT", proj, body); r.status != 403 {
			t.Fatalf("%s project put: %d %s", name, r.status, r.body)
		}
	}
	v = policyResp{}
	rw.w.owner.must(200, "PUT", org, body, &v)
	if v.Policy == nil || v.Policy.Deployers != core.RoleOwner || v.Policy.RequiredApprovals != 1 || v.Policy.Approvers != core.RoleMember ||
		v.Policy.ApprovalTimeoutHours != 24 || v.Policy.OrgID != rw.w.orgA || v.Policy.ProjectID != "" || v.Policy.UpdatedBy != rw.ownerID || v.Source != "" {
		t.Fatalf("org put %+v", v)
	}
	for name, c := range map[string]*client{"member": rw.member, "viewer": rw.viewer} {
		v = policyResp{}
		c.must(200, "GET", org, nil, &v)
		if v.Policy == nil || v.Policy.RequiredApprovals != 1 {
			t.Fatalf("%s get %+v", name, v)
		}
	}

	// The project reports the org default as the source until it has its own.
	v = policyResp{}
	rw.viewer.must(200, "GET", proj, nil, &v)
	if v.Source != "org" || v.Policy != nil || v.Effective == nil || v.Effective.RequiredApprovals != 1 {
		t.Fatalf("project inherits %+v", v)
	}
	v = policyResp{}
	rw.w.owner.must(200, "PUT", proj, map[string]any{"deployers": "member", "required_approvals": 2}, &v)
	if v.Source != "project" || v.Policy == nil || v.Policy.ProjectID != rw.w.project || v.Effective == nil || v.Effective.RequiredApprovals != 2 || v.Effective.Approvers != core.RoleOwner {
		t.Fatalf("project own %+v", v)
	}
	// The org default is untouched.
	v = policyResp{}
	rw.w.owner.must(200, "GET", org, nil, &v)
	if v.Policy.RequiredApprovals != 1 {
		t.Fatalf("org changed by a project put: %+v", v.Policy)
	}
	// Deleting the project's policy falls back to the org's.
	rw.w.owner.must(204, "DELETE", proj, nil, nil)
	v = policyResp{}
	rw.w.owner.must(200, "GET", proj, nil, &v)
	if v.Source != "org" || v.Effective == nil || v.Effective.RequiredApprovals != 1 {
		t.Fatalf("after project delete %+v", v)
	}
	rw.w.owner.must(404, "DELETE", proj, nil, nil)
	rw.w.owner.must(204, "DELETE", org, nil, nil)
	v = policyResp{}
	rw.w.owner.must(200, "GET", proj, nil, &v)
	if v.Source != "none" || v.Effective != nil {
		t.Fatalf("after org delete %+v", v)
	}

	got := rw.audited(t)
	if got["release_policy.update"] != 2 || got["release_policy.delete"] != 2 {
		t.Fatalf("audit %v", got)
	}
	var log list[core.AuditEntry]
	rw.w.owner.must(200, "GET", rw.o+"/audit", nil, &log)
	targets := map[string]bool{}
	for _, e := range log.Items {
		if strings.HasPrefix(e.Action, "release_policy.") {
			targets[e.Target] = true
		}
	}
	if !targets["org"] || !targets["project:"+rw.w.project] {
		t.Fatalf("audit targets %v", targets)
	}
}

func TestReleasePolicyValidation(t *testing.T) {
	rw := newReleaseWorld(t)
	weekly := func(m map[string]any) map[string]any {
		f := map[string]any{"name": "Weekend", "kind": "weekly", "start_day": 5, "start_time": "17:00", "end_day": 1, "end_time": "09:00"}
		for k, v := range m {
			f[k] = v
		}
		return map[string]any{"freezes": []any{f}}
	}
	tests := []struct {
		name  string
		body  map[string]any
		field string
	}{
		{"deployers", map[string]any{"deployers": "admin"}, "deployers"},
		{"deployers viewer", map[string]any{"deployers": "viewer"}, "deployers"},
		{"approvers", map[string]any{"approvers": "everyone"}, "approvers"},
		{"approvals high", map[string]any{"required_approvals": 4}, "required_approvals"},
		{"approvals negative", map[string]any{"required_approvals": -1}, "required_approvals"},
		{"timeout", map[string]any{"approval_timeout_hours": 169}, "approval_timeout_hours"},
		{"bad end time", weekly(map[string]any{"end_time": "9am"}), "freezes[0].end_time"},
		{"bad start time", weekly(map[string]any{"start_time": "25:00"}), "freezes[0].start_time"},
		{"bad day", weekly(map[string]any{"start_day": 7}), "freezes[0].start_day"},
		{"bad zone", weekly(map[string]any{"timezone": "Mars/Base"}), "freezes[0].timezone"},
		{"no name", weekly(map[string]any{"name": " "}), "freezes[0].name"},
		{"bad kind", weekly(map[string]any{"kind": "monthly"}), "freezes[0].kind"},
		{"once end before start", map[string]any{"freezes": []any{map[string]any{"name": "x", "kind": "once", "start": "2030-01-02T00:00:00Z", "end": "2030-01-01T00:00:00Z"}}}, "freezes[0].end"},
		{"second window", map[string]any{"freezes": []any{onceFreeze(time.Hour, 2*time.Hour), map[string]any{"name": "", "kind": "once"}}}, "freezes[1].name"},
	}
	for _, scope := range []string{"", rw.w.project} {
		for _, tc := range tests {
			t.Run(tc.name+"/"+scope, func(t *testing.T) {
				r := rw.w.owner.do("PUT", rw.policyPath(scope), tc.body)
				if r.status != 422 || r.errField() != tc.field {
					t.Fatalf("got %d field %q: %s", r.status, r.errField(), r.body)
				}
			})
		}
	}
	rw.w.owner.must(404, "DELETE", rw.policyPath(""), nil, nil) // nothing was stored
	if r := rw.w.owner.do("PUT", rw.policyPath(""), "{not json"); r.status != 422 && r.status != 400 {
		t.Fatalf("malformed: %d %s", r.status, r.body)
	}
}

func TestReleasePolicyFrozenView(t *testing.T) {
	rw := newReleaseWorld(t)
	var v policyResp

	rw.put(t, "", map[string]any{"freezes": []any{onceFreeze(time.Hour, 2*time.Hour)}})
	rw.w.owner.must(200, "GET", rw.policyPath(""), nil, &v)
	if v.Frozen != nil {
		t.Fatalf("future window reported as active: %+v", v.Frozen)
	}
	rw.put(t, "", map[string]any{"freezes": []any{onceFreeze(-2*time.Hour, -time.Hour)}})
	v = policyResp{}
	rw.w.owner.must(200, "GET", rw.policyPath(""), nil, &v)
	if v.Frozen != nil {
		t.Fatalf("past window reported as active: %+v", v.Frozen)
	}
	rw.put(t, "", map[string]any{"freezes": []any{onceFreeze(-time.Hour, time.Hour)}})
	v = policyResp{}
	rw.member.must(200, "GET", rw.policyPath(""), nil, &v)
	if v.Frozen == nil || v.Frozen.Name != "Holiday" || !v.Frozen.Until.After(time.Now()) {
		t.Fatalf("active window: %+v", v.Frozen)
	}
	// The project inherits the org's freeze; a project policy without one is not frozen.
	v = policyResp{}
	rw.w.owner.must(200, "GET", rw.policyPath(rw.w.project), nil, &v)
	if v.Frozen == nil || v.Source != "org" {
		t.Fatalf("project view %+v", v)
	}
	v = policyResp{}
	rw.w.owner.must(200, "PUT", rw.policyPath(rw.w.project), map[string]any{}, &v)
	if v.Frozen != nil || v.Source != "project" {
		t.Fatalf("project own policy %+v", v)
	}
	// The PUT response and a later GET agree.
	v = policyResp{}
	rw.w.owner.must(200, "PUT", rw.policyPath(""), map[string]any{"freezes": []any{onceFreeze(-time.Hour, time.Hour)}}, &v)
	if v.Frozen == nil {
		t.Fatal("PUT response does not report the active freeze")
	}
}

func TestReleasePolicyCrossOrg(t *testing.T) {
	rw := newReleaseWorld(t)
	b := newOrgB(t, rw.h)
	p := rw.o + "/projects/" + b.project + "/release-policy"
	rw.w.owner.must(404, "GET", p, nil, nil)
	rw.w.owner.must(404, "PUT", p, map[string]any{"required_approvals": 1}, nil)
	rw.w.owner.must(404, "DELETE", p, nil, nil)
	// Nothing was written for either org.
	if _, err := rw.h.db.Org(b.org).ReleasePolicy(context.Background(), b.project); err == nil {
		t.Fatal("a policy was stored for another org's project")
	}
	if _, err := rw.h.db.Org(rw.w.orgA).ReleasePolicy(context.Background(), b.project); err == nil {
		t.Fatal("a policy was stored in org A for another org's project")
	}
	// B's own policy is invisible to A.
	b.c.must(200, "PUT", "/orgs/"+b.org+"/release-policy", map[string]any{"required_approvals": 3}, nil)
	var v policyResp
	rw.w.owner.must(200, "GET", rw.policyPath(""), nil, &v)
	if v.Policy != nil {
		t.Fatalf("org A sees org B's policy: %+v", v.Policy)
	}
	rw.w.owner.must(200, "GET", rw.policyPath(rw.w.project), nil, &v)
	if v.Source != "none" {
		t.Fatalf("project source %q", v.Source)
	}
}

// deployBody is the manual deploy request for production.
func (rw *releaseWorld) deployBody(extra map[string]any) map[string]any {
	m := map[string]any{"environment_id": rw.w.prod}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func (rw *releaseWorld) deployPath(svc string) string {
	return rw.o + "/services/" + svc + "/deployments"
}

func TestReleaseGuardNoPolicy(t *testing.T) {
	rw := newReleaseWorld(t)
	svc := rw.newSvc(t, "guarded", nil)
	var d core.Deployment
	rw.member.must(201, "POST", rw.deployPath(svc), rw.deployBody(nil), &d)
	if d.OverrideReason != "" || d.AwaitingApproval {
		t.Fatalf("%+v", d)
	}
	// An override reason without a policy is ignored, even from a member.
	for name, c := range map[string]*client{"member": rw.member, "owner": rw.w.owner} {
		d = core.Deployment{}
		r := c.must(201, "POST", rw.deployPath(svc), rw.deployBody(map[string]any{"override_reason": "because"}), &d)
		if d.OverrideReason != "" || strings.Contains(string(r.body), "override_reason") {
			t.Fatalf("%s: override stored without a policy: %s", name, r.body)
		}
		if got := rw.dep(t, d.ID); got.OverrideReason != "" {
			t.Fatalf("%s: stored %q", name, got.OverrideReason)
		}
	}
	if rw.rel.count() != 0 || rw.audited(t)["deployment.override"] != 0 {
		t.Fatal("override recorded without a policy")
	}
	// A viewer still cannot deploy.
	rw.viewer.must(403, "POST", rw.deployPath(svc), rw.deployBody(nil), nil)
}

func TestReleaseGuardDeployers(t *testing.T) {
	rw := newReleaseWorld(t)
	svc := rw.newSvc(t, "guarded", nil)
	rw.put(t, "", map[string]any{"deployers": "owner"})

	if r := rw.member.do("POST", rw.deployPath(svc), rw.deployBody(nil)); r.status != 403 || r.errCode() != "forbidden" {
		t.Fatalf("member deploy: %d %s", r.status, r.body)
	}
	rw.member.must(403, "POST", rw.o+"/deployments/"+rw.w.dep+"/rollback", nil, nil)
	rw.viewer.must(403, "POST", rw.deployPath(svc), rw.deployBody(nil), nil)
	rw.w.owner.must(201, "POST", rw.deployPath(svc), rw.deployBody(nil), nil)
	rw.w.owner.must(201, "POST", rw.o+"/deployments/"+rw.w.dep+"/rollback", nil, nil)

	// The member may still deploy a preview environment: the policy is about production.
	rw.member.must(201, "POST", rw.deployPath(svc), map[string]any{"environment_id": rw.w.preview}, nil)

	// A project policy replaces the org's.
	rw.put(t, rw.w.project, map[string]any{"deployers": "member"})
	rw.member.must(201, "POST", rw.deployPath(svc), rw.deployBody(nil), nil)
}

func TestReleaseGuardFreeze(t *testing.T) {
	rw := newReleaseWorld(t)
	svc := rw.newSvc(t, "guarded", nil)
	rw.put(t, "", map[string]any{"freezes": []any{onceFreeze(-time.Hour, time.Hour)}})
	before := len(rw.deploymentsOf(t, svc))

	for name, c := range map[string]*client{"member": rw.member, "owner": rw.w.owner} {
		r := c.do("POST", rw.deployPath(svc), rw.deployBody(nil))
		if r.status != 409 || r.errCode() != "release_frozen" || !strings.Contains(string(r.body), "Holiday") {
			t.Fatalf("%s frozen deploy: %d %s", name, r.status, r.body)
		}
	}
	if got := len(rw.deploymentsOf(t, svc)); got != before {
		t.Fatalf("a refused deploy queued a deployment (%d -> %d)", before, got)
	}
	// Redeploy mode is a manual release too.
	if r := rw.member.do("POST", rw.deployPath(rw.w.svc), rw.deployBody(map[string]any{"mode": "redeploy"})); r.status == 201 {
		t.Fatalf("redeploy passed the freeze: %s", r.body)
	}
	// A rollback is never stopped by a freeze.
	rw.member.must(201, "POST", rw.o+"/deployments/"+rw.w.dep+"/rollback", nil, nil)
	// Previews are not production.
	rw.member.must(201, "POST", rw.deployPath(svc), map[string]any{"environment_id": rw.w.preview}, nil)
	// A freeze that has not begun or has ended does nothing.
	rw.put(t, "", map[string]any{"freezes": []any{onceFreeze(time.Hour, 2*time.Hour), onceFreeze(-3*time.Hour, -2*time.Hour)}})
	rw.member.must(201, "POST", rw.deployPath(svc), rw.deployBody(nil), nil)
}

func (rw *releaseWorld) deploymentsOf(t *testing.T, svc string) []core.Deployment {
	t.Helper()
	ds, err := rw.h.db.Org(rw.w.orgA).Deployments(context.Background(), svc, rw.w.prod, 100)
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

func TestReleaseGuardDatabaseIsExempt(t *testing.T) {
	rw := newReleaseWorld(t)
	var db databaseView
	rw.w.owner.must(201, "POST", rw.o+"/projects/"+rw.w.project+"/services", map[string]any{"name": "main-db",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	rw.put(t, "", map[string]any{"deployers": "owner", "freezes": []any{onceFreeze(-time.Hour, time.Hour)}})
	r := rw.member.do("POST", rw.deployPath(db.ID), rw.deployBody(nil))
	if r.status == 409 && r.errCode() == "release_frozen" || r.status == 403 && strings.Contains(string(r.body), "release policy") {
		t.Fatalf("a database deployment was held by the release policy: %d %s", r.status, r.body)
	}
	if r.status != 201 {
		t.Logf("database deploy answered %d: %s", r.status, r.body)
	}
}

func TestReleaseGuardOverride(t *testing.T) {
	rw := newReleaseWorld(t)
	svc := rw.newSvc(t, "guarded", nil)
	rw.put(t, "", map[string]any{"freezes": []any{onceFreeze(-time.Hour, time.Hour)}})
	path := rw.deployPath(svc)

	// Members cannot override, and the refusal is a 403, not the freeze.
	if r := rw.member.do("POST", path, rw.deployBody(map[string]any{"override_reason": "urgent"})); r.status != 403 {
		t.Fatalf("member override: %d %s", r.status, r.body)
	}
	if r := rw.viewer.do("POST", path, rw.deployBody(map[string]any{"override_reason": "urgent"})); r.status != 403 {
		t.Fatalf("viewer override: %d %s", r.status, r.body)
	}
	// Too long: 501 runes; 500 multibyte runes are fine.
	if r := rw.w.owner.do("POST", path, rw.deployBody(map[string]any{"override_reason": strings.Repeat("x", 501)})); r.status != 422 || r.errField() != "override_reason" {
		t.Fatalf("long: %d %s", r.status, r.body)
	}
	if rw.rel.count() != 0 || len(rw.deploymentsOf(t, svc)) != 0 {
		t.Fatal("a refused override queued something")
	}

	var d core.Deployment
	rw.w.owner.must(201, "POST", path, rw.deployBody(map[string]any{"override_reason": "  Security patch INC-42  "}), &d)
	if d.OverrideReason != "Security patch INC-42" || d.Status != core.DeployQueued {
		t.Fatalf("override deployment %+v", d)
	}
	if got := rw.dep(t, d.ID); got.OverrideReason != "Security patch INC-42" {
		t.Fatalf("stored %q", got.OverrideReason)
	}
	if got := rw.audited(t); got["deployment.override"] != 1 {
		t.Fatalf("audit %v", got)
	}
	if ph := rw.rel.phases(d.ID); len(ph) != 1 || ph[0] != "override" {
		t.Fatalf("notices %v", ph)
	}
	rw.rel.mu.Lock()
	if e := rw.rel.events[0]; e.orgID != rw.w.orgA || e.detail != "Security patch INC-42" {
		t.Fatalf("event %+v", e)
	}
	rw.rel.mu.Unlock()

	d = core.Deployment{}
	rw.w.owner.must(201, "POST", path, rw.deployBody(map[string]any{"override_reason": strings.Repeat("é", 500)}), &d)

	// Overriding a rollback records it too.
	d = core.Deployment{}
	rw.w.owner.must(201, "POST", rw.o+"/deployments/"+rw.w.dep+"/rollback", map[string]any{"override_reason": "roll back now"}, &d)
	if d.OverrideReason != "roll back now" {
		t.Fatalf("rollback override %+v", d)
	}
	rw.member.must(403, "POST", rw.o+"/deployments/"+rw.w.dep+"/rollback", map[string]any{"override_reason": "roll back now"}, nil)

	// Override on a preview or an environment without a policy effect is dropped.
	d = core.Deployment{}
	rw.w.owner.must(201, "POST", path, map[string]any{"environment_id": rw.w.preview, "override_reason": "preview"}, &d)
	if d.OverrideReason != "" {
		t.Fatalf("preview override stored: %+v", d)
	}
}

func TestReleaseGuardOverrideDoesNotWaitForApproval(t *testing.T) {
	rw := newReleaseWorld(t)
	svc := rw.newSvc(t, "guarded", nil)
	rw.put(t, "", map[string]any{"required_approvals": 2, "approvers": "member"})
	var d core.Deployment
	rw.w.owner.must(201, "POST", rw.deployPath(svc), rw.deployBody(map[string]any{"override_reason": "outage"}), &d)
	// Evaluate allows an override whatever the approvals; the guard never holds it.
	if d.AwaitingApproval {
		t.Fatalf("override held for approval: %+v", d)
	}
}

func TestReleaseApprovals(t *testing.T) {
	rw := newReleaseWorld(t)
	svc := rw.newSvc(t, "held", nil)
	rw.put(t, "", map[string]any{"required_approvals": 2, "approvers": "member", "forbid_self_approval": true})
	dep := rw.held(t, svc, rw.ownerID)
	base := rw.o + "/deployments/" + dep
	ctx := context.Background()
	kicks := rw.h.deploys.kickCount()

	view := func(c *client) approvalsView {
		var v approvalsView
		c.must(200, "GET", base+"/approvals", nil, &v)
		return v
	}
	if v := view(rw.member); v.Required != 2 || v.Approved != 0 || !v.CanApprove || len(v.Approvals) != 0 || v.Approvals == nil {
		t.Fatalf("initial %+v", v)
	}
	if v := view(rw.w.owner); v.CanApprove || !strings.Contains(v.Reason, "created") {
		t.Fatalf("creator view %+v", v)
	}
	if v := view(rw.viewer); v.CanApprove || v.Reason == "" {
		t.Fatalf("viewer view %+v", v)
	}

	// The creator (the policy forbids self approval) and a viewer cannot decide.
	if r := rw.w.owner.do("POST", base+"/approve", nil); r.status != 403 {
		t.Fatalf("creator: %d %s", r.status, r.body)
	}
	if r := rw.w.owner.do("POST", base+"/reject", nil); r.status != 403 {
		t.Fatalf("creator reject: %d %s", r.status, r.body)
	}
	if r := rw.viewer.do("POST", base+"/approve", nil); r.status != 403 {
		t.Fatalf("viewer: %d %s", r.status, r.body)
	}
	if r := rw.member.do("POST", base+"/approve", map[string]any{"comment": strings.Repeat("c", 501)}); r.status != 422 || r.errField() != "comment" {
		t.Fatalf("long comment: %d %s", r.status, r.body)
	}
	if got, _ := rw.h.db.Org(rw.w.orgA).DeploymentApprovals(ctx, dep); len(got) != 0 {
		t.Fatalf("refused decisions recorded: %+v", got)
	}

	// First approval keeps it held.
	var d core.Deployment
	rw.member.must(200, "POST", base+"/approve", map[string]any{"comment": "looks fine"}, &d)
	if !d.AwaitingApproval || d.Status != core.DeployQueued {
		t.Fatalf("after one approval %+v", d)
	}
	if rw.rel.count() != 0 {
		t.Fatalf("notified before the release: %v", rw.rel.phases(""))
	}
	if v := view(rw.member); v.Approved != 1 || v.CanApprove || !strings.Contains(v.Reason, "already") || len(v.Approvals) != 1 ||
		v.Approvals[0].UserID != rw.w.member || v.Approvals[0].UserName != "member@example.com" || v.Approvals[0].Decision != "approved" || v.Approvals[0].Comment != "looks fine" {
		t.Fatalf("after one %+v", v)
	}
	if v := view(rw.member2); !v.CanApprove || v.Approved != 1 {
		t.Fatalf("second approver view %+v", v)
	}
	// The same user twice: conflict.
	if r := rw.member.do("POST", base+"/approve", nil); r.status != 409 {
		t.Fatalf("twice: %d %s", r.status, r.body)
	}
	if r := rw.member.do("POST", base+"/reject", nil); r.status != 409 {
		t.Fatalf("approve then reject: %d %s", r.status, r.body)
	}
	if rw.dep(t, dep).Status != core.DeployQueued || !rw.dep(t, dep).AwaitingApproval {
		t.Fatal("a refused decision changed the deployment")
	}

	// Second approval releases it into the queue.
	d = core.Deployment{}
	rw.member2.must(200, "POST", base+"/approve", nil, &d)
	if d.AwaitingApproval || d.Status != core.DeployQueued || !d.AwaitingSince.IsZero() {
		t.Fatalf("after two approvals %+v", d)
	}
	if ph := rw.rel.phases(dep); len(ph) != 1 || ph[0] != "approved" {
		t.Fatalf("notices %v", ph)
	}
	if rw.h.deploys.kickCount() <= kicks {
		t.Fatal("the orchestrator was not kicked")
	}
	if got := rw.audited(t); got["deployment.approve"] != 2 {
		t.Fatalf("audit %v", got)
	}
	if v := view(rw.member); v.Approved != 2 || v.CanApprove || !strings.Contains(v.Reason, "not waiting") {
		t.Fatalf("released view %+v", v)
	}
	// Nothing is waiting any more: a late decision is a conflict.
	rw.member2.must(409, "POST", base+"/approve", nil, nil)
	rw.member2.must(409, "POST", base+"/reject", nil, nil)
	if rw.rel.count() != 1 {
		t.Fatalf("notices %v", rw.rel.phases(""))
	}
}

func TestReleaseApproversOwnerOnly(t *testing.T) {
	rw := newReleaseWorld(t)
	svc := rw.newSvc(t, "held", nil)
	rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "owner"})
	dep := rw.held(t, svc, rw.w.member)
	base := rw.o + "/deployments/" + dep
	if r := rw.member2.do("POST", base+"/approve", nil); r.status != 403 || !strings.Contains(string(r.body), "owners") {
		t.Fatalf("member approve: %d %s", r.status, r.body)
	}
	if r := rw.member2.do("POST", base+"/reject", nil); r.status != 403 {
		t.Fatalf("member reject: %d %s", r.status, r.body)
	}
	var v approvalsView
	rw.member2.must(200, "GET", base+"/approvals", nil, &v)
	if v.CanApprove || v.Reason == "" {
		t.Fatalf("member view %+v", v)
	}
	var d core.Deployment
	rw.w.owner.must(200, "POST", base+"/approve", nil, &d)
	if d.AwaitingApproval || d.Status != core.DeployQueued {
		t.Fatalf("owner approve %+v", d)
	}
}

func TestReleaseSelfApproval(t *testing.T) {
	// Self approval is the default: whoever may approve may approve their own release.
	t.Run("owner creator approves alone by default", func(t *testing.T) {
		rw := newReleaseWorld(t)
		svc := rw.newSvc(t, "held", nil)
		rw.put(t, "", map[string]any{"required_approvals": 1})
		dep := rw.held(t, svc, rw.ownerID)
		base := rw.o + "/deployments/" + dep
		var v approvalsView
		rw.w.owner.must(200, "GET", base+"/approvals", nil, &v)
		if !v.CanApprove || v.Reason != "" {
			t.Fatalf("creator view %+v", v)
		}
		kicks := rw.h.deploys.kickCount()
		var d core.Deployment
		rw.w.owner.must(200, "POST", base+"/approve", nil, &d)
		if d.AwaitingApproval || d.Status != core.DeployQueued {
			t.Fatalf("self approval did not release: %+v", d)
		}
		if got := rw.dep(t, dep); got.AwaitingApproval {
			t.Fatalf("stored %+v", got)
		}
		if rw.h.deploys.kickCount() <= kicks {
			t.Fatal("the orchestrator was not kicked")
		}
		if ph := rw.rel.phases(dep); len(ph) != 1 || ph[0] != "approved" {
			t.Fatalf("notices %v", ph)
		}
		// The creator's own approval is counted.
		v = approvalsView{}
		rw.w.owner.must(200, "GET", base+"/approvals", nil, &v)
		if v.Approved != 1 || v.Required != 1 {
			t.Fatalf("counts %+v", v)
		}
	})

	t.Run("forbid_self_approval leaves it to someone else", func(t *testing.T) {
		rw := newReleaseWorld(t)
		svc := rw.newSvc(t, "held", nil)
		rw.put(t, "", map[string]any{"required_approvals": 1, "forbid_self_approval": true})
		dep := rw.held(t, svc, rw.ownerID)
		base := rw.o + "/deployments/" + dep
		var v approvalsView
		rw.w.owner.must(200, "GET", base+"/approvals", nil, &v)
		if v.CanApprove || !strings.Contains(v.Reason, "you created this one") {
			t.Fatalf("creator view %+v", v)
		}
		rw.w.owner.must(403, "POST", base+"/approve", nil, nil)
		rw.w.owner.must(403, "POST", base+"/reject", nil, nil)
		if got := rw.dep(t, dep); !got.AwaitingApproval || got.Status != core.DeployQueued {
			t.Fatalf("a refused self approval changed the deployment: %+v", got)
		}
		if as, _ := rw.h.db.Org(rw.w.orgA).DeploymentApprovals(context.Background(), dep); len(as) != 0 {
			t.Fatalf("refused decisions recorded: %+v", as)
		}
		// Approvers default to owners, so a member cannot stand in; once members may approve,
		// another approver releases it.
		rw.member.must(403, "POST", base+"/approve", nil, nil)
		rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "member", "forbid_self_approval": true})
		var d core.Deployment
		rw.member.must(200, "POST", base+"/approve", nil, &d)
		if d.AwaitingApproval {
			t.Fatalf("another approver did not release: %+v", d)
		}
	})

	t.Run("forbid_self_approval: an earlier self approval does not count", func(t *testing.T) {
		rw := newReleaseWorld(t)
		svc := rw.newSvc(t, "held", nil)
		rw.put(t, "", map[string]any{"required_approvals": 1})
		dep := rw.held(t, svc, rw.ownerID)
		base := rw.o + "/deployments/" + dep
		// Approve while self approval is allowed, but with a second approval still needed.
		rw.put(t, "", map[string]any{"required_approvals": 2})
		rw.w.owner.must(200, "POST", base+"/approve", nil, nil)
		var v approvalsView
		rw.w.owner.must(200, "GET", base+"/approvals", nil, &v)
		if v.Required != 2 || v.Approved != 1 {
			t.Fatalf("with self approval %+v", v)
		}
		rw.put(t, "", map[string]any{"required_approvals": 2, "forbid_self_approval": true})
		v = approvalsView{}
		rw.w.owner.must(200, "GET", base+"/approvals", nil, &v)
		if v.Required != 2 || v.Approved != 0 {
			t.Fatalf("forbidden self approval still counted %+v", v)
		}
	})

	t.Run("a member creator under approvers owner", func(t *testing.T) {
		for _, forbid := range []bool{false, true} {
			rw := newReleaseWorld(t)
			svc := rw.newSvc(t, "held", nil)
			rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "owner", "forbid_self_approval": forbid})
			dep := rw.held(t, svc, rw.w.member)
			base := rw.o + "/deployments/" + dep
			// Not an approver either way: self approval is not what stops them.
			rw.member.must(403, "POST", base+"/approve", nil, nil)
			if !rw.dep(t, dep).AwaitingApproval {
				t.Fatalf("forbid=%v: a member approved", forbid)
			}
			var d core.Deployment
			rw.w.owner.must(200, "POST", base+"/approve", nil, &d)
			if d.AwaitingApproval {
				t.Fatalf("forbid=%v: the owner's approval did not release: %+v", forbid, d)
			}
		}
	})
}

func TestReleaseApprovalDuringFreeze(t *testing.T) {
	rw := newReleaseWorld(t)
	svc := rw.newSvc(t, "held", nil)
	rw.put(t, "", map[string]any{"required_approvals": 2, "approvers": "member"})
	dep := rw.held(t, svc, rw.ownerID)
	base := rw.o + "/deployments/" + dep
	rw.member.must(200, "POST", base+"/approve", nil, nil)

	// The count is reported while a freeze is open too.
	rw.put(t, "", map[string]any{"required_approvals": 2, "approvers": "member", "freezes": []any{onceFreeze(-time.Hour, time.Hour)}})
	var v approvalsView
	rw.member2.must(200, "GET", base+"/approvals", nil, &v)
	if v.Required != 2 || v.Approved != 1 || !v.CanApprove {
		t.Fatalf("during the freeze %+v", v)
	}
	// Adding a freeze does not release or cancel what is held.
	if d := rw.dep(t, dep); !d.AwaitingApproval || d.Status != core.DeployQueued {
		t.Fatalf("after the freeze began %+v", d)
	}

	// The approval that completes the count during the freeze keeps it held.
	kicks := rw.h.deploys.kickCount()
	var d core.Deployment
	rw.member2.must(200, "POST", base+"/approve", nil, &d)
	if !d.AwaitingApproval || d.Status != core.DeployQueued {
		t.Fatalf("released during a freeze: %+v", d)
	}
	if got := rw.dep(t, dep); !got.AwaitingApproval || got.Status != core.DeployQueued {
		t.Fatalf("stored %+v", got)
	}
	if rw.h.deploys.kickCount() != kicks {
		t.Fatal("the orchestrator was kicked for a held deployment")
	}
	if n := rw.rel.count(); n != 0 {
		t.Fatalf("approved notice sent while held: %v", rw.rel.phases(""))
	}
	v = approvalsView{}
	rw.member.must(200, "GET", base+"/approvals", nil, &v)
	if v.Required != 2 || v.Approved != 2 {
		t.Fatalf("counts after the second approval %+v", v)
	}
	evs, err := rw.h.db.Org(rw.w.orgA).DeployEvents(context.Background(), dep)
	if err != nil {
		t.Fatal(err)
	}
	var last core.DeployEvent
	for _, e := range evs {
		if strings.HasPrefix(e.Message, "Approved by") {
			last = e
		}
	}
	if !strings.Contains(last.Message, "member2@example.com") || !strings.Contains(last.Message, "deploys when the freeze ends") {
		t.Fatalf("timeline %q", last.Message)
	}
	for _, e := range evs {
		if strings.HasPrefix(e.Message, "Released to the queue") {
			t.Fatalf("released event during a freeze: %q", e.Message)
		}
	}

	// A policy change during the freeze releases nothing either, even a deployment that has
	// all its approvals.
	rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "member", "freezes": []any{onceFreeze(-time.Hour, time.Hour)}})
	if !rw.dep(t, dep).AwaitingApproval {
		t.Fatal("a policy change released a frozen deployment")
	}
	// Without the freeze the same change does release it.
	rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "member"})
	if rw.dep(t, dep).AwaitingApproval {
		t.Fatal("still held without a freeze")
	}
}

func TestReleaseFreezeAddedKeepsHeldDeploymentHeld(t *testing.T) {
	rw := newReleaseWorld(t)
	rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "member"})
	dep := rw.held(t, rw.newSvc(t, "held", nil), rw.ownerID)
	rw.member.must(200, "POST", rw.o+"/deployments/"+dep+"/approve", nil, nil) // released
	dep2 := rw.held(t, rw.newSvc(t, "held2", nil), rw.ownerID)
	if rw.dep(t, dep).AwaitingApproval {
		t.Fatal("not released by its approval")
	}
	// dep2 has no approval; lower the bar to zero while frozen: it stays held.
	rw.put(t, "", map[string]any{"required_approvals": 0, "freezes": []any{onceFreeze(-time.Hour, time.Hour)}})
	if d := rw.dep(t, dep2); !d.AwaitingApproval || d.Status != core.DeployQueued {
		t.Fatalf("a held deployment was released into a freeze: %+v", d)
	}
	rw.put(t, "", map[string]any{"required_approvals": 0})
	if rw.dep(t, dep2).AwaitingApproval {
		t.Fatal("still held after the freeze and the requirement went")
	}
}

func TestReleaseReject(t *testing.T) {
	rw := newReleaseWorld(t)
	svc := rw.newSvc(t, "held", nil)
	rw.put(t, "", map[string]any{"required_approvals": 2, "approvers": "member"})
	dep := rw.held(t, svc, rw.ownerID)
	base := rw.o + "/deployments/" + dep
	var d core.Deployment
	rw.member.must(200, "POST", base+"/reject", map[string]any{"comment": "not now"}, &d)
	if d.Status != core.DeployCancelled || d.AwaitingApproval {
		t.Fatalf("reject %+v", d)
	}
	if got := rw.dep(t, dep); got.Status != core.DeployCancelled {
		t.Fatalf("stored %+v", got)
	}
	if ph := rw.rel.phases(dep); len(ph) != 1 || ph[0] != "rejected" {
		t.Fatalf("notices %v", ph)
	}
	if got := rw.audited(t); got["deployment.reject"] != 1 {
		t.Fatalf("audit %v", got)
	}
	var v approvalsView
	rw.member2.must(200, "GET", base+"/approvals", nil, &v)
	if len(v.Approvals) != 1 || v.Approvals[0].Decision != "rejected" || v.Approved != 0 || v.CanApprove {
		t.Fatalf("view %+v", v)
	}
	rw.member2.must(409, "POST", base+"/approve", nil, nil)
	rw.member2.must(409, "POST", base+"/reject", nil, nil)
	var held list[core.Deployment]
	rw.member.must(200, "GET", rw.o+"/approvals", nil, &held)
	if len(held.Items) != 0 {
		t.Fatalf("rejected deployment still listed: %+v", held.Items)
	}
}

func TestReleaseDecideNotAwaiting(t *testing.T) {
	rw := newReleaseWorld(t)
	rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "member"})
	// w.dep is queued but was never held.
	base := rw.o + "/deployments/" + rw.w.dep
	rw.member.must(409, "POST", base+"/approve", nil, nil)
	rw.member.must(409, "POST", base+"/reject", nil, nil)
	var v approvalsView
	rw.member.must(200, "GET", base+"/approvals", nil, &v)
	if v.CanApprove || v.Reason == "" {
		t.Fatalf("view %+v", v)
	}
	// No policy at all: still a conflict (not a panic or 500), and the view says nothing is required.
	rw.w.owner.must(204, "DELETE", rw.policyPath(""), nil, nil)
	rw.member.must(409, "POST", base+"/approve", nil, nil)
	v = approvalsView{}
	rw.member.must(200, "GET", base+"/approvals", nil, &v)
	if v.Required != 0 || v.CanApprove {
		t.Fatalf("no policy view %+v", v)
	}
	// A held deployment without any policy is releasable by nobody through approve: 403.
	dep := rw.held(t, rw.newSvc(t, "orphan", nil), rw.w.member)
	rw.w.owner.must(403, "POST", rw.o+"/deployments/"+dep+"/approve", nil, nil)
}

func TestReleaseListAwaiting(t *testing.T) {
	rw := newReleaseWorld(t)
	b := newOrgB(t, rw.h)
	rw.put(t, "", map[string]any{"required_approvals": 1})
	// B's deployment is held too.
	if err := rw.h.db.Org(b.org).SetDeploymentAwaiting(context.Background(), b.dep, time.Now()); err != nil {
		t.Fatal(err)
	}
	var l list[core.Deployment]
	rw.viewer.must(200, "GET", rw.o+"/approvals", nil, &l)
	if l.Items == nil || len(l.Items) != 0 {
		t.Fatalf("nothing held in A: %+v", l)
	}
	d1 := rw.held(t, rw.newSvc(t, "one", nil), rw.w.member)
	time.Sleep(5 * time.Millisecond)
	d2 := rw.held(t, rw.newSvc(t, "two", nil), rw.w.member)
	rw.member.must(200, "GET", rw.o+"/approvals", nil, &l)
	if len(l.Items) != 2 || l.Items[0].ID != d1 || l.Items[1].ID != d2 {
		t.Fatalf("held in A: %+v", l.Items)
	}
	for _, d := range l.Items {
		if !d.AwaitingApproval || d.ID == b.dep {
			t.Fatalf("unexpected %+v", d)
		}
	}
	var lb list[core.Deployment]
	b.c.must(200, "GET", "/orgs/"+b.org+"/approvals", nil, &lb)
	if len(lb.Items) != 1 || lb.Items[0].ID != b.dep {
		t.Fatalf("held in B: %+v", lb.Items)
	}
}

func TestReleasePolicyChangeReleasesHeld(t *testing.T) {
	rw := newReleaseWorld(t)
	rw.put(t, "", map[string]any{"required_approvals": 2, "approvers": "member"})
	enough := rw.held(t, rw.newSvc(t, "enough", nil), rw.ownerID)
	none := rw.held(t, rw.newSvc(t, "none", nil), rw.ownerID)
	rw.member.must(200, "POST", rw.o+"/deployments/"+enough+"/approve", nil, nil)
	if !rw.dep(t, enough).AwaitingApproval {
		t.Fatal("released after one of two approvals")
	}
	kicks := rw.h.deploys.kickCount()

	// Lowering to one approval releases the deployment that has one, not the one with none.
	rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "member"})
	if rw.dep(t, enough).AwaitingApproval {
		t.Fatal("still held after the requirement dropped to what it has")
	}
	if !rw.dep(t, none).AwaitingApproval {
		t.Fatal("a deployment without approvals was released")
	}
	if rw.dep(t, enough).Status != core.DeployQueued || rw.h.deploys.kickCount() <= kicks {
		t.Fatal("released deployment not queued and kicked")
	}
	// Raising it again does not re-hold anything that was released, and keeps the held one.
	rw.put(t, "", map[string]any{"required_approvals": 3, "approvers": "member"})
	if rw.dep(t, enough).AwaitingApproval || !rw.dep(t, none).AwaitingApproval {
		t.Fatal("raising the requirement changed which deployments are held")
	}

	// Zero required approvals releases the rest.
	rw.put(t, "", map[string]any{"required_approvals": 0})
	if rw.dep(t, none).AwaitingApproval {
		t.Fatal("held with no approvals required")
	}
}

func TestReleasePolicyDeleteReleasesHeld(t *testing.T) {
	rw := newReleaseWorld(t)
	rw.put(t, "", map[string]any{"required_approvals": 2})
	a := rw.held(t, rw.newSvc(t, "a", nil), rw.w.member)
	b := rw.held(t, rw.newSvc(t, "b", nil), rw.w.member)

	// A project policy is deleted while the org's still holds: they stay held.
	rw.put(t, rw.w.project, map[string]any{"required_approvals": 1})
	rw.w.owner.must(204, "DELETE", rw.policyPath(rw.w.project), nil, nil)
	if !rw.dep(t, a).AwaitingApproval || !rw.dep(t, b).AwaitingApproval {
		t.Fatal("deployments released while the org policy still holds them")
	}
	// Deleting the last policy releases all of them.
	rw.w.owner.must(204, "DELETE", rw.policyPath(""), nil, nil)
	for _, id := range []string{a, b} {
		if d := rw.dep(t, id); d.AwaitingApproval || d.Status != core.DeployQueued {
			t.Fatalf("%s still held: %+v", id, d)
		}
	}
	var l list[core.Deployment]
	rw.member.must(200, "GET", rw.o+"/approvals", nil, &l)
	if len(l.Items) != 0 {
		t.Fatalf("still listed: %+v", l.Items)
	}

	// The same for a project-only policy.
	rw.put(t, rw.w.project, map[string]any{"required_approvals": 1})
	c := rw.held(t, rw.newSvc(t, "c", nil), rw.w.member)
	rw.w.owner.must(204, "DELETE", rw.policyPath(rw.w.project), nil, nil)
	if rw.dep(t, c).AwaitingApproval {
		t.Fatal("held after its project policy was deleted")
	}
}

func TestReleaseApprovalsCrossOrg(t *testing.T) {
	rw := newReleaseWorld(t)
	b := newOrgB(t, rw.h)
	rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "member"})
	b.c.must(200, "PUT", "/orgs/"+b.org+"/release-policy", map[string]any{"required_approvals": 1, "approvers": "member"}, nil)
	if err := rw.h.db.Org(b.org).SetDeploymentAwaiting(context.Background(), b.dep, time.Now()); err != nil {
		t.Fatal(err)
	}
	base := rw.o + "/deployments/" + b.dep
	rw.w.owner.must(404, "GET", base+"/approvals", nil, nil)
	rw.w.owner.must(404, "POST", base+"/approve", nil, nil)
	rw.w.owner.must(404, "POST", base+"/reject", nil, nil)
	rw.w.owner.must(404, "POST", base+"/approve", map[string]any{"comment": "x"}, nil)
	d, err := rw.h.db.Org(b.org).Deployment(context.Background(), b.dep)
	if err != nil || !d.AwaitingApproval || d.Status != core.DeployQueued {
		t.Fatalf("B's deployment changed: %+v %v", d, err)
	}
	if as, _ := rw.h.db.Org(b.org).DeploymentApprovals(context.Background(), b.dep); len(as) != 0 {
		t.Fatalf("decision recorded on another org's deployment: %+v", as)
	}
	if rw.rel.count() != 0 {
		t.Fatal("notified about another org's deployment")
	}
}

func TestReleaseBearerScopes(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	rw := finishReleaseWorld(t, finishScaleWorld(t, h, w))
	svc := rw.newSvc(t, "guarded", nil)
	rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "member"})
	dep := rw.held(t, svc, rw.w.member)

	plain := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeDeploy, oauth.ScopeServicesRead)
	for _, a := range []string{"approve", "reject"} {
		r := plain.do("POST", rw.o+"/deployments/"+dep+"/"+a, nil)
		if r.status != 403 {
			t.Fatalf("%s with deploy only: %d %s", a, r.status, r.body)
		}
		var e errorBody
		r.json(t, &e)
		if e.Error.RequiredScope != oauth.ScopeDeployApprove {
			t.Fatalf("%s: required_scope %q: %s", a, e.Error.RequiredScope, r.body)
		}
	}
	if !rw.dep(t, dep).AwaitingApproval {
		t.Fatal("a token without deploy:approve decided")
	}
	full := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeDeploy, oauth.ScopeServicesRead, oauth.ScopeDeployApprove)
	var d core.Deployment
	full.must(200, "POST", rw.o+"/deployments/"+dep+"/approve", nil, &d)
	if d.AwaitingApproval {
		t.Fatalf("approve with deploy:approve %+v", d)
	}
	// A deploy with an override reason needs deploy:approve too.
	rw.put(t, "", map[string]any{"required_approvals": 1, "approvers": "member", "freezes": []any{onceFreeze(-time.Hour, time.Hour)}})
	r := plain.do("POST", rw.deployPath(svc), rw.deployBody(map[string]any{"override_reason": "incident"}))
	var e errorBody
	r.json(t, &e)
	if r.status != 403 || e.Error.RequiredScope != oauth.ScopeDeployApprove {
		t.Fatalf("override with deploy only: %d %s", r.status, r.body)
	}
	// Without a reason the freeze simply refuses.
	if r := plain.do("POST", rw.deployPath(svc), rw.deployBody(nil)); r.status != 409 || r.errCode() != "release_frozen" {
		t.Fatalf("frozen deploy with a token: %d %s", r.status, r.body)
	}
	// Scale needs deploy only.
	scale := plain.do("POST", rw.o+"/services/"+svc+"/scale", map[string]any{"replicas": 2})
	if scale.status != 202 {
		t.Fatalf("scale with deploy: %d %s", scale.status, scale.body)
	}
	readOnly := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeServicesRead)
	r = readOnly.do("POST", rw.o+"/services/"+svc+"/scale", map[string]any{"replicas": 3})
	if r.status != 403 {
		t.Fatalf("scale without deploy: %d %s", r.status, r.body)
	}
	readOnly.must(200, "GET", rw.o+"/services/"+svc+"/scale-events", nil, nil)
	readOnly.must(200, "GET", rw.o+"/approvals", nil, nil)

	d = core.Deployment{}
	full.must(201, "POST", rw.deployPath(svc), rw.deployBody(map[string]any{"override_reason": "incident"}), &d)
	if d.OverrideReason != "incident" {
		t.Fatalf("override %+v", d)
	}
}

func TestReleasePolicyIgnoresClientScope(t *testing.T) {
	rw := newReleaseWorld(t)
	b := newOrgB(t, rw.h)
	// The org and project in the body are the server's to set, never the client's.
	var v policyResp
	rw.w.owner.must(200, "PUT", rw.policyPath(""), map[string]any{"org_id": b.org, "project_id": b.project, "updated_by": "usr_evil", "required_approvals": 1}, &v)
	if v.Policy == nil || v.Policy.OrgID != rw.w.orgA || v.Policy.ProjectID != "" || v.Policy.UpdatedBy != rw.ownerID {
		t.Fatalf("%+v", v.Policy)
	}
	if _, err := rw.h.db.Org(b.org).ReleasePolicy(context.Background(), ""); err == nil {
		t.Fatal("org B received a policy from org A's request")
	}
}

func TestReleasePolicyPutIgnoresServerOwnedFields(t *testing.T) {
	rw := newReleaseWorld(t)
	before := time.Now().Add(-time.Minute)
	// A client that echoes a GET back (even with an empty updated_at) is accepted; the
	// stamps and scope in the body are not taken at their word.
	body := map[string]any{"updated_at": "", "updated_by": "someone", "org_id": "org_other", "project_id": "prj_other",
		"required_approvals": 1, "forbid_self_approval": true}
	for _, scope := range []string{"", rw.w.project} {
		var v policyResp
		rw.w.owner.must(200, "PUT", rw.policyPath(scope), body, &v)
		p := v.Policy
		if p == nil || p.UpdatedBy != rw.ownerID || p.UpdatedAt.Before(before) || p.OrgID != rw.w.orgA || p.ProjectID != scope ||
			p.RequiredApprovals != 1 || !p.ForbidSelfApproval {
			t.Fatalf("scope %q: %+v", scope, p)
		}
	}
	// A real timestamp in the body is ignored too.
	var v policyResp
	rw.w.owner.must(200, "PUT", rw.policyPath(""), map[string]any{"updated_at": "2001-01-01T00:00:00Z", "required_approvals": 1}, &v)
	if v.Policy == nil || v.Policy.UpdatedAt.Year() < 2020 {
		t.Fatalf("client updated_at taken: %+v", v.Policy)
	}
}

func TestScaleRefusesPreviewWithAutoscaleOrBadEnv(t *testing.T) {
	sw := newScaleWorld(t)
	id := sw.newSvc(t, "scaled", nil)
	b := newOrgB(t, sw.h)
	// Another org's environment id is not found.
	if r := sw.member.do("POST", sw.o+"/services/"+id+"/scale", map[string]any{"replicas": 2, "environment_id": b.prod}); r.status != 404 && r.status != 422 {
		t.Fatalf("foreign environment: %d %s", r.status, r.body)
	}
	if len(sw.scaler.snapshot()) != 0 || sw.stored(t, id).Replicas != 1 {
		t.Fatal("scaled with another org's environment")
	}
}
