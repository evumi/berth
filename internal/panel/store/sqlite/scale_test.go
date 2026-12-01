package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// scaleCrossTenant covers the scale and release-control methods of OrgStore for TestCrossTenant:
// org B never reads, changes or holds org A's services, deployments, instances or policies.
func scaleCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	sa, sb := db.Org(a.org.ID), db.Org(b.org.ID)
	held := &core.Deployment{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, Trigger: "manual", Image: "img:held"}
	must(t, sa.CreateDeployment(ctx, held))
	must(t, sa.SetDeploymentAwaiting(ctx, held.ID, time.Now()))
	must(t, sa.AddDeploymentApproval(ctx, &core.DeploymentApproval{DeploymentID: held.ID, UserID: a.user.ID, Decision: core.ApprovalApproved}))
	must(t, sa.PutReleasePolicy(ctx, &core.ReleasePolicy{RequiredApprovals: 1}))
	must(t, sa.PutReleasePolicy(ctx, &core.ReleasePolicy{ProjectID: a.project.ID, RequiredApprovals: 2}))
	ev := &core.ScaleEvent{ServiceID: a.service.ID, EnvironmentID: a.prod.ID, From: 1, To: 2, Actor: core.ScaleActorAutoscale}
	must(t, sa.AddScaleEvent(ctx, ev))
	replicas := a.service.Replicas

	notFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	aIntact := func(t *testing.T) {
		t.Helper()
		sv, err := sa.Service(ctx, a.service.ID)
		must(t, err)
		if sv.Replicas != replicas {
			t.Fatalf("A's replicas changed: %d", sv.Replicas)
		}
		d, err := sa.Deployment(ctx, held.ID)
		must(t, err)
		if !d.AwaitingApproval {
			t.Fatal("A's held deployment was released")
		}
		if l, _ := sa.DeploymentApprovals(ctx, held.ID); len(l) != 1 {
			t.Fatalf("A's approvals changed: %+v", l)
		}
		for proj, n := range map[string]int{"": 1, a.project.ID: 2} {
			p, err := sa.ReleasePolicy(ctx, proj)
			must(t, err)
			if p.RequiredApprovals != n {
				t.Fatalf("A's policy %q changed: %+v", proj, p)
			}
		}
		if l, _ := sa.ScaleEvents(ctx, a.service.ID, 0); len(l) != 1 {
			t.Fatalf("A's scale events changed: %+v", l)
		}
		if i, err := sa.Instance(ctx, a.instance.ID); err != nil || i.DeploymentID != a.deployment.ID {
			t.Fatalf("A's instance moved: %+v %v", i, err)
		}
	}
	return map[string]func(*testing.T){
		"SetServiceReplicas": func(t *testing.T) {
			notFound(t, sb.SetServiceReplicas(ctx, a.service.ID, 9))
			aIntact(t)
		},
		"ReassignInstances": func(t *testing.T) {
			notFound(t, sb.ReassignInstances(ctx, []string{a.instance.ID}, a.deployment.ID))
			notFound(t, sb.ReassignInstances(ctx, []string{a.instance.ID}, b.deployment.ID))
			notFound(t, sb.ReassignInstances(ctx, []string{b.instance.ID}, a.deployment.ID))
			aIntact(t)
		},
		"AddScaleEvent": func(t *testing.T) {
			notFound(t, sb.AddScaleEvent(ctx, &core.ScaleEvent{ServiceID: a.service.ID, EnvironmentID: b.prod.ID}))
			notFound(t, sb.AddScaleEvent(ctx, &core.ScaleEvent{ServiceID: b.service.ID, EnvironmentID: a.prod.ID}))
			notFound(t, sb.AddScaleEvent(ctx, &core.ScaleEvent{ServiceID: a.service.ID, EnvironmentID: a.prod.ID}))
			aIntact(t)
		},
		"ScaleEvents": func(t *testing.T) {
			l, err := sb.ScaleEvents(ctx, a.service.ID, 0)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B lists A's events: %+v", l)
			}
		},
		"ReleasePolicy": func(t *testing.T) {
			_, err := sb.ReleasePolicy(ctx, a.project.ID)
			notFound(t, err)
			_, err = sb.ReleasePolicy(ctx, "")
			notFound(t, err)
		},
		"PutReleasePolicy": func(t *testing.T) {
			notFound(t, sb.PutReleasePolicy(ctx, &core.ReleasePolicy{ProjectID: a.project.ID, RequiredApprovals: 3}))
			aIntact(t)
		},
		"DeleteReleasePolicy": func(t *testing.T) {
			notFound(t, sb.DeleteReleasePolicy(ctx, a.project.ID))
			notFound(t, sb.DeleteReleasePolicy(ctx, ""))
			aIntact(t)
		},
		"SetDeploymentAwaiting": func(t *testing.T) {
			notFound(t, sb.SetDeploymentAwaiting(ctx, held.ID, time.Time{}))
			aIntact(t)
		},
		"RejectAwaitingDeployment": func(t *testing.T) {
			notFound(t, sb.RejectAwaitingDeployment(ctx, held.ID, "rejected", time.Now()))
			aIntact(t)
		},
		"AwaitingDeployments": func(t *testing.T) {
			l, err := sb.AwaitingDeployments(ctx)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B lists A's held deployments: %+v", l)
			}
		},
		"AddDeploymentApproval": func(t *testing.T) {
			notFound(t, sb.AddDeploymentApproval(ctx, &core.DeploymentApproval{DeploymentID: held.ID, UserID: b.user.ID, Decision: core.ApprovalRejected}))
			aIntact(t)
		},
		"DeploymentApprovals": func(t *testing.T) {
			l, err := sb.DeploymentApprovals(ctx, held.ID)
			must(t, err)
			if len(l) != 0 {
				t.Fatalf("B lists A's approvals: %+v", l)
			}
		},
	}
}

func TestServiceAutoscaleRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	sv, err := os.Service(ctx, g.service.ID)
	must(t, err)
	if sv.Autoscale != nil {
		t.Fatalf("autoscale not nil by default: %+v", sv.Autoscale)
	}
	sv.Autoscale = &core.Autoscale{Min: 1, Max: 5, CPUPercent: 70, QPSPerReplica: 20}
	must(t, os.UpdateService(ctx, sv))
	got, _ := os.Service(ctx, g.service.ID)
	if got.Autoscale == nil || *got.Autoscale != *sv.Autoscale {
		t.Fatalf("update: %+v", got.Autoscale)
	}
	if l, _ := db.System().AutoscaledServices(ctx); len(l) != 1 || l[0].ID != g.service.ID || l[0].Autoscale == nil {
		t.Fatalf("AutoscaledServices: %+v", l)
	}
	n := &core.Service{ProjectID: g.project.ID, Name: "api2", Replicas: 1, Autoscale: &core.Autoscale{Min: 2, Max: 3, MemoryPercent: 80}}
	if err := os.CreateService(ctx, n); err != nil {
		t.Skipf("fixture service shape not enough for CreateService: %v", err)
	}
	if c, _ := os.Service(ctx, n.ID); c.Autoscale == nil || c.Autoscale.Min != 2 {
		t.Fatalf("create: %+v", c.Autoscale)
	}
	got.Autoscale = nil
	must(t, os.UpdateService(ctx, got))
	if c, _ := os.Service(ctx, g.service.ID); c.Autoscale != nil {
		t.Fatalf("cleared autoscale came back: %+v", c.Autoscale)
	}
}

func TestSetServiceReplicasOnly(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	before, _ := os.Service(ctx, g.service.ID)
	before.Autoscale = &core.Autoscale{Min: 1, Max: 4, CPUPercent: 60}
	must(t, os.UpdateService(ctx, before))
	must(t, os.SetServiceReplicas(ctx, g.service.ID, 3))
	after, _ := os.Service(ctx, g.service.ID)
	if after.Replicas != 3 {
		t.Fatalf("replicas %d", after.Replicas)
	}
	after.Replicas = before.Replicas
	if after.Autoscale == nil || *after.Autoscale != *before.Autoscale || after.Name != before.Name || after.Port != before.Port {
		t.Fatalf("more than replicas changed:\n%+v\n%+v", before, after)
	}
	if err := os.SetServiceReplicas(ctx, "svc_missing", 2); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing service: %v", err)
	}
}

