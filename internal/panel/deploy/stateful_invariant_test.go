package deploy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// The core invariant: a stateful service never has two running containers on its volumes.

// A recreate whose stop of the old container fails does not start the new copy: the deployment
// fails, the old instance is not marked stopped and goes back into the routes.
func TestRecreateFailsWhenOldStopFails(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", statefulVol)
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	oldCtr := e.instances(d1.ID)[0].ContainerID
	var bothRunning, started bool
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if s := m.GetStop(); s != nil && s.ContainerId == oldCtr {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "Error response from daemon: cannot stop container: tried to kill container, but did not receive an exit event"}, nil, true
		}
		if m.GetRun() != nil {
			e.agents.mu.Lock()
			started = true
			bothRunning = e.agents.running[oldCtr]
			e.agents.mu.Unlock()
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_db", nil)
	got := e.wait(d2.ID, core.DeployFailed)
	if bothRunning || started {
		t.Fatalf("recreate started a new copy while the old container (stop failed) still runs on the same volume\nevents:\n%s", e.events(d2.ID))
	}
	if !strings.Contains(got.Error, "previous version could not be stopped") {
		t.Fatalf("error = %q", got.Error)
	}
	if o := e.instances(d1.ID)[0]; o.State != core.InstanceHealthy || o.Weight != 100 {
		t.Fatalf("old instance after the failed stop: %+v", o)
	}
	if p := e.o.PendingCleanup("node1"); len(p) != 0 {
		t.Fatalf("the serving old container is queued for removal: %v", p)
	}
}

// The volume pin is stored per (service, environment): any number of deployments that never
// got a container (failed pulls, builds) does not lose it.
func TestVolumePinSurvivesManyFailures(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_db", statefulVol)
	shrinkNode(t, e, "node1", func(n *core.Node) { n.MemoryMB = 100 }) // land on node2
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	home := e.instances(d1.ID)[0].NodeID
	if home != "node2" {
		t.Fatalf("first deploy on %s", home)
	}
	// A recreate whose new copy fails its health check: old stopped, new failed. Nothing serves.
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: false, Detail: "boom"}}}, nil, true
		}
		return nil, nil, false
	})
	e.wait(e.queue("svc_db", nil).ID, core.DeployFailed)
	// Deployments that fail before they get a container (pull fails).
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "manifest unknown"}, nil, true
		}
		return nil, nil, false
	})
	n := 22
	if v, err := strconv.Atoi(os.Getenv("BERTH_TEST_N")); err == nil {
		n = v
	}
	for i := 0; i < n; i++ {
		e.wait(e.queue("svc_db", nil).ID, core.DeployFailed)
	}
	e.agents.setHook(nil)
	shrinkNode(t, e, "node1", func(n *core.Node) { n.MemoryMB = 8000 })
	shrinkNode(t, e, "node2", func(n *core.Node) { n.MemoryMB = 4000 })
	d := e.queue("svc_db", nil)
	e.wait(d.ID, core.DeployLive)
	if got := e.instances(d.ID)[0].NodeID; got != home {
		t.Fatalf("stateful service moved from %s (its volumes) to %s with empty volumes:\n%s", home, got, e.events(d.ID))
	}
}

