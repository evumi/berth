package deploy

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// releaseGate is a Hooks.Release whose answer per deployment the test controls.
type releaseGate struct {
	mu sync.Mutex
	// msg is the hold message every consulted deployment gets ("" lets it through); set it
	// before queueing, the queue dispatches at once.
	msg   string
	calls map[string]int
	held  chan string
}

func newReleaseGate() *releaseGate {
	return &releaseGate{calls: map[string]int{}, held: make(chan string, 16)}
}

func (g *releaseGate) release(_ context.Context, _ store.OrgStore, d *core.Deployment, _ *core.Service, _ *core.Environment) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls[d.ID]++
	return g.msg, nil
}

func (g *releaseGate) set(hold string) {
	g.mu.Lock()
	g.msg = hold
	g.mu.Unlock()
}

func (g *releaseGate) count(id string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls[id]
}

func gatedEnv(t *testing.T) (*tenv, *releaseGate) {
	e := newTestEnv(t, 1)
	g := newReleaseGate()
	e.stop()
	e.hooks = Hooks{
		Release: g.release,
		Held: func(_ string, d core.Deployment, _ core.Service, _ core.Environment, msg string) {
			g.held <- d.ID + "|" + msg
		},
	}
	e.start()
	return e, g
}

func (e *tenv) awaitHeld(id string) *core.Deployment {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if d := e.dep(id); d.AwaitingApproval {
			return d
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatalf("deployment %s was never held; status %s", id, e.dep(id).Status)
	return nil
}

// idle gives the queue loop (poll interval 20 ms) time to dispatch whatever it would.
func idle(e *tenv) {
	for range 5 {
		e.o.Kick()
		time.Sleep(25 * time.Millisecond)
	}
}

func TestReleaseHoldKeepsTheDeploymentQueued(t *testing.T) {
	e, g := gatedEnv(t)
	e.service("svc_web", nil)
	g.set("Waiting for 2 approvals.")
	d := e.queue("svc_web", nil)
	held := e.awaitHeld(d.ID)
	if held.Status != core.DeployQueued {
		t.Fatalf("status %s, want queued", held.Status)
	}
	if ev := e.events(d.ID); !strings.Contains(ev, "Waiting for 2 approvals.") {
		t.Fatalf("timeline lacks the hold message:\n%s", ev)
	}
	select {
	case got := <-g.held:
		if got != d.ID+"|Waiting for 2 approvals." {
			t.Fatalf("Held = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Held was not called")
	}
	idle(e)
	if n := g.count(d.ID); n != 1 {
		t.Errorf("Release consulted %d times; a held deployment must not be dispatched again", n)
	}
	select {
	case got := <-g.held:
		t.Errorf("Held called again: %s", got)
	default:
	}
	if n := len(e.agents.cmds("pull")) + len(e.agents.cmds("build")) + len(e.agents.cmds("run")); n != 0 {
		t.Errorf("%d pull/build/run commands for a held deployment: %v", n, e.agents.kinds())
	}
	if d := e.dep(d.ID); d.Status != core.DeployQueued || !d.AwaitingApproval {
		t.Errorf("after idling: %+v", d)
	}
	// The service's slot is free: a later deployment of the same service runs.
	g.set("")
	d2 := e.queue("svc_web", nil)
	e.wait(d2.ID, core.DeployLive)
	e.settle()
	if len(e.healthyInstances("svc_web")) == 0 {
		t.Fatal("the newer deployment did not serve")
	}
}

func TestReleaseApprovedRunsToLive(t *testing.T) {
	e, g := gatedEnv(t)
	e.service("svc_web", nil)
	g.set("needs approval")
	d := e.queue("svc_web", nil)
	e.awaitHeld(d.ID)
	g.set("") // enough approvals now
	if err := e.st.Org(e.org).SetDeploymentAwaiting(context.Background(), d.ID, time.Time{}); err != nil {
		t.Fatal(err)
	}
	e.o.Kick()
	e.wait(d.ID, core.DeployLive)
	e.settle()
	if n := len(e.healthyInstances("svc_web")); n != 1 {
		t.Fatalf("%d instances after release", n)
	}
	if n := g.count(d.ID); n != 2 {
		t.Errorf("Release consulted %d times, want 2 (hold, then allow)", n)
	}
}

func TestReleaseErrorFailsWithItsMessage(t *testing.T) {
	e := newTestEnv(t, 1)
	e.stop()
	freeze := errors.New("production is frozen: Holiday freeze")
	e.hooks = Hooks{Release: func(context.Context, store.OrgStore, *core.Deployment, *core.Service, *core.Environment) (string, error) {
		return "", freeze
	}}
	e.start()
	e.service("svc_web", nil)
	d := e.queue("svc_web", nil)
	got := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(got.Error, "Holiday freeze") {
		t.Fatalf("error %q", got.Error)
	}
	if n := len(e.agents.cmds("pull")) + len(e.agents.cmds("build")) + len(e.agents.cmds("run")); n != 0 {
		t.Fatalf("a refused release started work: %v", e.agents.kinds())
	}
}

// A held release does not hold the service's slot. What a newer deployment does to it depends
// on what the newer one is: a re-run of the live version (failover, node move) leaves the
// release waiting, since it is still the newer version; a newer release that goes live
// cancels it, so approving it later can never put the older version back.
func TestReleaseHeldAndNewerDeployments(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
		want          core.DeployStatus
		held          bool
	}{
		{"a platform redeploy leaves it waiting", "config", core.DeployQueued, true},
		{"a newer release cancels it", "manual", core.DeployCancelled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, g := gatedEnv(t)
			e.service("svc_web", nil)
			g.set("needs approval")
			d1 := e.queue("svc_web", nil)
			e.awaitHeld(d1.ID)
			g.set("")
			d2 := e.queue("svc_web", func(d *core.Deployment) { d.Trigger = tc.trigger })
			e.wait(d2.ID, core.DeployLive)
			e.settle()
			if d := e.dep(d1.ID); d.Status != tc.want || d.AwaitingApproval != tc.held {
				t.Fatalf("held deployment is %s (awaiting %v), want %s (awaiting %v)", d.Status, d.AwaitingApproval, tc.want, tc.held)
			}
		})
	}
}