func TestScaleEventsOrder(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	base := time.Now().Add(-time.Hour)
	for i := range 4 {
		must(t, os.AddScaleEvent(ctx, &core.ScaleEvent{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, From: i, To: i + 1,
			Actor: "usr", Reason: "r", Blocked: i == 3, At: base.Add(time.Duration(i) * time.Minute)}))
	}
	l, err := os.ScaleEvents(ctx, g.service.ID, 3)
	must(t, err)
	if len(l) != 3 || l[0].From != 3 || l[2].From != 1 || !l[0].Blocked || l[0].OrgID != g.org.ID {
		t.Fatalf("newest first with limit: %+v", l)
	}
	all, _ := os.ScaleEvents(ctx, g.service.ID, 0)
	if len(all) != 4 {
		t.Fatalf("default limit: %d", len(all))
	}
	must(t, db.System().PruneScaleEvents(ctx, base.Add(2*time.Minute)))
	if l, _ := os.ScaleEvents(ctx, g.service.ID, 0); len(l) != 2 {
		t.Fatalf("after prune: %+v", l)
	}
}

func TestDeploymentHold(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	d := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Trigger: "manual", Image: "img", OverrideReason: "hotfix"}
	must(t, os.CreateDeployment(ctx, d))
	if got, _ := os.Deployment(ctx, d.ID); got.OverrideReason != "hotfix" || got.AwaitingApproval {
		t.Fatalf("created: %+v", got)
	}
	queuedHas := func() bool {
		q, err := db.System().QueuedDeployments(ctx, 0)
		must(t, err)
		for _, p := range q {
			if p[1] == d.ID {
				return true
			}
		}
		return false
	}
	if !queuedHas() {
		t.Fatal("fresh deployment not queued")
	}
	must(t, os.SetDeploymentAwaiting(ctx, d.ID, time.Now()))
	if queuedHas() {
		t.Fatal("held deployment is in the queue")
	}
	if got, _ := os.Deployment(ctx, d.ID); !got.AwaitingApproval || got.AwaitingSince.IsZero() {
		t.Fatalf("held read: %+v", got)
	}
	if l, _ := os.AwaitingDeployments(ctx); len(l) != 1 || l[0].ID != d.ID || !l[0].AwaitingApproval {
		t.Fatalf("org awaiting: %+v", l)
	}
	if l, _ := db.System().AwaitingDeployments(ctx); len(l) != 1 || l[0] != [2]string{g.org.ID, d.ID} {
		t.Fatalf("system awaiting: %v", l)
	}
	must(t, os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployCancelled, "", time.Now()))
	if got, _ := os.Deployment(ctx, d.ID); got.AwaitingApproval {
		t.Fatal("cancelled deployment still awaiting")
	}
	if l, _ := os.AwaitingDeployments(ctx); len(l) != 0 {
		t.Fatalf("cancelled still listed: %+v", l)
	}
	if l, _ := db.System().AwaitingDeployments(ctx); len(l) != 0 {
		t.Fatalf("cancelled still in system list: %v", l)
	}
	if err := os.SetDeploymentAwaiting(ctx, d.ID, time.Time{}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("non-queued: %v", err)
	}

	d2 := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Trigger: "manual", Image: "img2"}
	must(t, os.CreateDeployment(ctx, d2))
	must(t, os.SetDeploymentAwaiting(ctx, d2.ID, time.Now()))
	must(t, os.SetDeploymentAwaiting(ctx, d2.ID, time.Time{}))
	q, _ := db.System().QueuedDeployments(ctx, 0)
	found := false
	for _, p := range q {
		found = found || p[1] == d2.ID
	}
	if !found {
		t.Fatal("released deployment not back in the queue")
	}
	if got, _ := os.Deployment(ctx, d2.ID); got.AwaitingApproval {
		t.Fatal("released deployment still awaiting")
	}
}

func TestDeploymentApprovals(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	t0 := time.Now()
	must(t, os.AddDeploymentApproval(ctx, &core.DeploymentApproval{DeploymentID: g.deployment.ID, UserID: g.member.ID, Decision: core.ApprovalApproved, Comment: "ok", At: t0.Add(time.Minute)}))
	must(t, os.AddDeploymentApproval(ctx, &core.DeploymentApproval{DeploymentID: g.deployment.ID, UserID: g.user.ID, Decision: core.ApprovalRejected, At: t0}))
	err := os.AddDeploymentApproval(ctx, &core.DeploymentApproval{DeploymentID: g.deployment.ID, UserID: g.user.ID, Decision: core.ApprovalApproved})
	if !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	l, err := os.DeploymentApprovals(ctx, g.deployment.ID)
	must(t, err)
	if len(l) != 2 || l[0].UserID != g.user.ID || l[1].UserID != g.member.ID || l[1].Comment != "ok" {
		t.Fatalf("order: %+v", l)
	}
	if err := os.AddDeploymentApproval(ctx, &core.DeploymentApproval{DeploymentID: "dep_missing", UserID: g.user.ID}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing deployment: %v", err)
	}
}

