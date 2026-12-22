package deploy

import (
	"context"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

func (e *tenv) disconnect(node string, lastSeen time.Time) {
	e.t.Helper()
	e.agents.mu.Lock()
	e.agents.offline[node] = true
	e.agents.mu.Unlock()
	if err := e.st.System().SetNodeStatus(context.Background(), node, core.NodeOffline, lastSeen); err != nil {
		e.t.Fatal(err)
	}
}

func (e *tenv) reconnect(node string) {
	e.t.Helper()
	e.agents.mu.Lock()
	delete(e.agents.offline, node)
	e.agents.mu.Unlock()
	if err := e.st.System().SetNodeStatus(context.Background(), node, core.NodeOnline, e.o.cfg.Now()); err != nil {
		e.t.Fatal(err)
	}
	n, err := e.st.System().Node(context.Background(), node)
	if err != nil {
		e.t.Fatal(err)
	}
	e.o.OnHello(context.Background(), *n, &agentpb.Hello{NodeId: node})
}

// The agents reconnect one by one after a panel restart, and the first of them starts the queue.
func TestDeploymentWaitsForTheNodeOfItsData(t *testing.T) {
	for _, tt := range []struct {
		name    string
		service func(e *tenv) *core.Service
	}{
		{"a volume", func(e *tenv) *core.Service { return e.service("svc_data", statefulVol) }},
		{"a database", func(e *tenv) *core.Service { return pgCluster(e, "svc_data", 1) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t, 2)
			s := tt.service(e)
			d := e.queue(s.ID, nil)
			e.wait(d.ID, core.DeployLive)
			e.settle()
			home := e.instances(d.ID)[0].NodeID
			if databases.Replicated(s) {
				home = e.members(s.ID)[0].NodeID
			}

			e.disconnect(home, e.o.cfg.Now())
			d = e.queue(s.ID, nil)
			deadline := time.Now().Add(5 * time.Second)
			for !strings.Contains(e.events(d.ID), "Waiting for node "+home) {
				if time.Now().After(deadline) {
					t.Fatalf("it does not wait for the node:\n%s", e.events(d.ID))
				}
				time.Sleep(2 * time.Millisecond)
			}
			// Others do not wait with it, even with every slot taken.
			e.service("svc_web", nil)
			e.wait(e.queue("svc_web", nil).ID, core.DeployLive)
			if st := e.dep(d.ID).Status; st != core.DeployStarting {
				t.Fatalf("the waiting deployment is %s", st)
			}
			e.reconnect(home)
			e.wait(d.ID, core.DeployLive)

			// A node that is not coming back is no reason to wait.
			e.settle()
			e.disconnect(home, e.o.cfg.Now().Add(-time.Hour))
			d = e.queue(s.ID, nil)
			e.wait(d.ID, core.DeployFailed)
			if ev := e.events(d.ID); strings.Contains(ev, "Waiting for node "+home) {
				t.Fatalf("it waited for a node that is gone:\n%s", ev)
			}
		})
	}
}

// The case it is for: the panel stops while a deployment has already stopped the only copy of a
// service with a volume, and afterwards another node's agent is the first one back.
func TestInterruptedRecreateWaitsForItsNodeAfterRestart(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_rt", statefulVol)
	d := e.queue("svc_rt", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	home := e.instances(d.ID)[0].NodeID
	other := map[string]string{"node1": "node2", "node2": "node1"}[home]

	starting := make(chan struct{})
	var once sync.Once
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() == nil {
			return nil, nil, false
		}
		once.Do(func() { close(starting) })
		<-e.o.runCtx.Done()
		return nil, e.o.runCtx.Err(), true
	})
	d = e.queue("svc_rt", nil)
	select {
	case <-starting:
	case <-time.After(5 * time.Second):
		t.Fatal("the deployment did not start its container")
	}
	e.stop()
	e.agents.setHook(nil)
	rs := e.retriesOf(d.ID)
	if len(rs) != 1 {
		t.Fatalf("retries = %+v", rs)
	}
	now := e.o.cfg.Now()
	e.disconnect(home, now)
	e.disconnect(other, now)
	e.start()
	e.reconnect(other)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(e.events(rs[0].ID), "Waiting for node "+home) {
		if st := e.dep(rs[0].ID); st.Status.Terminal() || time.Now().After(deadline) {
			t.Fatalf("the retry does not wait for the node: %s %s", st.Status, st.Error)
		}
		time.Sleep(2 * time.Millisecond)
	}
	e.reconnect(home)
	e.wait(rs[0].ID, core.DeployLive)
}

