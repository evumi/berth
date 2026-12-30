package api

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capacity"
)

func TestMemoryReservationValidationAndPatch(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	path := "/orgs/" + w.orgA + "/services/" + w.svc
	patch := func(status int, res map[string]any) core.Service {
		t.Helper()
		var svc core.Service
		if status == 200 {
			w.owner.must(status, "PATCH", path, map[string]any{"resources": res}, &svc)
		} else {
			w.owner.must(status, "PATCH", path, map[string]any{"resources": res}, nil)
		}
		return svc
	}
	for _, request := range []int{-1, 255, 1025} { // below a quarter of the limit, above it
		patch(422, map[string]any{"memory_mb": 1024, "memory_request_mb": request})
	}
	patch(422, map[string]any{"memory_priority": "urgent"})
	svc := patch(200, map[string]any{"memory_mb": 1024, "memory_request_mb": 512, "memory_priority": "low"})
	if svc.Resources.MemoryRequest() != 512 || svc.Resources.MemoryMB != 1024 || svc.Resources.MemoryPriority != core.MemoryPriorityLow {
		t.Fatalf("resources = %+v", svc.Resources)
	}
	patch(422, map[string]any{"memory_mb": 4096}) // the stored reservation is now too small a share
	svc = patch(200, map[string]any{"memory_request_mb": 0, "memory_priority": ""})
	if svc.Resources.MemoryRequest() != 1024 || svc.Resources.MemoryPriority != "" {
		t.Fatalf("automatic resources = %+v", svc.Resources)
	}
}

// The quota view adds up what this org's live instances report, never another org's.
func TestQuotaReportsMeasuredMemoryOfThisOrgOnly(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &other)
	var proj struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/projects", map[string]string{"name": "Theirs"}, &proj)
	var svc core.Service
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/projects/"+proj.Project.ID+"/services", map[string]any{
		"name": "theirs", "source": map[string]any{"type": "image", "image": "nginx:1.27"}}, &svc)
	instance := func(org, service, env string) string {
		t.Helper()
		os := h.db.Org(org)
		dep := &core.Deployment{ServiceID: service, EnvironmentID: env, Trigger: "manual"}
		must(t, os.CreateDeployment(ctx, dep))
		inst := &core.Instance{DeploymentID: dep.ID, ServiceID: service, EnvironmentID: env, NodeID: "n1", State: core.InstanceHealthy}
		must(t, os.CreateInstance(ctx, inst))
		return inst.ID
	}
	mine := instance(w.orgA, w.svc, w.prod)
	theirs := instance(other.ID, svc.ID, proj.Env.ID)
	instance(w.orgA, w.svc2, w.prod) // just started: not in a heartbeat yet
	h.s.d.EdgeAgents = fakeEdgeAgents{heartbeats: map[string]*agentpb.Heartbeat{"n1": {Containers: []*agentpb.ContainerStats{
		{InstanceId: mine, MemoryMb: 300}, {InstanceId: theirs, MemoryMb: 5000}}}}}
	var q quotaView
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/quota", nil, &q)
	if q.MemoryUse != (memoryUse{UsedMB: 300, Instances: 2, Reported: 1}) {
		t.Fatalf("memory use = %+v", q.MemoryUse)
	}
}

// The whole cluster's measured memory would tell a member what the other teams use.
func TestQuotaClusterMemoryIsForPlatformAdmins(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	used, free := 900, 100
	h.s.d.Capacity = fixedCapacity{capacity.Snapshot{Summary: capacity.Summary{MemoryUsedMB: &used, MemoryFreeMB: &free}}}
	var q quotaView
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/quota", nil, &q)
	if q.Capacity.MemoryUsedMB == nil || *q.Capacity.MemoryUsedMB != 900 || q.Capacity.MemoryFreeMB == nil {
		t.Fatalf("admin capacity = %+v", q.Capacity)
	}
	viewer := h.createUser("viewer@example.com", "correct horse battery")
	must(t, h.db.Org(w.orgA).AddMember(context.Background(), viewer.ID, core.RoleViewer))
	c := h.login("viewer@example.com", "correct horse battery")
	q = quotaView{}
	c.must(200, "GET", "/orgs/"+w.orgA+"/quota", nil, &q)
	if q.Capacity.MemoryUsedMB != nil || q.Capacity.MemoryFreeMB != nil {
		t.Fatalf("a viewer sees the cluster's memory: %+v", q.Capacity)
	}
}

type fixedCapacity struct{ snap capacity.Snapshot }

func (f fixedCapacity) Inventory(context.Context) (capacity.Snapshot, error) { return f.snap, nil }
func (f fixedCapacity) Snapshot(context.Context) (capacity.Snapshot, error)  { return f.snap, nil }
func (f fixedCapacity) Defaults(context.Context) (core.Org, error)           { return core.Org{}, nil }
