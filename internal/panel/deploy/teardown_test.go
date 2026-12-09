package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func withVolumes(s *core.Service) {
	s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	s.Stateful = true
	s.Strategy = core.StrategyRecreate
}

func (e *tenv) openPreview(id string) string {
	e.t.Helper()
	env := &core.Environment{ID: id, ProjectID: e.proj, Kind: core.EnvPreview, Name: "pr-" + id, Status: core.EnvActive}
	if err := e.st.Org(e.org).CreateEnvironment(context.Background(), env); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *tenv) queueIn(svcID, envID string) *core.Deployment {
	return e.queue(svcID, func(d *core.Deployment) { d.EnvironmentID = envID })
}

// runningContainers lists the fake agent's containers still running.
func (e *tenv) runningContainers() []string {
	e.agents.mu.Lock()
	defer e.agents.mu.Unlock()
	var out []string
	for id, on := range e.agents.running {
		if on {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (e *tenv) hello(node string, containers ...*agentpb.RunningContainer) {
	e.t.Helper()
	n, err := e.st.System().Node(context.Background(), node)
	if err != nil {
		e.t.Fatal(err)
	}
	e.o.OnHello(context.Background(), *n, &agentpb.Hello{NodeId: node, Containers: containers})
}

func (e *tenv) removals() []core.Removal {
	rs, _ := e.st.System().Removals(context.Background(), "")
	return rs
}

func TestDeleteServiceRemovesEverything(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	pr := e.openPreview("env_pr1")
	e.service("svc_app", func(s *core.Service) { s.Replicas = 2 })
	e.service("svc_db", withVolumes)
	for _, env := range []string{e.env, pr} {
		for _, svc := range []string{"svc_app", "svc_db"} {
			e.wait(e.queueIn(svc, env).ID, core.DeployLive)
		}
	}
	e.settle()
	queued := e.queue("svc_db", nil) // still queued when the delete starts
	e.o.mu.Lock()
	e.o.held["svc_db|"]++ // keep it queued
	e.o.mu.Unlock()
	e.agents.reset()

	rep, err := e.o.DeleteService(ctx, e.org, "svc_db")
	if err != nil {
		t.Fatal(err)
	}
	if rep.ContainersStopped != 2 || rep.ContainersQueued != 0 || rep.DeploymentsCancelled != 1 {
		t.Fatalf("report %+v", rep)
	}
	if _, err := e.st.Org(e.org).Service(ctx, "svc_db"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("service row: %v", err)
	}
	if _, err := e.st.Org(e.org).Deployment(ctx, queued.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("deployment rows of a deleted service kept")
	}
	vols := e.agents.cmds("removevolumes")
	if len(vols) != 1 || vols[0].msg.GetRemoveVolumes().GetServiceId() != "svc_db" || vols[0].msg.GetRemoveVolumes().GetEnvironmentId() != "" {
		t.Fatalf("volume removals %v", e.agents.kinds())
	}
	if len(rep.VolumesRemoved) != 0 || rep.VolumesQueued != 0 { // the fake removes nothing by name
		t.Fatalf("report volumes %+v", rep)
	}
	// Routes no longer name it, the app's containers still run, nothing of the db does.
	routes := e.agents.cmds("routes")
	if y := string(routes[len(routes)-1].msg.GetRoutes().TraefikYaml); strings.Contains(y, "db.example.org") || !strings.Contains(y, "app.example.org") {
		t.Fatal(y)
	}
	for _, c := range e.runningContainers() {
		inst := strings.TrimPrefix(c, "ctr-")
		if i, err := e.st.Org(e.org).Instance(ctx, inst); err != nil || i.ServiceID != "svc_app" {
			t.Fatalf("container %s of a deleted service still runs", c)
		}
	}
	if len(e.runningContainers()) != 4 {
		t.Fatalf("the app lost containers: %v", e.runningContainers())
	}
	if len(e.o.PendingCleanup("node1")) != 0 || len(e.removals()) != 0 {
		t.Fatalf("queue left: %v %v", e.o.PendingCleanup("node1"), e.removals())
	}
	// Another org cannot delete it.
	if _, err := e.o.DeleteService(ctx, "org_other", "svc_app"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org delete: %v", err)
	}
	// A new deployment of the deleted service is refused by the store.
	if err := e.st.Org(e.org).CreateDeployment(ctx, &core.Deployment{ID: "dep_late", ServiceID: "svc_db", EnvironmentID: e.env}); err == nil {
		t.Fatal("deployment of a deleted service accepted")
	}
}

// A delete while the deployment is building, pulling or starting: the run is cancelled and
// waited for, the build is cancelled on the agent, a container the agent was still creating is
// removed by instance id, and nothing starts afterwards.
func TestDeleteDuringDeployment(t *testing.T) {
	cases := []struct {
		name  string
		block string // command kind the agent sits on
		svc   func(*core.Service)
		check func(t *testing.T, e *tenv)
	}{
		{name: "building", block: "build", svc: func(s *core.Service) {
			s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://example.com/r.git", Branch: "main"}
		}, check: func(t *testing.T, e *tenv) {
			deadline := time.Now().Add(5 * time.Second)
			for len(e.agents.cmds("stopstream")) == 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			builds, stops := e.agents.cmds("build"), e.agents.cmds("stopstream")
			if len(builds) != 1 || len(stops) == 0 || stops[0].msg.GetStopStream().GetStreamId() != builds[0].msg.RequestId {
				t.Fatalf("build not cancelled on the agent: %v", e.agents.kinds())
			}
		}},
		{name: "pulling", block: "pull", svc: nil},
		{name: "starting", block: "run", svc: withVolumes, check: func(t *testing.T, e *tenv) {
			var byInst []string
			for _, c := range e.agents.cmds("remove") {
				if id := c.msg.GetRemove().GetInstanceId(); id != "" {
					byInst = append(byInst, id)
				}
			}
			if len(byInst) == 0 {
				t.Fatalf("no removal by instance id: %v", e.agents.kinds())
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			ctx := context.Background()
			e.service("svc_x", tc.svc)
			entered := make(chan struct{})
			e.agents.setHook(wrapUntilCancelled(e, tc.block, entered))
			d := e.queue("svc_x", nil)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatalf("never reached %s", tc.block)
			}
			rep, err := e.o.DeleteService(ctx, e.org, "svc_x")
			if err != nil {
				t.Fatal(err)
			}
			if rep.DeploymentsCancelled != 1 {
				t.Fatalf("report %+v", rep)
			}
			if _, err := e.st.Org(e.org).Deployment(ctx, d.ID); !errors.Is(err, core.ErrNotFound) {
				t.Fatal("deployment row kept")
			}
			if r := e.runningContainers(); len(r) != 0 {
				t.Fatalf("containers left: %v (commands %v)", r, e.agents.kinds())
			}
			n := len(e.agents.cmds("run"))
			time.Sleep(100 * time.Millisecond)
			if len(e.agents.cmds("run")) != n {
				t.Fatal("a container was started after the delete")
			}
			if tc.check != nil {
				tc.check(t, e)
			}
		})
	}
}

// wrapUntilCancelled makes the agent sit on one command kind until the run's context ends.
func wrapUntilCancelled(e *tenv, kind string, entered chan struct{}) func(string, *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	var signalled bool
	return func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if cmdKind(m) != kind {
			return nil, nil, false
		}
		if r := m.GetRun(); r != nil {
			e.agents.mu.Lock()
			e.agents.running["ctr-"+r.InstanceId] = true // created on the agent; the result is lost
			e.agents.mu.Unlock()
		}
		if !signalled {
			signalled = true
			close(entered)
		}
		// Block until the delete holds the service (and so has cancelled the run).
		deadline := time.After(5 * time.Second)
		for {
			e.o.mu.Lock()
			held := e.o.held["svc_x|"] > 0
			e.o.mu.Unlock()
			if held {
				return nil, context.Canceled, true
			}
			select {
			case <-deadline:
				return nil, errors.New("test: never cancelled"), true
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
}

// The node is unreachable during the delete: the delete still succeeds, the containers and the
// volumes are queued durably, and the node's reconnect removes them, also after a panel restart.
func TestDeleteWithNodeOfflineThenReconnect(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same process"
		if restart {
			name = "after a panel restart"
		}
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			ctx := context.Background()
			e.service("svc_v", withVolumes)
			d := e.queue("svc_v", nil)
			e.wait(d.ID, core.DeployLive)
			e.settle()
			inst := e.instances(d.ID)[0]
			e.agents.mu.Lock()
			e.agents.offline["node1"] = true
			e.agents.mu.Unlock()

			rep, err := e.o.DeleteService(ctx, e.org, "svc_v")
			if err != nil {
				t.Fatal(err)
			}
			if rep.ContainersQueued != 1 || rep.VolumesQueued != 1 || len(rep.Warnings) == 0 {
				t.Fatalf("report %+v", rep)
			}
			if _, err := e.st.Org(e.org).Service(ctx, "svc_v"); !errors.Is(err, core.ErrNotFound) {
				t.Fatal("delete did not go through")
			}
			if rs := e.removals(); len(rs) != 2 {
				t.Fatalf("durable queue %+v", rs)
			}
			if restart {
				e.stop()
				e.start()
				deadline := time.Now().Add(5 * time.Second)
				for len(e.o.PendingCleanup("node1")) != 2 && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
			}
			e.agents.mu.Lock()
			e.agents.offline["node1"] = false
			e.agents.mu.Unlock()
			e.agents.reset()
			e.hello("node1", &agentpb.RunningContainer{InstanceId: inst.ID, ContainerId: inst.ContainerID, State: "running"})
			if r := e.runningContainers(); len(r) != 0 {
				t.Fatalf("containers left: %v", r)
			}
			k := e.agents.kinds()
			si, vi := slices.Index(k, "stop"), slices.Index(k, "removevolumes")
			if si < 0 || vi < 0 || vi < si {
				t.Fatalf("want the container stopped before the volumes go: %v", k)
			}
			if p := e.o.PendingCleanup("node1"); len(p) != 0 || len(e.removals()) != 0 {
				t.Fatalf("queue left: %v / %+v", p, e.removals())
			}
		})
	}
}

// A crash after the tombstone but before the rows went: the next start finishes the delete.
func TestCrashMidDeleteIsFinishedAtStartup(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_c", withVolumes)
	d := e.queue("svc_c", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	e.stop()
	// What a crash right after MarkServiceDeleting leaves.
	if err := e.st.Org(e.org).MarkServiceDeleting(ctx, "svc_c"); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	e.start()
	deadline := time.Now().Add(5 * time.Second)
	for {
		// Startup recovery deletes the service row before finishing its durable
		// volume queue. Observe both stages before asserting the agent commands.
		if _, err := e.st.Org(e.org).Service(ctx, "svc_c"); errors.Is(err, core.ErrNotFound) && len(e.o.PendingCleanup("node1")) == 0 && len(e.removals()) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("interrupted delete not finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if r := e.runningContainers(); len(r) != 0 {
		t.Fatalf("containers left: %v", r)
	}
	if len(e.agents.cmds("removevolumes")) != 1 {
		t.Fatalf("volumes not removed: %v", e.agents.kinds())
	}
}

// A project with previews on two nodes: every instance of every environment stops, volumes and
// networks go on both nodes, and the rows are gone.
func TestDeleteProjectWithPreviewsOnTwoNodes(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	pr := e.openPreview("env_pr2")
	e.service("svc_web", func(s *core.Service) { s.Replicas = 2 })
	e.service("svc_pg", withVolumes)
	for _, env := range []string{e.env, pr} {
		for _, svc := range []string{"svc_web", "svc_pg"} {
			e.wait(e.queueIn(svc, env).ID, core.DeployLive)
		}
	}
	e.settle()
	nodes := map[string]bool{}
	for _, c := range e.runningContainers() {
		i, _ := e.st.Org(e.org).Instance(ctx, strings.TrimPrefix(c, "ctr-"))
		nodes[i.NodeID] = true
	}
	if len(nodes) != 2 {
		t.Fatalf("want instances on two nodes, got %v", nodes)
	}
	e.agents.reset()
	rep, err := e.o.DeleteProject(ctx, e.org, e.proj)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ContainersStopped != 6 || len(rep.Services) != 2 {
		t.Fatalf("report %+v", rep)
	}
	if r := e.runningContainers(); len(r) != 0 {
		t.Fatalf("containers left: %v", r)
	}
	if _, err := e.st.Org(e.org).Project(ctx, e.proj); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("project row kept")
	}
	vols := map[string]bool{}
	for _, c := range e.agents.cmds("removevolumes") {
		vols[c.node+"/"+c.msg.GetRemoveVolumes().GetServiceId()] = true
	}
	if !vols["node1/svc_pg"] && !vols["node2/svc_pg"] {
		t.Fatalf("volumes of the database not removed: %v", vols)
	}
	nets := map[string]bool{}
	for _, c := range e.agents.cmds("removenetwork") {
		nets[c.node+"/"+c.msg.GetRemoveNetwork().GetEnvironmentId()] = true
	}
	for n := range nodes {
		for _, env := range []string{e.env, pr} {
			if !nets[n+"/"+env] {
				t.Fatalf("network of %s not removed on %s: %v", env, n, nets)
			}
		}
	}
	if len(e.removals()) != 0 {
		t.Fatalf("queue left: %+v", e.removals())
	}
}

// Removing a node with a stateful service on it: its instances stop counting (the service is
// not blocked by its single-copy guard), its queue is dropped, and the service redeploys
// elsewhere on new volumes.
func TestNodeRemovalWithStatefulService(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	e.service("svc_s", withVolumes)
	// Place it on node2.
	if err := e.st.Org(e.org).SetVolumeNode(ctx, "svc_s", e.env, "node2"); err != nil {
		t.Fatal(err)
	}
	d := e.queue("svc_s", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	if i := e.instances(d.ID)[0]; i.NodeID != "node2" {
		t.Fatalf("placed on %s", i.NodeID)
	}
	e.o.queueCleanup("node2", cleanupItem{container: "ctr-old", org: e.org})
	e.agents.reset()
	e.o.NodeRemoved(ctx, "node2")
	if err := e.st.System().(interface {
		DeleteNode(context.Context, string) error
	}).DeleteNode(ctx, "node2"); err != nil {
		t.Fatal(err)
	}
	if i := e.instances(d.ID)[0]; i.State != core.InstanceStopped || i.Weight != 0 {
		t.Fatalf("instance on the removed node: %+v", i)
	}
	if len(e.agents.cmds("stop")) == 0 {
		t.Fatal("containers of a connected node being removed were not stopped")
	}
	if len(e.o.PendingCleanup("node2")) != 0 || len(e.removals()) != 0 {
		t.Fatal("queue of the removed node kept")
	}
	ds, _ := e.st.Org(e.org).Deployments(ctx, "svc_s", e.env, 10)
	var move *core.Deployment
	for i := range ds {
		if ds[i].Trigger == "config" {
			move = &ds[i]
		}
	}
	if move == nil {
		t.Fatal("no redeploy queued")
	}
	e.o.Kick()
	got := e.wait(move.ID, core.DeployLive)
	if i := e.instances(got.ID)[0]; i.NodeID != "node1" {
		t.Fatalf("moved to %s", i.NodeID)
	}
	if !strings.Contains(e.events(move.ID), "has been removed") {
		t.Fatalf("no warning about the new volumes:\n%s", e.events(move.ID))
	}
}

// A preview close: data removals are queued before the status changes and stop, volumes and the
// network go, the pin is released. A close whose status change fails (reopened meanwhile)
// stops nothing and removes no data.
func TestTeardownEnvironment(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	pr := e.openPreview("env_pr3")
	e.service("svc_p", withVolumes)
	d := e.queueIn("svc_p", pr)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	e.agents.reset()

	reopened := errors.New("the pull request was reopened")
	if err := e.o.TeardownEnvironment(ctx, e.org, pr, func(context.Context) error { return reopened }); !errors.Is(err, reopened) {
		t.Fatalf("err = %v", err)
	}
	if len(e.agents.cmds("stop")) != 0 || len(e.runningContainers()) != 1 {
		t.Fatal("a preview that was not closed was stopped")
	}
	e.o.flushCleanup("node1")
	if len(e.agents.cmds("removevolumes")) != 0 {
		t.Fatal("data of a live preview removed")
	}

	setDeleted := func(ctx context.Context) error {
		return e.st.Org(e.org).UpdateEnvironmentStatus(ctx, pr, core.EnvActive, core.EnvDeleted, "", time.Time{})
	}
	if err := e.o.TeardownEnvironment(ctx, e.org, pr, setDeleted); err != nil {
		t.Fatal(err)
	}
	if r := e.runningContainers(); len(r) != 0 {
		t.Fatalf("containers left: %v", r)
	}
	vols := e.agents.cmds("removevolumes")
	if len(vols) != 1 || vols[0].msg.GetRemoveVolumes().GetEnvironmentId() != pr {
		t.Fatalf("volume removal %v", e.agents.kinds())
	}
	if len(e.agents.cmds("removenetwork")) != 1 {
		t.Fatalf("network removal %v", e.agents.kinds())
	}
	if pin, _ := e.st.Org(e.org).VolumeNode(ctx, "svc_p", pr); pin != "" {
		t.Fatalf("pin kept: %s", pin)
	}
	if len(e.removals()) != 0 {
		t.Fatalf("queue left: %+v", e.removals())
	}
}

// A crash between a preview's status change and its stop: the next start stops what still
// runs there and removes its data.
func TestClosedPreviewFinishedAtStartup(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	pr := e.openPreview("env_pr4")
	e.service("svc_q", withVolumes)
	d := e.queueIn("svc_q", pr)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	e.stop()
	if err := e.st.Org(e.org).UpdateEnvironmentStatus(ctx, pr, core.EnvActive, core.EnvDeleted, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	e.agents.reset()
	e.start()
	deadline := time.Now().Add(5 * time.Second)
	for len(e.runningContainers()) != 0 || len(e.agents.cmds("removevolumes")) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("closed preview not finished: running %v, commands %v", e.runningContainers(), e.agents.kinds())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A data removal whose service lives is never sent, and lapses after a while.
func TestDataRemovalWaitsForItsTarget(t *testing.T) {
	// Atomic: the orchestrator's other loops (log retention) read the clock too.
	var now atomic.Int64
	now.Store(time.Now().UnixNano())
	// No background cleanup loop: a concurrent flush makes this test's flush a no-op ("already
	// flushing") and the item looks still queued.
	e := newTestEnv(t, 1, func(c *Config) { c.Now = func() time.Time { return time.Unix(0, now.Load()) }; c.CleanupRetry = -1 })
	e.service("svc_alive", withVolumes)
	e.o.queueCleanup("node1", cleanupItem{kind: core.RemoveVolumesKind, org: e.org, svc: "svc_alive"})
	e.o.flushCleanup("node1")
	if len(e.agents.cmds("removevolumes")) != 0 || len(e.o.PendingCleanup("node1")) != 1 {
		t.Fatal("volumes of a live service removed")
	}
	now.Add(int64(abandonedAfter + time.Minute))
	e.o.flushCleanup("node1")
	if len(e.agents.cmds("removevolumes")) != 0 || len(e.o.PendingCleanup("node1")) != 0 || len(e.removals()) != 0 {
		t.Fatal("an abandoned removal was not dropped (or was sent)")
	}
}

// A volume still in use stays queued with its error, and goes once it is free.
func TestVolumeInUseStaysQueued(t *testing.T) {
	e := newTestEnv(t, 1)
	inUse := true
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRemoveVolumes() != nil && inUse {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: "volume x is still in use by a container"}, nil, true
		}
		return nil, nil, false
	})
	e.o.queueCleanup("node1", cleanupItem{kind: core.RemoveVolumesKind, org: e.org, svc: "svc_gone"})
	e.o.flushCleanup("node1")
	rs := e.removals()
	if len(rs) != 1 || rs[0].Attempts != 1 || !strings.Contains(rs[0].LastError, "in use") {
		t.Fatalf("queue %+v", rs)
	}
	inUse = false
	e.o.flushCleanup("node1")
	if len(e.removals()) != 0 {
		t.Fatalf("queue %+v", e.removals())
	}
}

func TestDeleteServiceCascadesOwnedResources(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("owner", nil)
	e.service("d2", func(s *core.Service) { s.OwnerServiceID = "owner"; s.Platform = core.PlatformD2; withVolumes(s) })
	e.service("unrelated", nil)
	if _, err := e.o.DeleteService(ctx, e.org, "owner"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"owner"} {
		if _, err := e.st.Org(e.org).Service(ctx, id); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("%s remains: %v", id, err)
		}
	}
	if _, err := e.st.Org(e.org).Service(ctx, "d2"); err != nil {
		t.Fatal("project D2 deleted", err)
	}
	if _, err := e.st.Org(e.org).Service(ctx, "unrelated"); err != nil {
		t.Fatal(err)
	}
}

func TestD2PreviewCleanupPreservesProduction(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	pr := e.openPreview("d2-preview")
	e.service("d2", func(s *core.Service) { s.Platform = core.PlatformD2; withVolumes(s) })
	prod := e.queueIn("d2", e.env)
	e.wait(prod.ID, core.DeployLive)
	preview := e.queueIn("d2", pr)
	e.wait(preview.ID, core.DeployLive)
	e.settle()
	if err := e.o.TeardownEnvironment(ctx, e.org, pr, func(ctx context.Context) error {
		return e.st.Org(e.org).UpdateEnvironmentStatus(ctx, pr, core.EnvActive, core.EnvDeleted, "", time.Time{})
	}); err != nil {
		t.Fatal(err)
	}
	vols := e.agents.cmds("removevolumes")
	if len(vols) != 0 {
		t.Fatalf("wrong environment volumes removed: %+v", vols)
	}
	if len(e.runningContainers()) != 1 {
		t.Fatalf("production should remain: %v", e.runningContainers())
	}
	if _, err := e.st.Org(e.org).Service(ctx, "d2"); err != nil {
		t.Fatal(err)
	}
}

func TestOwnedCleanupFailureRetainsServiceForRetry(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("owner", nil)
	fail := true
	e.o.hooks.ServiceResourcesDeleting = func(context.Context, store.OrgStore, *core.Service) ([]string, error) {
		if fail {
			return nil, errors.New("storage unavailable")
		}
		return nil, nil
	}
	if _, err := e.o.DeleteService(ctx, e.org, "owner"); err == nil {
		t.Fatal("cleanup failure ignored")
	}
	s, err := e.st.Org(e.org).Service(ctx, "owner")
	if err != nil || !s.Deleting {
		t.Fatalf("tombstone lost: %+v %v", s, err)
	}
	fail = false
	if _, err := e.o.DeleteService(ctx, e.org, "owner"); err != nil {
		t.Fatal(err)
	}
}

// A database previews now share keeps the volume its pull request copy had from before the
// switch (it is never removed automatically); a per-environment database's copy goes with the
// preview as before.
func TestSharedPreviewDatabaseCleanupKeepsLegacyCopy(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	os := e.st.Org(e.org)
	pr := e.openPreview("db-preview")
	asDB := func(s *core.Service) {
		s.Public, s.Port = false, 5432
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}
		withVolumes(s)
	}
	e.service("shared", asDB)
	e.service("own", asDB)
	for _, id := range []string{"shared", "own"} {
		d := e.queueIn(id, pr)
		e.wait(d.ID, core.DeployLive)
	}
	e.settle()
	if err := os.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: "shared", ProjectID: e.proj, Mode: store.PreviewDatabaseShared}); err != nil {
		t.Fatal(err)
	}
	if err := os.SetPreviewDatabase(ctx, &store.PreviewDatabase{ServiceID: "own", ProjectID: e.proj, Mode: store.PreviewDatabaseEnvironment}); err != nil {
		t.Fatal(err)
	}
	if err := e.o.TeardownEnvironment(ctx, e.org, pr, func(ctx context.Context) error {
		return os.UpdateEnvironmentStatus(ctx, pr, core.EnvActive, core.EnvDeleted, "", time.Time{})
	}); err != nil {
		t.Fatal(err)
	}
	var removed []string
	for _, c := range e.agents.cmds("removevolumes") {
		removed = append(removed, c.msg.GetRemoveVolumes().GetServiceId())
	}
	if slices.Contains(removed, "shared") || !slices.Contains(removed, "own") {
		t.Fatalf("volume removals %v", removed)
	}
}

