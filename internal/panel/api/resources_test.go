package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capacity"
	"github.com/evumi/berth/internal/panel/store"
)

func TestQuotaResourcesFollowWorkerInventoryAndEnforcement(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	h.s.d.DefaultQuotas = core.Org{}
	n := &core.Node{ID: "capacity-worker", Name: "worker-one", Status: core.NodeOnline, Worker: true,
		CPUMilli: 4000, MemoryMB: 3500, LastSeen: h.s.now(), CapacityReportedAt: h.s.now()}
	if err := h.db.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	path := "/orgs/" + w.orgA
	read := func() quotaView {
		var q quotaView
		w.owner.must(200, "GET", path+"/quota", nil, &q)
		return q
	}
	q := read()
	if q.Defaults.MaxCPUMilli != 3600 || q.Defaults.MaxMemoryMB != 3150 || q.Limits != q.Defaults {
		t.Fatalf("single worker quota %+v", q)
	}
	if q.CPUAccounting != "requests" || q.Usage.CPURequestMilli != 200 || q.Usage.Services != 2 || q.Usage.CPUMilli != 2000 || q.Capacity.Hardware.MemoryMB != 3500 || q.Capacity.EligibleNodes != 1 {
		t.Fatalf("single worker usage/capacity %+v", q)
	}
	// The API's shown default is the boundary used by service writes, not a client constant.
	service := func(name string, cpu int) map[string]any {
		return map[string]any{"name": name, "source": map[string]any{"type": "image", "image": "nginx:1.27"},
			"resources": map[string]any{"cpu_milli": cpu, "cpu_request_milli": cpu, "memory_mb": 256}}
	}
	w.owner.must(429, "POST", path+"/projects/"+w.project+"/services", service("too-large", 3401), nil)
	w.owner.must(201, "POST", path+"/projects/"+w.project+"/services", service("fits-exactly", 3400), nil)

	n2 := &core.Node{ID: "capacity-worker-two", Name: "worker-two", Status: core.NodeOnline, Worker: true,
		CPUMilli: 2000, MemoryMB: 3300, LastSeen: h.s.now(), CapacityReportedAt: h.s.now()}
	if err := h.db.System().UpsertNode(ctx, n2); err != nil {
		t.Fatal(err)
	}
	q = read()
	if q.Limits.MaxCPUMilli != 5400 || q.Limits.MaxMemoryMB != 6120 || q.Capacity.EligibleNodes != 2 {
		t.Fatalf("two worker quota %+v", q)
	}
	// A worker that disconnects stays in the inherited team budget (it is still in service);
	// it only stops being eligible for new work, which deployments wait for.
	if err := h.db.System().SetNodeStatus(ctx, n.ID, core.NodeOffline, n.LastSeen); err != nil {
		t.Fatal(err)
	}
	q = read()
	if q.Limits.MaxCPUMilli != 5400 || q.Limits.MaxMemoryMB != 6120 || q.Capacity.EligibleNodes != 1 || q.Capacity.PlanningNodes != 2 ||
		q.Capacity.Planning.MemoryMB != 6120 || q.Capacity.Allocatable.MemoryMB != 2970 || q.Usage.CPUMilli != 5400 || q.Usage.CPURequestMilli != 3600 {
		t.Fatalf("a disconnected worker must not shrink the team budget %+v", q)
	}
	if r := w.owner.do("POST", path+"/services/"+w.svc+"/deployments", map[string]string{"environment_id": w.prod}); r.status == 429 {
		t.Fatalf("a disconnected worker turned into quota_exceeded: %s", r.body)
	}
	// Taking it out of service removes its capacity for good.
	if err := h.db.System().SetNodeOffline(ctx, n.ID, core.NodeOfflineDone, "", nil); err != nil {
		t.Fatal(err)
	}
	q = read()
	if q.Limits.MaxCPUMilli != 1800 || q.Limits.MaxMemoryMB != 2970 || q.Capacity.PlanningNodes != 1 {
		t.Fatalf("a worker taken offline must leave the budget %+v", q)
	}
	w.owner.must(429, "POST", path+"/services/"+w.svc+"/deployments", map[string]string{"environment_id": w.prod}, nil)

	// Manual limits survive both offline and removed nodes, even if larger than capacity.
	w.owner.must(200, "PATCH", path, map[string]int{"max_cpu_milli": 7000, "max_memory_mb": 8000}, nil)
	if err := h.db.System().DeleteNode(ctx, n2.ID); err != nil {
		t.Fatal(err)
	}
	q = read()
	if q.Defaults.MaxCPUMilli != 0 || q.Defaults.MaxMemoryMB != 0 || q.Limits.MaxCPUMilli != 7000 || q.Limits.MaxMemoryMB != 8000 {
		t.Fatalf("explicit quota overwritten or empty capacity fell back %+v", q)
	}
	w.owner.must(200, "PATCH", path, map[string]int{"max_cpu_milli": 0, "max_memory_mb": 0}, nil)
	r := w.owner.do("POST", path+"/projects/"+w.project+"/services", service("no-workers", 100))
	if r.status != 429 || r.errCode() != "quota_exceeded" || !strings.Contains(string(r.body), "no worker with a known capacity") {
		t.Fatalf("no capacity: %d %s", r.status, r.body)
	}
}