// A service deployed before the pin was recorded finds its volume node in older deployments,
// beyond any recent window, and records it.
func TestVolumePinFallsBackToHistory(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_db", statefulVol)
	shrinkNode(t, e, "node1", func(n *core.Node) { n.MemoryMB = 100 })
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	ctx := context.Background()
	os_ := e.st.Org(e.org)
	// Stop the service out of band and forget the pin (data from before the pin existed).
	if err := e.o.StopService(ctx, e.org, "svc_db"); err != nil {
		t.Fatal(err)
	}
	if err := os_.SetVolumeNode(ctx, "svc_db", e.env, ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		d := &core.Deployment{ID: "dep_x" + strconv.Itoa(i), ProjectID: e.proj, ServiceID: "svc_db", EnvironmentID: e.env,
			Status: core.DeployFailed, CreatedAt: time.Now().Add(time.Duration(i) * time.Millisecond)}
		if err := os_.CreateDeployment(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	shrinkNode(t, e, "node1", func(n *core.Node) { n.MemoryMB = 8000 })
	shrinkNode(t, e, "node2", func(n *core.Node) { n.MemoryMB = 4000 })
	d := e.queue("svc_db", nil)
	e.wait(d.ID, core.DeployLive)
	if got := e.instances(d.ID)[0].NodeID; got != "node2" {
		t.Fatalf("started on %s, volumes are on node2", got)
	}
	if pin, _ := os_.VolumeNode(ctx, "svc_db", e.env); pin != "node2" {
		t.Fatalf("pin not recorded: %q", pin)
	}
}

// A recreate stops every copy that may still run, not only the routed ones: instances of an
// earlier deployment kept after ConfirmTimeout keep running next to the new copy otherwise
// (the service just became stateful by turning volume_overlap off).
func TestRecreateStopsDrainingAndKeptCopies(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.ConfirmTimeout = 50 * time.Millisecond })
	e.service("svc_up", func(s *core.Service) {
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
		s.VolumeOverlap = true
	})
	d1 := e.queue("svc_up", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	d2 := e.queue("svc_up", nil)
	e.wait(d2.ID, core.DeployLive)
	waitEvent(t, e, d2.ID, "keep running until they do")
	e.settle()
	oldCtr := e.instances(d1.ID)[0].ContainerID
	// PATCH volume_overlap off: services.go overlapTransition sets stateful (recreate).
	svc, _ := e.st.Org(e.org).Service(t.Context(), "svc_up")
	svc.VolumeOverlap, svc.Stateful, svc.Strategy = false, true, core.StrategyRecreate
	if err := e.st.Org(e.org).UpdateService(t.Context(), svc); err != nil {
		t.Fatal(err)
	}
	var both bool
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil {
			e.agents.mu.Lock()
			both = e.agents.running[oldCtr]
			e.agents.mu.Unlock()
		}
		return nil, nil, false
	})
	d3 := e.queue("svc_up", nil)
	e.wait(d3.ID, core.DeployLive)
	if both {
		t.Fatalf("stateful recreate started a copy while a kept copy of %s still runs on the volume\n%s", d1.ID, strings.TrimSpace(e.events(d3.ID)))
	}
	if i := e.instances(d1.ID)[0]; i.State != core.InstanceStopped {
		t.Fatalf("kept instance %+v", i)
	}
}

// A copy whose container could not be stopped (its node is unreachable) blocks every new copy
// of the stateful service until it is stopped, even when its row is not routed.
func TestStatefulStartRefusedWhileCopyMayRun(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", statefulVol)
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	ctx := context.Background()
	old := e.instances(d1.ID)[0]
	// A leftover a failed stop left: draining, out of the routes, its deployment superseded.
	_ = e.st.Org(e.org).UpdateInstanceRouting(ctx, old.ID, "", core.InstanceDraining, 0)
	_ = e.st.Org(e.org).UpdateDeploymentStatus(ctx, d1.ID, core.DeployLive, core.DeploySuperseded, "", time.Now())
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetStop() != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "daemon not responding"}, nil, true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_db", nil)
	got := e.wait(d2.ID, core.DeployFailed)
	if len(e.instances(d2.ID)) != 0 || !strings.Contains(got.Error, "could not be stopped") {
		t.Fatalf("d2 %q, instances %+v", got.Error, e.instances(d2.ID))
	}
	if i := e.instances(d1.ID)[0]; i.State != core.InstanceDraining {
		t.Fatalf("leftover %+v marked stopped although its stop failed", i)
	}
	// Once the stop goes through, the next recreate starts.
	e.agents.setHook(nil)
	d3 := e.queue("svc_db", nil)
	e.wait(d3.ID, core.DeployLive)
	if i := e.instances(d1.ID)[0]; i.State != core.InstanceStopped {
		t.Fatalf("leftover %+v", i)
	}
}

// A crash after the journal recorded an old instance as stopped but before the stop reached the
// agent: recovery finishes the stop (the row stays draining under the old, still live
// deployment, which no sweep stops).
func TestRecoveryFinishesJournaledStop(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, 1)
	e.service("svc_db", statefulVol)
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.stop()
	os_ := e.st.Org(e.org)
	old := e.instances(d1.ID)[0]
	_ = os_.UpdateInstanceRouting(ctx, old.ID, "", core.InstanceDraining, 0)
	d2 := &core.Deployment{ID: "dep_crashed", ProjectID: e.proj, ServiceID: "svc_db", EnvironmentID: e.env, Status: core.DeploySwitching, CreatedAt: time.Now()}
	_ = os_.CreateDeployment(ctx, d2)
	j := []journalEntry{{OrgID: e.org, DeploymentID: d2.ID, ServiceID: "svc_db", EnvID: e.env,
		Old: []oldRouting{{ID: old.ID, Weight: 100, State: core.InstanceHealthy}}, RoutesTouched: true, Stopped: []string{old.ID}}}
	b, _ := json.Marshal(j)
	if err := os.WriteFile(filepath.Join(e.dir, "deploy-journal.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	e.start()
	e.wait(d2.ID, core.DeployFailed)
	if i := e.instances(d1.ID)[0]; i.State != core.InstanceStopped {
		t.Fatalf("old instance %+v", i)
	}
	e.agents.mu.Lock()
	running := e.agents.running[old.ContainerID]
	e.agents.mu.Unlock()
	if running {
		t.Fatal("the old container still runs")
	}
}
