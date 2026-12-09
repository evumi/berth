package api

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeDiagnoser struct {
	mu    sync.Mutex
	calls []string
	res   *core.InstanceDiagnostics
	err   error
}

func (f *fakeDiagnoser) DiagnoseInstance(_ context.Context, nodeID, instanceID, containerID string) (*core.InstanceDiagnostics, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, nodeID+"/"+instanceID+"/"+containerID)
	return f.res, f.err
}

func (f *fakeDiagnoser) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestInstanceDiagnostics(t *testing.T) {
	fd := &fakeDiagnoser{}
	exit := 137
	mem := int64(300 << 20)
	fd.res = &core.InstanceDiagnostics{
		CollectedAt: time.Unix(1_700_000_000, 0).UTC(), State: "running", Image: "vikunja/vikunja:1", RestartCount: 2,
		ExitCode: &exit, ExitMessage: "Instance x was killed", MemoryUsageBytes: &mem, MemoryLimitBytes: 512 << 20,
		Command: []string{"/app/vikunja", "--token", "***"},
		Mounts:  []core.DiagnosticMount{{Target: "/app/data", Kind: "volume", Name: "berth-vol"}}, Ports: []core.DiagnosticPort{},
	}
	ft := &fakeTerminals{}
	h := newHarness(t, func(d *Deps) { d.Terminals = ft; d.Diagnostics = fd })
	w := setupWorld(t, h)
	ctx := context.Background()
	n := &core.Node{ID: "nod_diag1", Name: "tokyo-1", Status: core.NodeOnline, Worker: true}
	if err := h.db.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	mk := func(org string, node, ctr string, st core.InstanceState) *core.Instance {
		in := &core.Instance{DeploymentID: w.dep, NodeID: node, ContainerID: ctr, State: st}
		if err := h.db.Org(org).CreateInstance(ctx, in); err != nil {
			t.Fatal(err)
		}
		return in
	}
	live := mk(w.orgA, n.ID, "ctr_diag", core.InstanceHealthy)
	stopped := mk(w.orgA, n.ID, "ctr_old", core.InstanceStopped)
	h.createUser("viewer@example.com", "viewer password")
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/members", map[string]string{"email": "viewer@example.com", "role": "viewer"}, nil)
	viewer := h.login("viewer@example.com", "viewer password")
	member := h.login("member@example.com", "member password")
	path := func(org, inst string) string { return "/orgs/" + org + "/instances/" + inst + "/diagnostics" }

	// owner: the view, uncached, with the agent called for this instance's container
	r := w.owner.must(200, "GET", path(w.orgA, live.ID), nil, nil)
	if r.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control %q", r.header.Get("Cache-Control"))
	}
	var got core.InstanceDiagnostics
	if err := json.Unmarshal(r.body, &got); err != nil || got.State != "running" || got.RestartCount != 2 || len(got.Mounts) != 1 {
		t.Fatalf("body %s (%v)", r.body, err)
	}
	if fd.calls[0] != n.ID+"/"+live.ID+"/ctr_diag" {
		t.Fatalf("agent call %v", fd.calls)
	}

	// audited, without any of the content
	es, err := h.db.Org(w.orgA).AuditLog(ctx, 100, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	var audited bool
	for _, e := range es {
		if e.Action == "instance.diagnostics" {
			audited = true
			if e.Target != "instance:"+live.ID || strings.Contains(e.Meta, "vikunja") || strings.Contains(e.Meta, "token") {
				t.Fatalf("audit entry %+v", e)
			}
		}
	}
	if !audited {
		t.Fatal("no audit entry")
	}

	// roles: the terminal's. Members only with the team setting, viewers never.
	before := fd.count()
	viewer.must(403, "GET", path(w.orgA, live.ID), nil, nil)
	member.must(403, "GET", path(w.orgA, live.ID), nil, nil)
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA, map[string]any{"terminal_for_members": true}, nil)
	member.must(200, "GET", path(w.orgA, live.ID), nil, nil)
	if fd.count() != before+1 {
		t.Fatalf("refused requests reached the agent: %d calls", fd.count())
	}

	// another org's instance and an unknown id are "not found"
	var orgB core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &orgB)
	for _, id := range []string{"ins_doesnotexist", live.ID} {
		w.owner.must(404, "GET", path(orgB.ID, id), nil, nil)
	}

	// not running, offline node, old agent, vanished container, agent failure
	w.owner.must(409, "GET", path(w.orgA, stopped.ID), nil, nil)
	off := &core.Node{ID: "nod_diag_off", Name: "home", Status: core.NodeOffline, Worker: true}
	if err := h.db.System().UpsertNode(ctx, off); err != nil {
		t.Fatal(err)
	}
	onOff := mk(w.orgA, off.ID, "ctr_off", core.InstanceHealthy)
	if r := w.owner.must(503, "GET", path(w.orgA, onOff.ID), nil, nil); r.errCode() != "node_offline" {
		t.Fatalf("code %s", r.errCode())
	}
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{core.ErrDiagnosticsUnsupported, 501, "agent_too_old"},
		{core.ErrDiagnosticsGone, 409, "conflict"},
		{context.DeadlineExceeded, 502, "unavailable"},
	} {
		fd.mu.Lock()
		fd.err = tc.err
		fd.mu.Unlock()
		if r := w.owner.must(tc.status, "GET", path(w.orgA, live.ID), nil, nil); r.errCode() != tc.code {
			t.Fatalf("%v: code %s", tc.err, r.errCode())
		}
	}
}

func TestInstanceDiagnosticsUnavailableAndRateLimit(t *testing.T) {
	// no diagnoser wired: 503, not a hang or a panic
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx := context.Background()
	n := &core.Node{ID: "nod_d2", Name: "n", Status: core.NodeOnline, Worker: true}
	if err := h.db.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	in := &core.Instance{DeploymentID: w.dep, NodeID: n.ID, ContainerID: "c", State: core.InstanceHealthy}
	if err := h.db.Org(w.orgA).CreateInstance(ctx, in); err != nil {
		t.Fatal(err)
	}
	w.owner.must(503, "GET", "/orgs/"+w.orgA+"/instances/"+in.ID+"/diagnostics", nil, nil)

	fd := &fakeDiagnoser{res: &core.InstanceDiagnostics{State: "running"}}
	h2 := newHarness(t, func(d *Deps) { d.Diagnostics = fd })
	w2 := setupWorld(t, h2)
	if err := h2.db.System().UpsertNode(ctx, n); err != nil {
		t.Fatal(err)
	}
	in2 := &core.Instance{DeploymentID: w2.dep, NodeID: n.ID, ContainerID: "c", State: core.InstanceHealthy}
	if err := h2.db.Org(w2.orgA).CreateInstance(ctx, in2); err != nil {
		t.Fatal(err)
	}
	p := "/orgs/" + w2.orgA + "/instances/" + in2.ID + "/diagnostics"
	for i := 0; i < diagnosticsPerMinute; i++ {
		w2.owner.must(200, "GET", p, nil, nil)
	}
	if r := w2.owner.must(429, "GET", p, nil, nil); r.errCode() != "rate_limited" {
		t.Fatalf("code %s", r.errCode())
	}
	if fd.count() != diagnosticsPerMinute {
		t.Fatalf("%d agent calls", fd.count())
	}
}
