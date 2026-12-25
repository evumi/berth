package api

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeScaler records QueueScale calls and queues a scale deployment row like the orchestrator.
type fakeScaler struct {
	mu    sync.Mutex
	calls []scaleCall
	err   error
}

type scaleCall struct {
	serviceID, envID, by string
	replicas             int
}

func (f *fakeScaler) QueueScale(ctx context.Context, os store.OrgStore, svc *core.Service, env *core.Environment, by string) (*core.Deployment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, scaleCall{svc.ID, env.ID, by, svc.Replicas})
	if f.err != nil {
		return nil, f.err
	}
	d := &core.Deployment{ServiceID: svc.ID, EnvironmentID: env.ID, Trigger: core.TriggerScale, Status: core.DeployQueued, CreatedBy: by}
	if err := os.CreateDeployment(ctx, d); err != nil {
		return nil, err
	}
	return d, nil
}

func (f *fakeScaler) snapshot() []scaleCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]scaleCall(nil), f.calls...)
}

func (f *fakeScaler) fail(err error) { f.mu.Lock(); f.err = err; f.mu.Unlock() }

// scaleWorld is the standard world with a fake Scaler, a member and a viewer.
type scaleWorld struct {
	h              *harness
	w              *world
	scaler         *fakeScaler
	member, viewer *client
	viewerID       string
	o              string // /orgs/{org}
}

func newScaleWorld(t *testing.T) *scaleWorld {
	t.Helper()
	h, w, _ := p2Harness(t) // also wires a database manager for database cases
	return finishScaleWorld(t, h, w)
}

func finishScaleWorld(t *testing.T, h *harness, w *world) *scaleWorld {
	t.Helper()
	sc := &fakeScaler{}
	h.s.d.Scaler = sc
	v := h.createUser("viewer@example.com", "viewer password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	return &scaleWorld{h: h, w: w, scaler: sc, member: h.login("member@example.com", "member password"),
		viewer: h.login("viewer@example.com", "viewer password"), viewerID: v.ID, o: "/orgs/" + w.orgA}
}

