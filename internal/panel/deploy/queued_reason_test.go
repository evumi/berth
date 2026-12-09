package deploy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// A deployment's own run is not "the deployment that is already running": more dispatch passes
// while it works leave nothing on its timeline, and its queued-reason entry does not outlive it.
func TestQueuedDeploymentIsNotToldItWaitsForItself(t *testing.T) {
	e := newTestEnv(t, 1)
	release := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() != nil {
			<-release
		}
		return nil, nil, false
	})
	e.service("svc_self", nil)
	d := e.queue("svc_self", nil)
	for i := 0; i < 20; i++ { // dispatch passes while the run is still in flight
		e.o.Kick()
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	if ev := e.events(d.ID); strings.Contains(ev, "already running") {
		t.Fatalf("a deployment waits for itself:\n%s", ev)
	}
	e.o.mu.Lock()
	n := len(e.o.queuedWhy)
	e.o.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d queued-reason entries left", n)
	}
}

// A runtime health probe holds the service's slot: the wait is worded as that, not as another
// deployment; and a queued deployment the user cancels leaves no entry behind.
func TestQueuedDeploymentBehindARecoveryClaim(t *testing.T) {
	e := newTestEnv(t, 1)
	_, _, inst := liveOne(t, e, "svc_rq", nil)
	_, release, _ := e.o.claimRecovery(context.Background(), inst)
	if release == nil {
		t.Fatal("no claim")
	}
	d := e.queue("svc_rq", nil)
	for i := 0; i < 200 && !strings.Contains(e.events(d.ID), "Waiting:"); i++ {
		e.o.Kick()
		time.Sleep(5 * time.Millisecond)
	}
	ev := e.events(d.ID)
	if !strings.Contains(ev, "health check or restart of this service is in progress") || strings.Contains(ev, "already running") {
		t.Fatalf("timeline:\n%s", ev)
	}
	if err := e.st.Org(e.org).UpdateDeploymentStatus(context.Background(), d.ID, core.DeployQueued, core.DeployCancelled, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	e.o.dispatch(context.Background())
	e.o.mu.Lock()
	_, left := e.o.queuedWhy[d.ID]
	e.o.mu.Unlock()
	if left {
		t.Fatal("a cancelled queued deployment kept its queued-reason entry")
	}
	release()
}