// The agent's own id check decides each removal (field report: svc_evumi_<suffix> was refused
// as "not a panel id" and retried forever). Old and org-scoped service ids are removed and leave
// the queue; a volume still in use stays queued until it is free.
func TestVolumeRemovalOfScopedServiceIDsLeavesTheQueue(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.CleanupRetry = -1 })
	var mu sync.Mutex
	inUse := true
	var prefixes []string
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		rv := m.GetRemoveVolumes()
		if rv == nil {
			return nil, nil, false
		}
		p, err := docker.VolumePrefix(rv.GetOrgId(), rv.GetServiceId(), rv.GetEnvironmentId())
		if err != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: err.Error()}, nil, true
		}
		mu.Lock()
		defer mu.Unlock()
		if inUse && strings.Contains(p, "svc_evumi_") {
			return &agentpb.CommandResult{RequestId: m.RequestId, Error: "volume " + p + "data is still in use by a container"}, nil, true
		}
		prefixes = append(prefixes, p)
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true}, nil, true
	})
	e.o.queueCleanup("node1", cleanupItem{kind: core.RemoveVolumesKind, org: "org_abc", svc: "svc_evumi_ab2c7d"})
	e.o.queueCleanup("node1", cleanupItem{kind: core.RemoveVolumesKind, org: "org_abc", svc: "svc_legacy234567"})
	e.o.flushCleanup("node1")
	rs := e.removals()
	if len(rs) != 1 || rs[0].ServiceID != "svc_evumi_ab2c7d" || !strings.Contains(rs[0].LastError, "in use") {
		t.Fatalf("queue %+v", rs)
	}
	mu.Lock()
	inUse = false
	mu.Unlock()
	e.o.flushCleanup("node1")
	if len(e.removals()) != 0 || len(e.o.PendingCleanup("node1")) != 0 {
		t.Fatalf("queue %+v", e.removals())
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(prefixes, []string{"berth-org_abc-svc_legacy234567-", "berth-org_abc-svc_evumi_ab2c7d-"}) {
		t.Fatalf("removed prefixes %v", prefixes)
	}
}

