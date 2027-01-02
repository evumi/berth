package deploy

import (
	"context"
	"slices"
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

// With no usable worker the timeline says whether none is online or the online ones are refused
// for lacking network isolation, and why; an unchanged reason adds nothing, a changed one does.
// The deployment stays queued throughout and starts once a worker is isolated.
func TestQueuedDeploymentSaysWhyNoWorkerTakesIt(t *testing.T) {
	const offline = "Waiting for a worker node to come online."
	refused := func(nodes string) string {
		return "Waiting: worker nodes are online but refused, because container network isolation is not enforced on them (" + nodes + "). The deployment starts once an isolated worker is online."
	}
	type state struct {
		offline     []string
		notIsolated map[string]string
	}
	allOffline := state{offline: []string{"node1", "node2"}}
	open := func(why1, why2 string) state {
		return state{notIsolated: map[string]string{"node1": why1, "node2": why2}}
	}
	tests := []struct {
		name   string
		states []state
		want   []string
	}{
		{"no worker online", []state{allOffline, allOffline}, []string{offline}},
		{"online but not isolated", []state{open("no range set", "iptables failed"), open("no range set", "iptables failed")},
			[]string{refused("worker-a: no range set; worker-b: iptables failed")}},
		{"no reason reported", []state{open("", "no range set")},
			[]string{refused("worker-a: isolation rules are not in force; worker-b: no range set")}},
		{"one offline, one not isolated", []state{{offline: []string{"node1"}, notIsolated: map[string]string{"node2": "no range set"}}},
			[]string{refused("worker-b: no range set")}},
		{"reason changes", []state{open("no range set", "no range set"), open("no range set", "iptables failed")},
			[]string{refused("worker-a: no range set; worker-b: no range set"), refused("worker-a: no range set; worker-b: iptables failed")}},
		{"comes online without isolation, then leaves", []state{allOffline, open("no range set", "no range set"), allOffline},
			[]string{offline, refused("worker-a: no range set; worker-b: no range set"), offline}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEnv(t, 2)
			e.stop() // the test makes the dispatch passes itself
			ctx := context.Background()
			sys := e.st.System()
			for id, name := range map[string]string{"node1": "worker-a", "node2": "worker-b"} {
				n, err := sys.Node(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				n.Name = name
				if err := sys.UpsertNode(ctx, n); err != nil {
					t.Fatal(err)
				}
			}
			set := func(s state) {
				for _, id := range []string{"node1", "node2"} {
					st := core.NodeOnline
					if slices.Contains(s.offline, id) {
						st = core.NodeOffline
					}
					if err := sys.SetNodeStatus(ctx, id, st, time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				e.agents.mu.Lock()
				e.agents.notIsolated = s.notIsolated
				e.agents.mu.Unlock()
			}
			e.service("svc_nw", nil)
			d := e.queue("svc_nw", nil)
			for _, s := range tt.states {
				set(s)
				for range 3 {
					e.o.dispatch(ctx)
				}
				if got := e.dep(d.ID).Status; got != core.DeployQueued {
					t.Fatalf("status = %s, want queued", got)
				}
			}
			evs, err := e.st.Org(e.org).DeployEvents(ctx, d.ID)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, ev := range evs {
				got = append(got, ev.Message)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("timeline:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
			set(state{})
			e.start()
			e.wait(d.ID, core.DeployLive)
		})
	}
}
