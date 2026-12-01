package memstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func newScaleStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s := New()
	for _, org := range []string{"org_a", "org_b"} {
		if err := s.System().CreateOrg(ctx, &core.Org{ID: org}, "usr", nil); err != nil {
			t.Fatal(err)
		}
		os := s.Org(org)
		if _, err := os.CreateProject(ctx, &core.Project{ID: "prj_" + org}); err != nil {
			t.Fatal(err)
		}
		if err := os.CreateService(ctx, &core.Service{ID: "svc_" + org, ProjectID: "prj_" + org, Replicas: 1}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func queued(t *testing.T, s *Store, id string) {
	t.Helper()
	d := &core.Deployment{ID: id, ServiceID: "svc_org_a", EnvironmentID: "env_prj_org_a", ProjectID: "prj_org_a", Status: core.DeployQueued, OverrideReason: "hotfix"}
	if err := s.Org("org_a").CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}
}

func TestAutoscaleCopiedAndReplicas(t *testing.T) {
	ctx := context.Background()
	s := newScaleStore(t)
	a := s.Org("org_a")
	sv, _ := a.Service(ctx, "svc_org_a")
	sv.Autoscale = &core.Autoscale{Min: 1, Max: 4, CPUPercent: 70}
	if err := a.UpdateService(ctx, sv); err != nil {
		t.Fatal(err)
	}
	sv.Autoscale.Max = 9 // must not leak into the store
	got, _ := a.Service(ctx, "svc_org_a")
	if got.Autoscale == nil || got.Autoscale.Max != 4 {
		t.Fatalf("stored autoscale shared with caller: %+v", got.Autoscale)
	}
	got.Autoscale.Max = 7
	if again, _ := a.Service(ctx, "svc_org_a"); again.Autoscale.Max != 4 {
		t.Fatal("returned autoscale shared with the store")
	}
	if l, _ := s.System().AutoscaledServices(ctx); len(l) != 1 || l[0].ID != "svc_org_a" {
		t.Fatalf("AutoscaledServices: %+v", l)
	}
	if err := a.SetServiceReplicas(ctx, "svc_org_a", 3); err != nil {
		t.Fatal(err)
	}
	got, _ = a.Service(ctx, "svc_org_a")
	if got.Replicas != 3 || got.Autoscale == nil || got.Autoscale.CPUPercent != 70 {
		t.Fatalf("SetServiceReplicas changed more than replicas: %+v", got)
	}
	if err := s.Org("org_b").SetServiceReplicas(ctx, "svc_org_a", 5); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org replicas: %v", err)
	}
}