// newSvc creates a plain HTTP image service in the world's project.
func (sw *scaleWorld) newSvc(t *testing.T, name string, extra map[string]any) string {
	t.Helper()
	body := map[string]any{"name": name, "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80, "public": true}
	for k, v := range extra {
		body[k] = v
	}
	var svc core.Service
	sw.w.owner.must(201, "POST", sw.o+"/projects/"+sw.w.project+"/services", body, &svc)
	return svc.ID
}

func (sw *scaleWorld) stored(t *testing.T, svcID string) *core.Service {
	t.Helper()
	svc, err := sw.h.db.Org(sw.w.orgA).Service(context.Background(), svcID)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func (sw *scaleWorld) patch(svcID string, body map[string]any) (resp, core.Service) {
	r := sw.w.owner.do("PATCH", sw.o+"/services/"+svcID, body)
	var svc core.Service
	if r.status == 200 {
		r.json(sw.h.t, &svc)
	}
	return r, svc
}

func TestAutoscaleSetReplaceAndOff(t *testing.T) {
	sw := newScaleWorld(t)
	id := sw.newSvc(t, "auto", nil)

	// A valid setting is stored and returned; replicas (1) is clamped up into [2,5].
	r, svc := sw.patch(id, map[string]any{"autoscale": map[string]any{"min": 2, "max": 5, "cpu_percent": 70}})
	if r.status != 200 || svc.Autoscale == nil || *svc.Autoscale != (core.Autoscale{Min: 2, Max: 5, CPUPercent: 70}) || svc.Replicas != 2 {
		t.Fatalf("set: %d %s", r.status, r.body)
	}
	if got := sw.stored(t, id); got.Autoscale == nil || got.Autoscale.CPUPercent != 70 || got.Replicas != 2 {
		t.Fatalf("stored %+v", got)
	}

	// A new object replaces the old one entirely: the omitted cpu target is gone, not merged.
	r, svc = sw.patch(id, map[string]any{"autoscale": map[string]any{"min": 2, "max": 6, "memory_percent": 60}})
	if r.status != 200 || svc.Autoscale == nil || *svc.Autoscale != (core.Autoscale{Min: 2, Max: 6, MemoryPercent: 60}) {
		t.Fatalf("replace: %d %s", r.status, r.body)
	}
	if got := sw.stored(t, id); *got.Autoscale != (core.Autoscale{Min: 2, Max: 6, MemoryPercent: 60}) {
		t.Fatalf("stored after replace %+v", got.Autoscale)
	}

	// A body without the key leaves it alone.
	r, svc = sw.patch(id, map[string]any{"health": map[string]any{"timeout_seconds": 5}})
	if r.status != 200 || svc.Autoscale == nil || svc.Autoscale.Max != 6 || svc.Health.TimeoutSeconds != 5 {
		t.Fatalf("unrelated patch: %d %s", r.status, r.body)
	}
	if got := sw.stored(t, id); got.Autoscale == nil || got.Autoscale.Max != 6 {
		t.Fatalf("autoscale lost by an unrelated patch: %+v", got.Autoscale)
	}

	// While on, the count belongs to the autoscaler: a form sending another count changes nothing.
	if err := sw.h.db.Org(sw.w.orgA).SetServiceReplicas(context.Background(), id, 4); err != nil {
		t.Fatal(err)
	}
	r, svc = sw.patch(id, map[string]any{"replicas": 2})
	if r.status != 200 || svc.Replicas != 4 || sw.stored(t, id).Replicas != 4 {
		t.Fatalf("replicas while autoscaled: %d %s", r.status, r.body)
	}
	// Re-sending the setting does not reset the count either.
	r, svc = sw.patch(id, map[string]any{"replicas": 9, "autoscale": map[string]any{"min": 2, "max": 6, "memory_percent": 60}})
	if r.status != 200 || svc.Replicas != 4 {
		t.Fatalf("replicas with autoscale resent: %d %s", r.status, r.body)
	}

	// New bounds around the stored count move it: min 5 raises 4 to 5, max 3 lowers it to 3.
	r, svc = sw.patch(id, map[string]any{"autoscale": map[string]any{"min": 5, "max": 6, "memory_percent": 60}})
	if r.status != 200 || svc.Replicas != 5 {
		t.Fatalf("raise to new min: %d %s", r.status, r.body)
	}
	r, svc = sw.patch(id, map[string]any{"autoscale": map[string]any{"min": 1, "max": 3, "memory_percent": 60}})
	if r.status != 200 || svc.Replicas != 3 {
		t.Fatalf("lower to new max: %d %s", r.status, r.body)
	}
	if err := sw.h.db.Org(sw.w.orgA).SetServiceReplicas(context.Background(), id, 4); err != nil {
		t.Fatal(err)
	}
	sw.patch(id, map[string]any{"autoscale": map[string]any{"min": 2, "max": 6, "memory_percent": 60}})

	// null turns it off and keeps the current count; the count is editable again.
	r, svc = sw.patch(id, map[string]any{"autoscale": nil})
	if r.status != 200 || svc.Autoscale != nil || svc.Replicas != 4 {
		t.Fatalf("off: %d %s", r.status, r.body)
	}
	if got := sw.stored(t, id); got.Autoscale != nil || got.Replicas != 4 {
		t.Fatalf("stored after off %+v", got)
	}
	r, svc = sw.patch(id, map[string]any{"replicas": 10})
	if r.status != 200 || svc.Replicas != 10 {
		t.Fatalf("replicas after off: %d %s", r.status, r.body)
	}
	// Turning it on again clamps down into [1,3].
	r, svc = sw.patch(id, map[string]any{"autoscale": map[string]any{"min": 1, "max": 3, "qps_per_replica": 50}})
	if r.status != 200 || svc.Replicas != 3 {
		t.Fatalf("clamp down: %d %s", r.status, r.body)
	}
	// Turning it on and sending a replica count in the same request: the count is clamped.
	sw.patch(id, map[string]any{"autoscale": nil})
	r, svc = sw.patch(id, map[string]any{"replicas": 8, "autoscale": map[string]any{"min": 1, "max": 3, "qps_per_replica": 50}})
	if r.status != 200 || svc.Replicas != 3 {
		t.Fatalf("clamp with replicas in body: %d %s", r.status, r.body)
	}
}

func TestAutoscaleValidation(t *testing.T) {
	sw := newScaleWorld(t)
	id := sw.newSvc(t, "auto", nil)
	cpu := map[string]any{"min": 1, "max": 3, "cpu_percent": 70}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for kk, vv := range cpu {
			m[kk] = vv
		}
		m[k] = v
		return m
	}
	tests := []struct {
		name  string
		body  any
		field string
	}{
		{"min zero", with("min", 0), "autoscale.min"},
		{"min negative", with("min", -1), "autoscale.min"},
		{"min above 20", map[string]any{"min": 21, "max": 25, "cpu_percent": 70}, "autoscale.min"},
		{"max above 20", with("max", 21), "autoscale.max"},
		{"max below min", map[string]any{"min": 3, "max": 2, "cpu_percent": 70}, "autoscale.max"},
		{"max zero", map[string]any{"min": 1, "max": 0, "cpu_percent": 70}, "autoscale.max"},
		{"no target", map[string]any{"min": 1, "max": 3}, "autoscale"},
		{"empty object", map[string]any{}, "autoscale.min"},
		{"cpu 9", with("cpu_percent", 9), "autoscale.cpu_percent"},
		{"cpu 96", with("cpu_percent", 96), "autoscale.cpu_percent"},
		{"cpu negative", with("cpu_percent", -5), "autoscale.cpu_percent"},
		{"memory 9", map[string]any{"min": 1, "max": 3, "memory_percent": 9}, "autoscale.memory_percent"},
		{"memory 96", map[string]any{"min": 1, "max": 3, "memory_percent": 96}, "autoscale.memory_percent"},
		{"qps negative", map[string]any{"min": 1, "max": 3, "qps_per_replica": -1}, "autoscale.qps_per_replica"},
		{"qps too high", map[string]any{"min": 1, "max": 3, "qps_per_replica": 100001}, "autoscale.qps_per_replica"},
		{"malformed", "nope", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := sw.patch(id, map[string]any{"autoscale": tc.body})
			if r.status != 422 || r.errField() != tc.field {
				t.Fatalf("got %d field %q, want 422 %q: %s", r.status, r.errField(), tc.field, r.body)
			}
			if sw.stored(t, id).Autoscale != nil {
				t.Fatal("a refused setting was stored")
			}
		})
	}
	// Boundaries are accepted.
	for _, a := range []map[string]any{
		{"min": 1, "max": 20, "cpu_percent": 10}, {"min": 20, "max": 20, "cpu_percent": 95},
		{"min": 1, "max": 1, "memory_percent": 95}, {"min": 1, "max": 2, "qps_per_replica": 1}, {"min": 1, "max": 2, "qps_per_replica": 100000},
	} {
		if r, _ := sw.patch(id, map[string]any{"autoscale": a}); r.status != 200 {
			t.Errorf("boundary %v: %d %s", a, r.status, r.body)
		}
	}
}