// A deployment of a replicated database goes on without a member that is away. The retry of an
// interrupted one needs every member and proxy: the switchover may have stopped half way.
func TestRestartRetryNeedsEveryMemberAndProxy(t *testing.T) {
	e := newTestEnv(t, 3)
	ctx := context.Background()
	s := pgCluster(e, "svc_pg", 2)
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	want := map[string]bool{"node3": true}
	for _, m := range e.members("svc_pg") {
		want[m.NodeID] = true
	}
	if err := e.st.Org(e.org).CreateInstance(ctx, &core.Instance{ID: "ins_px3", ServiceID: s.ID, EnvironmentID: e.env, NodeID: "node3", ContainerID: "c", State: core.InstanceHealthy, Member: databases.ProxyMember}); err != nil {
		t.Fatal(err)
	}
	for trigger, nodes := range map[string]map[string]bool{core.TriggerRestartRetry: want, "manual": {}} {
		r := &run{o: e.o, os: e.st.Org(e.org), svc: s, env: &core.Environment{ID: e.env, Kind: core.EnvProduction}, dep: &core.Deployment{Trigger: trigger}}
		bound, err := r.boundNodes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, b := range bound {
			got[b[0]] = true
		}
		if !maps.Equal(got, nodes) {
			t.Errorf("%s waits for %v, want %v", trigger, got, nodes)
		}
	}
}

// Right after its Hello a node is connected, but not in the mesh yet.
func TestDeploymentWaitsForAJustConnectedNode(t *testing.T) {
	e := newTestEnv(t, 2)
	ctx := context.Background()
	e.agents.mu.Lock()
	e.agents.offline["node1"] = true // the scheduler does not take it
	e.agents.mu.Unlock()
	if got, err := e.o.comingBack(ctx, []string{"node1"}); err != nil || got != "" {
		t.Fatalf("waiting for a node nobody heard from: %q %v", got, err)
	}
	n, _ := e.st.System().Node(ctx, "node1")
	e.o.OnHello(ctx, *n, &agentpb.Hello{NodeId: "node1"})
	if got, err := e.o.comingBack(ctx, []string{"node1"}); err != nil || got == "" {
		t.Fatalf("a node that just said hello: %q %v", got, err)
	}
	if got, err := e.o.comingBack(ctx, []string{"node1", "node2"}); err != nil || got != "" {
		t.Fatalf("waiting although another node will do: %q %v", got, err)
	}
}

// A local-image Git service with volumes must build on its volume node; after a panel restart
// when another node reconnects first, the build must wait for the volume node to reconnect
// instead of failing immediately.
func TestLocalVolumePinnedGitBuildWaitsForReconnectingNode(t *testing.T) {
	e := newTestEnv(t, 2, func(c *Config) { c.Concurrency = 1 })
	s := e.service("svc_gitvol", func(s *core.Service) {
		statefulVol(s)
		s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://example.org/app.git", Branch: "main"}
	})
	d1 := e.queue(s.ID, nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	home := e.instances(d1.ID)[0].NodeID

	// Disconnect home within offline grace: the next Git build waits for it without holding a slot.
	e.disconnect(home, e.o.cfg.Now())
	e.agents.reset()
	d2 := e.queue(s.ID, nil)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(e.events(d2.ID), "Waiting for node "+home) {
		if st := e.dep(d2.ID); st.Status.Terminal() || time.Now().After(deadline) {
			t.Fatalf("local volume-pinned Git build did not wait for %s: status=%s err=%s\n%s", home, st.Status, st.Error, e.events(d2.ID))
		}
		time.Sleep(2 * time.Millisecond)
	}
	// Another service can still deploy while the volume-pinned build is parked.
	e.service("svc_web", nil)
	e.wait(e.queue("svc_web", nil).ID, core.DeployLive)

	e.reconnect(home)
	e.wait(d2.ID, core.DeployLive)
	builds := e.agents.cmds("build")
	if len(builds) != 1 || builds[0].node != home {
		t.Fatalf("expected 1 build on %s, got %+v", home, builds)
	}

	// Past offline grace: fails immediately without waiting.
	e.settle()
	e.disconnect(home, e.o.cfg.Now().Add(-time.Hour))
	d3 := e.queue(s.ID, nil)
	e.wait(d3.ID, core.DeployFailed)
	if ev := e.events(d3.ID); strings.Contains(ev, "Waiting for node "+home) {
		t.Fatalf("waited for a node past offline grace:\n%s", ev)
	}
}