func TestScaleEvents(t *testing.T) {
	ctx := context.Background()
	s := newScaleStore(t)
	a, b := s.Org("org_a"), s.Org("org_b")
	base := time.Now().Add(-time.Hour)
	for i := range 4 {
		e := &core.ScaleEvent{ServiceID: "svc_org_a", EnvironmentID: "env_prj_org_a", From: i, To: i + 1, Actor: "usr", At: base.Add(time.Duration(i) * time.Minute)}
		if err := a.AddScaleEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	l, _ := a.ScaleEvents(ctx, "svc_org_a", 3)
	if len(l) != 3 || l[0].From != 3 || l[2].From != 1 || l[0].OrgID != "org_a" {
		t.Fatalf("newest first with limit: %+v", l)
	}
	if err := b.AddScaleEvent(ctx, &core.ScaleEvent{ServiceID: "svc_org_a", EnvironmentID: "env_prj_org_b"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org service: %v", err)
	}
	if err := a.AddScaleEvent(ctx, &core.ScaleEvent{ServiceID: "svc_org_a", EnvironmentID: "env_prj_org_b"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("foreign environment: %v", err)
	}
	if l, _ := b.ScaleEvents(ctx, "svc_org_a", 0); len(l) != 0 {
		t.Fatalf("B sees A's events: %+v", l)
	}
	if err := s.System().PruneScaleEvents(ctx, base.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if l, _ := a.ScaleEvents(ctx, "svc_org_a", 0); len(l) != 2 {
		t.Fatalf("after prune: %+v", l)
	}
	if err := a.DeleteService(ctx, "svc_org_a"); err != nil {
		t.Fatal(err)
	}
	if len(s.scale.events["svc_org_a"]) != 0 {
		t.Fatal("scale events survived service delete")
	}
}

func TestDeploymentHold(t *testing.T) {
	ctx := context.Background()
	s := newScaleStore(t)
	a, b := s.Org("org_a"), s.Org("org_b")
	queued(t, s, "dep_1")
	if d, _ := a.Deployment(ctx, "dep_1"); d.OverrideReason != "hotfix" || d.AwaitingApproval {
		t.Fatalf("created: %+v", d)
	}
	if err := b.SetDeploymentAwaiting(ctx, "dep_1", time.Now()); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org hold: %v", err)
	}
	if err := a.SetDeploymentAwaiting(ctx, "dep_1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if q, _ := s.System().QueuedDeployments(ctx, 0); len(q) != 0 {
		t.Fatalf("held deployment is queued: %v", q)
	}
	if h, _ := a.AwaitingDeployments(ctx); len(h) != 1 || !h[0].AwaitingApproval {
		t.Fatalf("org awaiting: %+v", h)
	}
	if h, _ := b.AwaitingDeployments(ctx); len(h) != 0 {
		t.Fatalf("B awaiting: %+v", h)
	}
	if h, _ := s.System().AwaitingDeployments(ctx); len(h) != 1 || h[0] != [2]string{"org_a", "dep_1"} {
		t.Fatalf("system awaiting: %v", h)
	}
	if d, _ := a.Deployment(ctx, "dep_1"); !d.AwaitingApproval {
		t.Fatal("AwaitingApproval not derived")
	}
	// Moving on clears the derived flag and the hold lists.
	if err := a.UpdateDeploymentStatus(ctx, "dep_1", core.DeployQueued, core.DeployCancelled, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if d, _ := a.Deployment(ctx, "dep_1"); d.AwaitingApproval {
		t.Fatal("cancelled deployment still awaiting")
	}
	if h, _ := a.AwaitingDeployments(ctx); len(h) != 0 {
		t.Fatalf("cancelled in awaiting: %+v", h)
	}
	if err := a.SetDeploymentAwaiting(ctx, "dep_1", time.Time{}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("non-queued hold: %v", err)
	}
	// Releasing puts a queued one back.
	queued(t, s, "dep_2")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(a.SetDeploymentAwaiting(ctx, "dep_2", time.Now()))
	must(a.SetDeploymentAwaiting(ctx, "dep_2", time.Time{}))
	// Releasing a non-awaiting deployment must conflict (CAS).
	if err := a.SetDeploymentAwaiting(ctx, "dep_2", time.Time{}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("release non-awaiting: %v, want ErrConflict", err)
	}
	// RejectAwaitingDeployment requires awaiting_since != 0.
	if err := a.RejectAwaitingDeployment(ctx, "dep_2", "rejected", time.Now()); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("reject non-awaiting: %v, want ErrConflict", err)
	}
	if q, _ := s.System().QueuedDeployments(ctx, 0); len(q) != 1 || q[0][1] != "dep_2" {
		t.Fatalf("released not queued: %v", q)
	}
	// PutChatIdentity conflict parity & ID preservation (P1-9).
	must(s.System().CreateUser(ctx, &core.User{ID: "u1", Email: "u1@example.com"}))
	must(s.System().CreateUser(ctx, &core.User{ID: "u2", Email: "u2@example.com"}))
	c1 := &store.ChatIdentity{UserID: "u1", Provider: "slack", WorkspaceID: "T1", ExternalUserID: "U1", DisplayName: "alice"}
	must(s.System().PutChatIdentity(ctx, c1))
	origID := c1.ID
	c1Upd := &store.ChatIdentity{UserID: "u1", Provider: "slack", WorkspaceID: "T1", ExternalUserID: "U1", DisplayName: "alice2"}
	must(s.System().PutChatIdentity(ctx, c1Upd))
	if c1Upd.ID != origID {
		t.Fatalf("memstore PutChatIdentity changed ID from %q to %q", origID, c1Upd.ID)
	}
	if err := s.System().PutChatIdentity(ctx, &store.ChatIdentity{UserID: "u2", Provider: "slack", WorkspaceID: "T1", ExternalUserID: "U1"}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("memstore PutChatIdentity cross-user = %v, want ErrConflict", err)
	}
}

func TestDeploymentApprovals(t *testing.T) {
	ctx := context.Background()
	s := newScaleStore(t)
	a, b := s.Org("org_a"), s.Org("org_b")
	queued(t, s, "dep_1")
	t0 := time.Now()
	for _, x := range []core.DeploymentApproval{
		{DeploymentID: "dep_1", UserID: "u2", Decision: core.ApprovalApproved, At: t0.Add(time.Minute)},
		{DeploymentID: "dep_1", UserID: "u1", Decision: core.ApprovalRejected, At: t0},
	} {
		if err := a.AddDeploymentApproval(ctx, &x); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.AddDeploymentApproval(ctx, &core.DeploymentApproval{DeploymentID: "dep_1", UserID: "u1", Decision: core.ApprovalApproved}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := b.AddDeploymentApproval(ctx, &core.DeploymentApproval{DeploymentID: "dep_1", UserID: "u3"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org: %v", err)
	}
	l, _ := a.DeploymentApprovals(ctx, "dep_1")
	if len(l) != 2 || l[0].UserID != "u1" || l[1].UserID != "u2" {
		t.Fatalf("order: %+v", l)
	}
	if l, _ := b.DeploymentApprovals(ctx, "dep_1"); len(l) != 0 {
		t.Fatalf("B sees approvals: %+v", l)
	}
}

func TestReleasePolicy(t *testing.T) {
	ctx := context.Background()
	s := newScaleStore(t)
	a, b := s.Org("org_a"), s.Org("org_b")
	for _, proj := range []string{"", "prj_org_a"} {
		if _, err := a.ReleasePolicy(ctx, proj); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("empty %q: %v", proj, err)
		}
		if err := a.PutReleasePolicy(ctx, &core.ReleasePolicy{ProjectID: proj, RequiredApprovals: 1, UpdatedBy: "u1"}); err != nil {
			t.Fatal(err)
		}
		p, err := a.ReleasePolicy(ctx, proj)
		if err != nil || p.RequiredApprovals != 1 || p.OrgID != "org_a" || p.ProjectID != proj || p.UpdatedBy != "u1" ||
			p.UpdatedAt.IsZero() || p.Deployers != core.RoleMember || p.Approvers != core.RoleOwner || p.ApprovalTimeoutHours != 24 || p.Freezes == nil {
			t.Fatalf("get %q: %+v %v", proj, p, err)
		}
		if err := a.PutReleasePolicy(ctx, &core.ReleasePolicy{ProjectID: proj, RequiredApprovals: 2}); err != nil {
			t.Fatal(err)
		}
		if p, _ := a.ReleasePolicy(ctx, proj); p.RequiredApprovals != 2 {
			t.Fatalf("overwrite: %+v", p)
		}
	}
	if err := b.PutReleasePolicy(ctx, &core.ReleasePolicy{ProjectID: "prj_org_a"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("foreign project: %v", err)
	}
	if _, err := b.ReleasePolicy(ctx, "prj_org_a"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("B reads A: %v", err)
	}
	if err := b.DeleteReleasePolicy(ctx, "prj_org_a"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("B deletes A: %v", err)
	}
	if err := a.DeleteReleasePolicy(ctx, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteReleasePolicy(ctx, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if err := a.DeleteProject(ctx, "prj_org_a"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ReleasePolicy(ctx, "prj_org_a"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("policy survived project delete: %v", err)
	}
}

func TestReassignInstances(t *testing.T) {
	ctx := context.Background()
	s := newScaleStore(t)
	a, b := s.Org("org_a"), s.Org("org_b")
	queued(t, s, "dep_1")
	queued(t, s, "dep_2")
	if err := a.CreateService(ctx, &core.Service{ID: "svc_other", ProjectID: "prj_org_a", Replicas: 1}); err != nil {
		t.Fatal(err)
	}
	if err := a.CreateDeployment(ctx, &core.Deployment{ID: "dep_other", ServiceID: "svc_other", EnvironmentID: "env_prj_org_a", Status: core.DeployQueued}); err != nil {
		t.Fatal(err)
	}
	inst := func(id, dep, svc string) {
		t.Helper()
		if err := a.CreateInstance(ctx, &core.Instance{ID: id, DeploymentID: dep, ServiceID: svc, EnvironmentID: "env_prj_org_a"}); err != nil {
			t.Fatal(err)
		}
	}
	inst("i1", "dep_1", "svc_org_a")
	inst("i2", "dep_1", "svc_org_a")
	inst("ix", "dep_other", "svc_other")

	for name, tc := range map[string]struct {
		st interface {
			ReassignInstances(context.Context, []string, string) error
		}
		ids  []string
		dep  string
		want error
	}{
		"other org deployment": {b, []string{"i1"}, "dep_1", core.ErrNotFound},
		"unknown deployment":   {a, []string{"i1"}, "nope", core.ErrNotFound},
		"unknown instance":     {a, []string{"i1", "nope"}, "dep_2", core.ErrNotFound},
		"other service":        {a, []string{"i1", "ix"}, "dep_2", core.ErrConflict},
	} {
		if err := tc.st.ReassignInstances(ctx, tc.ids, tc.dep); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v want %v", name, err, tc.want)
		}
		if l, _ := a.Instances(ctx, "dep_1"); len(l) != 2 {
			t.Fatalf("%s: failed call moved instances: %+v", name, l)
		}
	}
	if err := a.ReassignInstances(ctx, []string{"i1", "i2"}, "dep_2"); err != nil {
		t.Fatal(err)
	}
	if l, _ := a.Instances(ctx, "dep_2"); len(l) != 2 {
		t.Fatalf("moved: %+v", l)
	}
	if l, _ := a.Instances(ctx, "dep_1"); len(l) != 0 {
		t.Fatalf("left behind: %+v", l)
	}
}