func TestAutoscaleServiceKinds(t *testing.T) {
	sw := newScaleWorld(t)
	o := sw.o
	cpu := map[string]any{"min": 1, "max": 3, "cpu_percent": 70}

	// A request rate target needs HTTP through the ingress.
	bg := sw.newSvc(t, "bg", map[string]any{"kind": "background", "port": 0, "public": false})
	if r, _ := sw.patch(bg, map[string]any{"autoscale": map[string]any{"min": 1, "max": 3, "qps_per_replica": 10}}); r.status != 422 || r.errField() != "autoscale.qps_per_replica" {
		t.Fatalf("qps on background: %d %s", r.status, r.body)
	}
	if r, _ := sw.patch(bg, map[string]any{"autoscale": cpu}); r.status != 200 {
		t.Fatalf("cpu on background: %d %s", r.status, r.body)
	}
	portless := sw.newSvc(t, "portless", map[string]any{"port": 0, "public": false})
	if r, _ := sw.patch(portless, map[string]any{"autoscale": map[string]any{"min": 1, "max": 3, "qps_per_replica": 10}}); r.status != 422 || r.errField() != "autoscale.qps_per_replica" {
		t.Fatalf("qps without a port: %d %s", r.status, r.body)
	}

	// Services with volumes cannot be autoscaled.
	vol := sw.newSvc(t, "vol", map[string]any{"volumes": []map[string]string{{"name": "data", "mount_path": "/data"}}})
	if r, _ := sw.patch(vol, map[string]any{"autoscale": cpu}); r.status != 422 || r.errField() != "autoscale" {
		t.Fatalf("volumes: %d %s", r.status, r.body)
	}
	// Setting autoscale and adding volumes in one request is refused too.
	plain := sw.newSvc(t, "plain", nil)
	if r, _ := sw.patch(plain, map[string]any{"autoscale": cpu, "volumes": []map[string]string{{"name": "data", "mount_path": "/data"}}}); r.status != 422 || r.errField() != "autoscale" {
		t.Fatalf("volumes in the same request: %d %s", r.status, r.body)
	}
	// An autoscaled service cannot gain volumes later.
	if r, _ := sw.patch(plain, map[string]any{"autoscale": cpu}); r.status != 200 {
		t.Fatalf("plain: %d %s", r.status, r.body)
	}
	if r, _ := sw.patch(plain, map[string]any{"volumes": []map[string]string{{"name": "data", "mount_path": "/data"}}}); r.status != 422 {
		t.Fatalf("adding volumes to an autoscaled service: %d %s", r.status, r.body)
	}

	// Databases.
	var db databaseView
	sw.w.owner.must(201, "POST", o+"/projects/"+sw.w.project+"/services", map[string]any{"name": "main-db",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	if r, _ := sw.patch(db.ID, map[string]any{"autoscale": cpu}); r.status != 422 || r.errField() != "autoscale" {
		t.Fatalf("database: %d %s", r.status, r.body)
	}

	// Workers.
	var project struct {
		Project core.Project `json:"project"`
	}
	sw.w.owner.must(201, "POST", o+"/projects", map[string]string{"name": "Functions"}, &project)
	var doc workerView
	sw.w.owner.must(201, "POST", o+"/projects/"+project.Project.ID+"/worker", map[string]string{}, &doc)
	if r, svc := sw.patch(doc.Service.ID, map[string]any{"autoscale": map[string]any{"min": 2, "max": 3, "in_flight_per_replica": 20}}); r.status != 200 || svc.Autoscale == nil || svc.Replicas != 2 {
		t.Fatalf("worker: %d %s", r.status, r.body)
	}
	// One created long ago that still has its /data volume cannot.
	os := sw.h.db.Org(sw.w.orgA)
	legacy, err := os.Service(t.Context(), doc.Service.ID)
	must(t, err)
	legacy.Autoscale, legacy.Replicas, legacy.Strategy = nil, 1, core.StrategyRecreate
	legacy.Stateful, legacy.Volumes = true, []core.Volume{{Name: "data", MountPath: "/data"}}
	must(t, os.UpdateService(t.Context(), legacy))
	if r, _ := sw.patch(doc.Service.ID, map[string]any{"autoscale": cpu}); r.status != 422 || r.errField() != "autoscale" {
		t.Fatalf("worker with its old volume: %d %s", r.status, r.body)
	}

	// A new service can be created autoscaled (the same validation).
	r := sw.w.owner.do("POST", o+"/projects/"+sw.w.project+"/services", map[string]any{"name": "born-auto",
		"source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80, "autoscale": map[string]any{"min": 2, "max": 4, "cpu_percent": 50}})
	if r.status != 201 {
		t.Fatalf("create autoscaled: %d %s", r.status, r.body)
	}
	var born core.Service
	r.json(t, &born)
	if born.Autoscale == nil || born.Replicas != 2 {
		t.Fatalf("created autoscaled %+v", born)
	}
}

func TestAutoscaleCountsAtMaxForQuota(t *testing.T) {
	sw := newScaleWorld(t)
	ctx := context.Background()
	id := sw.newSvc(t, "quota", nil)
	// w.svc, w.svc2 and the new one run 512 MB / 1 CPU each: 1536 MB, 3000 CPU configured.
	set := func(memMB, cpuMilli int) {
		if err := sw.h.db.Org(sw.w.orgA).UpdateQuotas(ctx, &core.Org{Name: "Acme Inc", MaxMemoryMB: memMB, MaxCPUMilli: cpuMilli}); err != nil {
			t.Fatal(err)
		}
	}
	scale := map[string]any{"min": 1, "max": 3, "cpu_percent": 70}

	// Memory: 1536 + 2*512 = 2560 does not fit in 2048.
	set(2048, 100000)
	if r, _ := sw.patch(id, map[string]any{"autoscale": scale}); r.status != 429 || r.errCode() != "quota_exceeded" {
		t.Fatalf("memory: %d %s", r.status, r.body)
	}
	if sw.stored(t, id).Autoscale != nil {
		t.Fatal("refused setting stored")
	}
	// The same service at its current fixed footprint is fine, and so is max = current.
	if r, _ := sw.patch(id, map[string]any{"health": map[string]any{"timeout_seconds": 3}}); r.status != 200 {
		t.Fatalf("fixed: %d %s", r.status, r.body)
	}
	if r, _ := sw.patch(id, map[string]any{"autoscale": map[string]any{"min": 1, "max": 1, "cpu_percent": 70}}); r.status != 200 {
		t.Fatalf("max=1: %d %s", r.status, r.body)
	}
	sw.patch(id, map[string]any{"autoscale": nil})
	// A max that fits is fine.
	set(2048+512, 100000)
	if r, _ := sw.patch(id, map[string]any{"autoscale": scale}); r.status != 200 {
		t.Fatalf("fits: %d %s", r.status, r.body)
	}
	sw.patch(id, map[string]any{"autoscale": nil})

	// CPU: 3000 + 2*1000 = 5000 does not fit in 4000.
	set(100000, 4000)
	if r, _ := sw.patch(id, map[string]any{"autoscale": scale}); r.status != 429 || r.errCode() != "quota_exceeded" {
		t.Fatalf("cpu: %d %s", r.status, r.body)
	}
	if r, _ := sw.patch(id, map[string]any{"replicas": 2}); r.status != 200 {
		t.Fatalf("fixed 2 replicas within quota: %d %s", r.status, r.body)
	}
}

func TestScaleService(t *testing.T) {
	sw := newScaleWorld(t)
	id := sw.newSvc(t, "scaled", nil)
	path := sw.o + "/services/" + id + "/scale"
	memberID := sw.w.member
	body := func(n int) map[string]any { return map[string]any{"replicas": n} }

	// Roles.
	if r := sw.viewer.do("POST", path, body(2)); r.status != 403 {
		t.Fatalf("viewer: %d %s", r.status, r.body)
	}
	for _, n := range []int{0, -1, 21, 100} {
		if r := sw.member.do("POST", path, body(n)); r.status != 422 || r.errField() != "replicas" {
			t.Fatalf("replicas %d: %d %s", n, r.status, r.body)
		}
	}
	if r := sw.member.do("POST", path, map[string]any{}); r.status != 422 {
		t.Fatalf("missing replicas: %d %s", r.status, r.body)
	}
	if len(sw.scaler.snapshot()) != 0 || sw.stored(t, id).Replicas != 1 {
		t.Fatal("a refused scale reached the scaler or the store")
	}

	// Success.
	var d core.Deployment
	sw.member.must(202, "POST", path, body(3), &d)
	if d.Trigger != core.TriggerScale || d.ServiceID != id || d.Status != core.DeployQueued {
		t.Fatalf("deployment %+v", d)
	}
	if got := sw.stored(t, id).Replicas; got != 3 {
		t.Fatalf("stored replicas %d", got)
	}
	calls := sw.scaler.snapshot()
	if len(calls) != 1 || calls[0].by != memberID || calls[0].serviceID != id || calls[0].envID != sw.w.prod || calls[0].replicas != 3 {
		t.Fatalf("scaler calls %+v (member %s)", calls, memberID)
	}
	time.Sleep(20 * time.Millisecond)
	sw.w.owner.must(202, "POST", path, body(2), nil)
	time.Sleep(20 * time.Millisecond)
	sw.w.owner.must(202, "POST", path, body(5), nil)

	// Events, newest first.
	var ev list[core.ScaleEvent]
	sw.viewer.must(200, "GET", sw.o+"/services/"+id+"/scale-events", nil, &ev)
	if len(ev.Items) != 3 || ev.Items[0].To != 5 || ev.Items[0].From != 2 || ev.Items[1].To != 2 || ev.Items[2].To != 3 || ev.Items[2].From != 1 {
		t.Fatalf("events %+v", ev.Items)
	}
	if e := ev.Items[2]; e.Actor != memberID || e.DeploymentID != d.ID || e.EnvironmentID != sw.w.prod || e.ServiceID != id {
		t.Fatalf("event %+v", e)
	}
	sw.viewer.must(200, "GET", sw.o+"/services/"+id+"/scale-events?limit=2", nil, &ev)
	if len(ev.Items) != 2 || ev.Items[0].To != 5 {
		t.Fatalf("limit 2: %+v", ev.Items)
	}
	sw.viewer.must(200, "GET", sw.o+"/services/"+id+"/scale-events?limit=1", nil, &ev)
	if len(ev.Items) != 1 {
		t.Fatalf("limit 1: %+v", ev.Items)
	}
	for _, q := range []string{"limit=0", "limit=201", "limit=-1", "limit=x"} {
		if r := sw.viewer.do("GET", sw.o+"/services/"+id+"/scale-events?"+q, nil); r.status != 422 || r.errField() != "limit" {
			t.Fatalf("%s: %d %s", q, r.status, r.body)
		}
	}

	// Audit.
	var log list[core.AuditEntry]
	sw.w.owner.must(200, "GET", sw.o+"/audit", nil, &log)
	n := 0
	for _, e := range log.Items {
		if e.Action == "service.scale" && e.Target == "service:"+id {
			n++
			if !strings.Contains(e.Meta, `"to"`) {
				t.Errorf("audit meta %s", e.Meta)
			}
		}
	}
	if n != 3 {
		t.Fatalf("%d service.scale audit entries", n)
	}
}

func TestScaleRefusals(t *testing.T) {
	sw := newScaleWorld(t)
	id := sw.newSvc(t, "scaled", nil)
	path := sw.o + "/services/" + id + "/scale"

	// Autoscaling manages the count.
	sw.patch(id, map[string]any{"autoscale": map[string]any{"min": 2, "max": 4, "cpu_percent": 70}})
	if r := sw.member.do("POST", path, map[string]any{"replicas": 3}); r.status != 409 {
		t.Fatalf("autoscaled: %d %s", r.status, r.body)
	}
	if len(sw.scaler.snapshot()) != 0 || sw.stored(t, id).Replicas != 2 {
		t.Fatal("autoscaled service was scaled")
	}
	sw.patch(id, map[string]any{"autoscale": nil})

	// Volumes.
	vol := sw.newSvc(t, "vol", map[string]any{"volumes": []map[string]string{{"name": "data", "mount_path": "/data"}}})
	if r := sw.member.do("POST", sw.o+"/services/"+vol+"/scale", map[string]any{"replicas": 2}); r.status != 409 {
		t.Fatalf("volumes: %d %s", r.status, r.body)
	}
	// Databases.
	var db databaseView
	sw.w.owner.must(201, "POST", sw.o+"/projects/"+sw.w.project+"/services", map[string]any{"name": "main-db",
		"source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	if r := sw.member.do("POST", sw.o+"/services/"+db.ID+"/scale", map[string]any{"replicas": 2}); r.status != 409 {
		t.Fatalf("database: %d %s", r.status, r.body)
	}
	if len(sw.scaler.snapshot()) != 0 {
		t.Fatal("refused scales reached the scaler")
	}

	// The orchestrator's refusals are conflicts and the count goes back.
	for _, tc := range []struct {
		name string
		err  error
		msg  string // part of the message the client must see
	}{
		{"busy", deploy.ErrScaleBusy, "in progress"},
		{"nothing live", deploy.ErrNothingLive, "deploy it first"},
		{"wrapped busy", fmt.Errorf("queue: %w", deploy.ErrScaleBusy), "in progress"},
		{"canary", deploy.ErrScaleCanary, "canary"},
		{"wrapped canary", fmt.Errorf("queue: %w", deploy.ErrScaleCanary), "canary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sw.scaler.fail(tc.err)
			if r := sw.member.do("POST", path, map[string]any{"replicas": 4}); r.status != 409 || r.errCode() != "conflict" || !strings.Contains(string(r.body), tc.msg) {
				t.Fatalf("%d %s", r.status, r.body)
			}
			if got := sw.stored(t, id).Replicas; got != 2 {
				t.Fatalf("replicas not restored: %d", got)
			}
			var ev list[core.ScaleEvent]
			sw.member.must(200, "GET", sw.o+"/services/"+id+"/scale-events", nil, &ev)
			if len(ev.Items) != 0 {
				t.Fatalf("event for a refused scale: %+v", ev.Items)
			}
		})
	}
	sw.scaler.fail(nil)

	// An unrelated scaler error is not a conflict and still restores the count.
	sw.scaler.fail(fmt.Errorf("boom"))
	if r := sw.member.do("POST", path, map[string]any{"replicas": 4}); r.status != 500 || sw.stored(t, id).Replicas != 2 {
		t.Fatalf("internal: %d %s replicas %d", r.status, r.body, sw.stored(t, id).Replicas)
	}
	sw.scaler.fail(nil)

	// The org quota applies to the new count.
	if err := sw.h.db.Org(sw.w.orgA).UpdateQuotas(context.Background(), &core.Org{Name: "Acme Inc", MaxMemoryMB: 2048, MaxCPUMilli: 100000}); err != nil {
		t.Fatal(err)
	}
	if r := sw.member.do("POST", path, map[string]any{"replicas": 10}); r.status != 429 || sw.stored(t, id).Replicas != 2 {
		t.Fatalf("quota: %d %s", r.status, r.body)
	}

	// No orchestrator: 503 and nothing changes.
	sw.h.s.d.Scaler = nil
	if r := sw.member.do("POST", path, map[string]any{"replicas": 2}); r.status != 503 || r.errCode() != "unavailable" || sw.stored(t, id).Replicas != 2 {
		t.Fatalf("nil scaler: %d %s", r.status, r.body)
	}
}

func TestScaleCrossOrg(t *testing.T) {
	sw := newScaleWorld(t)
	b := newOrgB(t, sw.h)
	// B's service id under A's org path: not found on both routes, whatever the role.
	if r := sw.w.owner.do("POST", sw.o+"/services/"+b.svc+"/scale", map[string]any{"replicas": 2}); r.status != 404 {
		t.Fatalf("scale: %d %s", r.status, r.body)
	}
	if r := sw.w.owner.do("GET", sw.o+"/services/"+b.svc+"/scale-events", nil); r.status != 404 {
		t.Fatalf("events: %d %s", r.status, r.body)
	}
	if len(sw.scaler.snapshot()) != 0 {
		t.Fatal("scaler called for another org's service")
	}
	// An event of B's service never shows up for A even by guessing the id in B's own org.
	if err := sw.h.db.Org(b.org).AddScaleEvent(context.Background(), &core.ScaleEvent{ServiceID: b.svc, EnvironmentID: b.prod, From: 1, To: 2, Actor: "x", Reason: "r", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var ev list[core.ScaleEvent]
	b.c.must(200, "GET", "/orgs/"+b.org+"/services/"+b.svc+"/scale-events", nil, &ev)
	if len(ev.Items) != 1 {
		t.Fatalf("own events %+v", ev.Items)
	}
}

// orgB is a second org with one service and one queued deployment.
type orgB struct {
	c              *client
	org, project   string
	prod, svc, dep string
}

func newOrgB(t *testing.T, h *harness) *orgB {
	t.Helper()
	h.createUser("b@example.com", "b password!")
	b := &orgB{c: h.login("b@example.com", "b password!")}
	var org core.Org
	b.c.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &org)
	b.org = org.ID
	var proj struct {
		Project core.Project     `json:"project"`
		Env     core.Environment `json:"production_environment"`
	}
	b.c.must(201, "POST", "/orgs/"+b.org+"/projects", map[string]string{"name": "B"}, &proj)
	b.project, b.prod = proj.Project.ID, proj.Env.ID
	var svc core.Service
	b.c.must(201, "POST", "/orgs/"+b.org+"/projects/"+b.project+"/services",
		map[string]any{"name": "b", "source": map[string]any{"type": "image", "image": "nginx:1.27"}, "port": 80}, &svc)
	b.svc = svc.ID
	var dep core.Deployment
	b.c.must(201, "POST", "/orgs/"+b.org+"/services/"+b.svc+"/deployments", map[string]string{"environment_id": b.prod}, &dep)
	b.dep = dep.ID
	return b
}

// The replica count belongs to the service, so scaling a preview would move production's too.
func TestScaleRefusesPreviewEnvironments(t *testing.T) {
	sw := newScaleWorld(t)
	id := sw.newSvc(t, "scaled-preview", nil)
	r := sw.member.do("POST", sw.o+"/services/"+id+"/scale", map[string]any{"replicas": 3, "environment_id": sw.w.preview})
	if r.status != 422 || r.errField() != "environment_id" {
		t.Fatalf("preview scale: %d %s", r.status, r.body)
	}
	if len(sw.scaler.snapshot()) != 0 || sw.stored(t, id).Replicas != 1 {
		t.Fatal("a refused scale reached the scaler or the store")
	}
}