func volumeRemovalNodes(e *tenv, svc string) []string {
	var out []string
	for _, c := range e.agents.cmds("removevolumes") {
		if c.msg.GetRemoveVolumes().GetServiceId() == svc {
			out = append(out, c.node)
		}
	}
	slices.Sort(out)
	return out
}

// A deployment that failed to start leaves an instance row with no container id; the agent may
// have created the named volumes before it failed. Deleting the service still asks that node
// (and every other one) to remove them.
func TestDeleteServiceAfterFailedDeploymentRemovesVolumes(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	e.service("svc_fail", withVolumes)
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil {
			return nil, errors.New("runsc start: exit status 128"), true
		}
		return nil, nil, false
	})
	d := e.queue("svc_fail", nil)
	e.wait(d.ID, core.DeployFailed)
	e.settle()
	insts := e.instances(d.ID)
	if len(insts) == 0 || insts[0].ContainerID != "" || insts[0].State != core.InstanceFailed {
		t.Fatalf("want a failed instance without a container: %+v", insts)
	}
	e.agents.setHook(nil)
	e.agents.reset()
	if _, err := e.o.DeleteService(ctx, e.org, "svc_fail"); err != nil {
		t.Fatal(err)
	}
	// The node the failed start went to is waited for, so its removal is done at return; the
	// other node's removal runs in the background and may or may not have run yet
	// (TestDeleteServiceDoesNotWaitOnNodesThatNeverRanIt holds it to prove it is not waited on).
	if got := volumeRemovalNodes(e, "svc_fail"); !slices.Contains(got, "node1") {
		t.Fatalf("volume removals at return on %v", got)
	}
	e.settle()
	if got := volumeRemovalNodes(e, "svc_fail"); !slices.Equal(got, []string{"node1", "node2"}) {
		t.Fatalf("volume removals on %v", got)
	}
	if len(e.removals()) != 0 {
		t.Fatalf("queue left: %+v", e.removals())
	}
}