// An org over its budget can save a lower allocation step by step; it cannot grow.
func TestOverQuotaServiceCanBeLoweredStepByStep(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	path := "/orgs/" + w.orgA
	svc, err := h.db.Org(w.orgA).Service(ctx, w.svc)
	if err != nil {
		t.Fatal(err)
	}
	svc.Defaults()
	used := svc.Replicas * svc.Resources.MemoryMB
	// Lower the explicit limit under what the service already configures.
	if err := h.db.Org(w.orgA).UpdateQuotas(ctx, &core.Org{Name: "Acme Inc", MaxMemoryMB: 1}); err != nil {
		t.Fatal(err)
	}
	lower := map[string]any{"resources": map[string]any{"memory_mb": svc.Resources.MemoryMB - 1, "cpu_milli": svc.Resources.CPUMilli}}
	w.owner.must(200, "PATCH", path+"/services/"+w.svc, lower, nil)
	higher := map[string]any{"resources": map[string]any{"memory_mb": svc.Resources.MemoryMB, "cpu_milli": svc.Resources.CPUMilli}}
	w.owner.must(429, "PATCH", path+"/services/"+w.svc, higher, nil)
	if used <= 1 {
		t.Fatalf("fixture service configures %d MiB", used)
	}
}

func TestQuotaCustomDefaultsAndSleepingPreviews(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	h.s.d.DefaultQuotas = core.Org{MaxServices: 8, MaxMemoryMB: 900, MaxCPUMilli: 2500, MaxPreviews: 3}
	os := h.db.Org(w.orgA)
	e, err := os.Environment(context.Background(), w.preview)
	if err != nil {
		t.Fatal(err)
	}
	e.Status = core.EnvSleeping
	if err := os.UpdateEnvironment(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	var q quotaView
	path := "/orgs/" + w.orgA
	w.owner.must(200, "GET", path+"/quota", nil, &q)
	want := quotaLimits{
		MaxServices:         8,
		MaxMemoryMB:         900,
		MaxCPUMilli:         2500,
		MaxPreviews:         3,
		MaxStaticSites:      core.DefaultMaxStaticSites,
		MaxStaticMB:         core.DefaultMaxStaticMB,
		MaxPublicPorts:      5,
		MaxSandboxes:        core.DefaultMaxSandboxes,
		MaxSandboxCPUMilli:  core.DefaultMaxSandboxCPUMilli,
		MaxSandboxMemoryMB:  core.DefaultMaxSandboxMemoryMB,
		MaxPausedSandboxes:  core.DefaultMaxPausedSandboxes,
		MaxSandboxStorageGB: core.DefaultMaxSandboxStorageGB,
	}
	if q.CPUAccounting != "limits" || q.Limits != want || q.Defaults != want || q.Usage.Previews != 1 {
		t.Fatalf("custom defaults or sleeping preview inconsistent %+v", q)
	}
	w.owner.must(429, "POST", path+"/projects/"+w.project+"/services", map[string]any{
		"name": "over-custom-cpu", "source": map[string]any{"type": "image", "image": "nginx:1.27"},
		"resources": map[string]int{"cpu_milli": 501, "memory_mb": 128},
	}, nil)
}

func TestResourceEndpointsPreservePermissionsAndUnknowns(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	n := &core.Node{ID: "private-node-id", Name: "private-node-name", Worker: true, Status: core.NodePending}
	if err := h.db.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	m := h.login("member@example.com", "member password")
	var summary map[string]json.RawMessage
	r := m.must(200, "GET", "/orgs/"+w.orgA+"/quota", nil, &summary)
	var c map[string]json.RawMessage
	if err := json.Unmarshal(summary["capacity"], &c); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"allocated", "available", "nodes", "items"} {
		if _, ok := c[field]; ok {
			t.Errorf("member capacity exposes %s", field)
		}
	}
	if strings.Contains(string(r.body), n.ID) || strings.Contains(string(r.body), n.Name) {
		t.Fatal("member quota exposed platform node identity")
	}
	m.must(403, "GET", "/nodes/resources", nil, nil)
	h.client().must(401, "GET", "/orgs/"+w.orgA+"/quota", nil, nil)
	h.client().must(401, "GET", "/nodes/resources", nil, nil)
	h.createUser("outside@example.com", "outside password")
	h.login("outside@example.com", "outside password").must(404, "GET", "/orgs/"+w.orgA+"/quota", nil, nil)
	// A viewer may read its own quota; platform-node access remains denied.
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA+"/members/"+w.member, map[string]string{"role": "viewer"}, nil)
	m.must(200, "GET", "/orgs/"+w.orgA+"/quota", nil, nil)
	m.must(403, "GET", "/nodes/resources", nil, nil)

	var nodes struct {
		At    time.Time       `json:"at"`
		Items []capacity.Node `json:"items"`
	}
	w.owner.must(200, "GET", "/nodes/resources", nil, &nodes)
	if len(nodes.Items) != 1 || nodes.At.IsZero() {
		t.Fatalf("nodes %+v", nodes)
	}
	got := nodes.Items[0]
	if got.Hardware.CPUMilli != nil || got.Hardware.MemoryMB != nil || got.LastSeen != nil || got.CapacityReportedAt != nil || got.Schedulable {
		t.Fatalf("unreported node pretends to have a sample %+v", got)
	}
}

