package deploy

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
)

// recovery only queues the removal of an interrupted deployment's new containers; the
// queue is flushed on the node's next Hello. The panel's agent server and orchestrator start
// concurrently (cmd/berth-panel/main.go: srv.Serve and orch.Run in parallel), so an agent
// whose Hello is handled before recover() runs keeps the container of a crashed recreate
// running until it reconnects again. Its row is failed, so no sweep and no later recreate
// stops it; the next recreate starts a second copy on the same volume.
func TestRecoveryRemovesAtOnceAfterEarlyHello(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", statefulVol)
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	block := make(chan struct{})
	var inHealth atomic.Bool
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() != nil && inHealth.CompareAndSwap(false, true) {
			<-block // the panel dies while the new copy is health-checked (old already stopped)
			return nil, context.Canceled, true
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_db", nil)
	deadline := time.Now().Add(5 * time.Second)
	for !inHealth.Load() && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	newIns := e.instances(d2.ID)
	if len(newIns) != 1 || newIns[0].ContainerID == "" {
		t.Fatalf("new instance %+v", newIns)
	}
	newCtr := newIns[0].ContainerID
	e.agents.setHook(nil)

	// Restart: the agent reconnects (Hello) before the orchestrator's recover() runs.
	oldCancel, oldDone := e.cancel, e.done
	e.cancel = nil
	t.Cleanup(func() { close(block); oldCancel(); <-oldDone })
	sched := scheduler.New(e.st.System(), nil)
	router := routing.NewRefresher(e.st, e.agents, sched, e.secrets, routing.Options{}, nil)
	o2, err := New(Config{DataDir: e.dir, PollInterval: 20 * time.Millisecond, RouteRetry: 10 * time.Millisecond,
		Sleep: func(ctx context.Context, d time.Duration) error { return ctx.Err() }},
		Deps{Store: e.st, Agents: e.agents, Placer: sched, Router: router, Secrets: e.secrets})
	if err != nil {
		t.Fatal(err)
	}
	node, _ := e.st.System().Node(context.Background(), "node1")
	o2.OnHello(context.Background(), *node, &agentpb.Hello{NodeId: "node1", Containers: []*agentpb.RunningContainer{
		{InstanceId: newIns[0].ID, ContainerId: newCtr, State: "running", BackendAddr: newIns[0].BackendAddr},
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = o2.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	e.o = o2
	e.wait(d2.ID, core.DeployFailed)

	var both atomic.Bool
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil {
			e.agents.mu.Lock()
			both.Store(e.agents.running[newCtr])
			e.agents.mu.Unlock()
		}
		return nil, nil, false
	})
	d3 := e.queue("svc_db", nil)
	e.wait(d3.ID, core.DeployLive)
	if both.Load() {
		t.Fatalf("d3 started while the crashed recreate's container %s still runs on the volume; pending cleanup=%v, d2 instance=%+v",
			newCtr, o2.PendingCleanup("node1"), e.instances(d2.ID)[0])
	}
}