// A service that moved leaves volumes on the node it left. Even when no row names that node any
// more (history pruned, a failed placement), deleting the service reaches it: every node is
// asked, and the agent removes only volumes named for this org and service.
func TestDeleteServiceReachesNodesNoRowNames(t *testing.T) {
	e := newTestEnv(t, 3)
	ctx := context.Background()
	e.service("svc_moved", withVolumes)
	e.wait(e.queue("svc_moved", nil).ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	rep, err := e.o.DeleteService(ctx, e.org, "svc_moved")
	if err != nil {
		t.Fatal(err)
	}
	e.settle()
	if got := volumeRemovalNodes(e, "svc_moved"); !slices.Equal(got, []string{"node1", "node2", "node3"}) {
		t.Fatalf("volume removals on %v (report %+v)", got, rep)
	}
	for _, c := range e.agents.cmds("removevolumes") {
		r := c.msg.GetRemoveVolumes()
		if r.GetOrgId() != e.org || r.GetServiceId() != "svc_moved" || r.GetEnvironmentId() != "" {
			t.Fatalf("removal scope %+v", r)
		}
	}
}

// A node that is offline when the service is deleted keeps a durable removal and gets it when
// it reconnects, even though no row ever named it.
func TestDeleteServiceOfflineNodeGetsRemovalOnHello(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	e.service("svc_off", withVolumes)
	e.wait(e.queue("svc_off", nil).ID, core.DeployLive)
	e.settle()
	e.agents.mu.Lock()
	e.agents.offline["node2"] = true
	e.agents.mu.Unlock()
	e.agents.reset()
	if _, err := e.o.DeleteService(ctx, e.org, "svc_off"); err != nil {
		t.Fatal(err)
	}
	e.settle()
	var onNode2 int
	for _, r := range e.removals() {
		if r.NodeID == "node2" && r.Kind == core.RemoveVolumesKind && r.ServiceID == "svc_off" {
			onNode2++
		}
	}
	if onNode2 != 1 {
		t.Fatalf("durable queue %+v", e.removals())
	}
	e.agents.mu.Lock()
	e.agents.offline["node2"] = false
	e.agents.mu.Unlock()
	e.agents.reset()
	e.hello("node2")
	if got := volumeRemovalNodes(e, "svc_off"); !slices.Equal(got, []string{"node2"}) {
		t.Fatalf("removals after hello: %v", got)
	}
	if len(e.removals()) != 0 {
		t.Fatalf("queue left: %+v", e.removals())
	}
}

// The run-as user goes to the agent in RunContainer.user; an agent that does not echo it back
// (an older one) gets a timeline note and the deployment still goes live.
func TestRunAsUserReachesTheAgent(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_u", func(s *core.Service) { s.User = "1000:1000" })
	d := e.queue("svc_u", nil)
	e.wait(d.ID, core.DeployLive)
	runs := e.agents.cmds("run")
	if len(runs) == 0 || runs[0].msg.GetRun().GetUser() != "1000:1000" {
		t.Fatalf("run requests %v", e.agents.kinds())
	}
}

// An agent that cannot apply the run-as user is never given the service: it would run as the
// image's user, often root. The deployment fails with the refusal's explanation.
func TestRunAsUserRefusedByOldAgent(t *testing.T) {
	e := newTestEnv(t, 1)
	e.agents.mu.Lock()
	e.agents.oldUserAgent = true
	e.agents.mu.Unlock()
	e.service("svc_u", func(s *core.Service) { s.User = "1000:1000" })
	d := e.queue("svc_u", nil)
	got := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(got.Error+e.events(d.ID), "service config refused") || !strings.Contains(got.Error+e.events(d.ID), "upgrade") {
		t.Fatalf("error %q\n%s", got.Error, e.events(d.ID))
	}
	for _, c := range e.agents.cmds("run") {
		if c.msg.GetRun().GetUser() != "" && e.agents.runUser("x") != "" {
			t.Fatal("started on an old agent")
		}
	}
	// A service without a user still runs there.
	e.service("svc_plain", nil)
	e.wait(e.queue("svc_plain", nil).ID, core.DeployLive)
}

// Image VOLUME paths without a named volume behind them show up once on the timeline, as paths
// only.
func TestImageVolumesEvent(t *testing.T) {
	e := newTestEnv(t, 1)
	e.agents.mu.Lock()
	e.agents.imageVolumes = []string{"/usr/src/app/media", "/usr/src/app/data"}
	e.agents.mu.Unlock()
	e.service("svc_iv", func(s *core.Service) { s.Replicas = 2 })
	d := e.queue("svc_iv", nil)
	e.wait(d.ID, core.DeployLive)
	ev := e.events(d.ID)
	if n := strings.Count(ev, "The image declares VOLUME"); n != 1 {
		t.Fatalf("%d notes\n%s", n, ev)
	}
	if !strings.Contains(ev, "/usr/src/app/data, /usr/src/app/media") || !strings.Contains(ev, "lost when the instance is replaced") {
		t.Fatalf("note text\n%s", ev)
	}
}

// A registered node that never ran the service must not hold the delete: its removal is queued
// durably and flushed in the background, and it is not counted in the report.
func TestDeleteServiceDoesNotWaitOnNodesThatNeverRanIt(t *testing.T) {
	e := newTestEnv(t, 3)
	ctx := context.Background()
	e.service("svc_slow", withVolumes)
	d := e.queue("svc_slow", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	ran := map[string]bool{}
	for _, i := range e.instances(d.ID) {
		ran[i.NodeID] = true
	}
	var slow string
	for _, n := range []string{"node1", "node2", "node3"} {
		if !ran[n] {
			slow = n
			break
		}
	}
	release := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if node == slow && m.GetRemoveVolumes() != nil {
			<-release
		}
		return nil, nil, false
	})
	e.agents.reset()
	done := make(chan error, 1)
	go func() { _, err := e.o.DeleteService(ctx, e.org, "svc_slow"); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("DeleteService waited on a node that never ran the service")
	}
	close(release)
	e.settle()
	if got := volumeRemovalNodes(e, "svc_slow"); len(got) != 3 {
		t.Fatalf("volume removals on %v", got)
	}
}