func TestResourceAllocationDoesNotExposeAnotherTeamsService(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	n := &core.Node{ID: "shared-worker", Name: "shared worker", Worker: true, Status: core.NodeOnline,
		CPUMilli: 4000, MemoryMB: 4096, LastSeen: h.s.now(), CapacityReportedAt: h.s.now()}
	if err := h.db.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	var other core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Private Other Team"}, &other)
	var p struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/projects", map[string]string{"name": "Private Other Project"}, &p)
	var svc core.Service
	w.owner.must(201, "POST", "/orgs/"+other.ID+"/projects/"+p.Project.ID+"/services", map[string]any{
		"name": "Private Other Service", "source": map[string]string{"type": "image", "image": "nginx:1.27"},
		"resources": map[string]int{"cpu_milli": 777, "memory_mb": 333},
	}, &svc)
	os := h.db.Org(other.ID)
	d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: p.Env.ID, Trigger: "manual"}
	if err := os.CreateDeployment(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{DeploymentID: d.ID, ServiceID: svc.ID, EnvironmentID: p.Env.ID, NodeID: n.ID, State: core.InstanceHealthy}); err != nil {
		t.Fatal(err)
	}
	m := h.login("member@example.com", "member password")
	var q quotaView
	memberResponse := m.must(200, "GET", "/orgs/"+w.orgA+"/quota", nil, &q)
	if q.Usage.Services != 2 || q.Usage.CPUMilli != 2000 {
		t.Fatalf("other org counted in tenant usage %+v", q.Usage)
	}
	var result struct {
		Items []capacity.Node `json:"items"`
	}
	adminResponse := w.owner.must(200, "GET", "/nodes/resources", nil, &result)
	if len(result.Items) != 1 || result.Items[0].Allocated.CPUMilli == nil || *result.Items[0].Allocated.CPUMilli != 100 || result.Items[0].CPULimitMilli == nil || *result.Items[0].CPULimitMilli != 777 || result.Items[0].Allocated.MemoryMB == nil || *result.Items[0].Allocated.MemoryMB != 333 {
		t.Fatalf("platform allocation missing other org's resource limits %+v", result.Items)
	}
	for _, response := range []resp{memberResponse, adminResponse} {
		for _, private := range []string{other.ID, other.Name, p.Project.ID, p.Project.Name, svc.ID, svc.Name, d.ID} {
			if strings.Contains(string(response.body), private) {
				t.Errorf("resource response exposed private service data %q", private)
			}
		}
	}
}

// A memory budget inherited from worker hardware advises: the service is created and the
// response carries the warning. An explicit memory quota still refuses.
func TestInheritedMemoryBudgetWarnsInsteadOfRefusing(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	h.s.d.DefaultQuotas = core.Org{}
	n := &core.Node{ID: "small-worker", Name: "small", Status: core.NodeOnline, Worker: true,
		CPUMilli: 4000, MemoryMB: 1024, LastSeen: h.s.now(), CapacityReportedAt: h.s.now()}
	if err := h.db.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := h.db.System().PutNodeMetrics(ctx, []store.NodeMetricPoint{{NodeID: n.ID, At: h.s.now(), Detailed: true, TotalMB: 1024, UsedMB: 400}}); err != nil {
		t.Fatal(err)
	}
	path := "/orgs/" + w.orgA
	body := map[string]any{"name": "big", "source": map[string]any{"type": "image", "image": "nginx:1.27"},
		"resources": map[string]any{"cpu_milli": 100, "memory_mb": 1024}}
	r := w.owner.must(201, "POST", path+"/projects/"+w.project+"/services", body, nil)
	var warnings []string
	if err := json.Unmarshal([]byte(r.header.Get(warningHeader)), &warnings); err != nil || len(warnings) != 1 ||
		!strings.Contains(warnings[0], "derived from worker hardware") || !strings.Contains(warnings[0], "624 MB of memory free") {
		t.Fatalf("warning header %q: %v", r.header.Get(warningHeader), err)
	}
	if r := w.owner.must(200, "GET", path+"/quota", nil, nil); r.header.Get(warningHeader) != "" {
		t.Fatal("read carried a warning")
	}
	w.owner.must(200, "PATCH", path, map[string]int{"max_memory_mb": 900}, nil)
	body["name"] = "bigger"
	w.owner.must(429, "POST", path+"/projects/"+w.project+"/services", body, nil)
}