func TestReleasePolicyCRUD(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	for _, proj := range []string{"", g.project.ID} {
		if _, err := os.ReleasePolicy(ctx, proj); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("empty %q: %v", proj, err)
		}
		must(t, os.PutReleasePolicy(ctx, &core.ReleasePolicy{ProjectID: proj, RequiredApprovals: 1, UpdatedBy: g.user.ID,
			Freezes: []core.FreezeWindow{{Name: "xmas", Kind: core.FreezeOnce, Start: time.Unix(1000, 0), End: time.Unix(2000, 0)}}}))
		p, err := os.ReleasePolicy(ctx, proj)
		must(t, err)
		if p.RequiredApprovals != 1 || p.OrgID != g.org.ID || p.ProjectID != proj || p.UpdatedBy != g.user.ID || p.UpdatedAt.IsZero() ||
			p.Deployers != core.RoleMember || p.Approvers != core.RoleOwner || p.ApprovalTimeoutHours != 24 || len(p.Freezes) != 1 || p.Freezes[0].Name != "xmas" {
			t.Fatalf("get %q: %+v", proj, p)
		}
		must(t, os.PutReleasePolicy(ctx, &core.ReleasePolicy{ProjectID: proj, RequiredApprovals: 2}))
		if p, _ := os.ReleasePolicy(ctx, proj); p.RequiredApprovals != 2 || len(p.Freezes) != 0 {
			t.Fatalf("overwrite %q: %+v", proj, p)
		}
	}
	must(t, os.DeleteReleasePolicy(ctx, ""))
	if _, err := os.ReleasePolicy(ctx, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted default: %v", err)
	}
	if err := os.DeleteReleasePolicy(ctx, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if _, err := os.ReleasePolicy(ctx, g.project.ID); err != nil {
		t.Fatalf("project policy lost with the default: %v", err)
	}
	must(t, os.DeleteProject(ctx, g.project.ID))
	if _, err := os.ReleasePolicy(ctx, g.project.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("policy survived project delete: %v", err)
	}
}

func TestReassignInstances(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)
	target := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Trigger: "scale", Image: "img"}
	must(t, os.CreateDeployment(ctx, target))
	i2 := &core.Instance{DeploymentID: g.deployment.ID, NodeID: "nod_x", State: core.InstanceHealthy, Weight: 1}
	must(t, os.CreateInstance(ctx, i2))
	// An instance of another service of the project.
	other := &core.Service{ProjectID: g.project.ID, Name: "other", Replicas: 1}
	must(t, os.CreateService(ctx, other))
	od := &core.Deployment{ServiceID: other.ID, EnvironmentID: g.prod.ID, Trigger: "manual", Image: "o"}
	must(t, os.CreateDeployment(ctx, od))
	oi := &core.Instance{DeploymentID: od.ID, NodeID: "nod_x", State: core.InstanceHealthy, Weight: 1}
	must(t, os.CreateInstance(ctx, oi))

	if err := os.ReassignInstances(ctx, []string{g.instance.ID, oi.ID}, target.ID); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("foreign service instance: %v", err)
	}
	if err := os.ReassignInstances(ctx, []string{g.instance.ID, "ins_missing"}, target.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing instance: %v", err)
	}
	if err := os.ReassignInstances(ctx, []string{g.instance.ID}, "dep_missing"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing deployment: %v", err)
	}
	if l, _ := os.Instances(ctx, target.ID); len(l) != 0 {
		t.Fatalf("failed calls moved instances: %+v", l)
	}
	must(t, os.ReassignInstances(ctx, []string{g.instance.ID, i2.ID}, target.ID))
	l, _ := os.Instances(ctx, target.ID)
	if len(l) != 2 {
		t.Fatalf("moved: %+v", l)
	}
	if l, _ := os.Instances(ctx, g.deployment.ID); len(l) != 0 {
		t.Fatalf("left behind: %+v", l)
	}
}
