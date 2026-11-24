package deploy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

func statefulVol(s *core.Service) {
	s.Stateful = true
	s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
}

// recreate pulls the new image before it stops the old version, so the outage does not
// include the pull.
func TestRecreatePullsBeforeStop(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", statefulVol)
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	var oldAtPull core.InstanceState
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() != nil {
			oldAtPull = e.instances(d1.ID)[0].State
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_db", nil)
	e.wait(d2.ID, core.DeployLive)
	k := e.agents.kinds()
	pull, stop := slices.Index(k, "pull"), slices.Index(k, "stop")
	if pull < 0 || stop < 0 || pull > stop {
		t.Fatalf("pull must come before the stop: %v", k)
	}
	if oldAtPull != core.InstanceHealthy {
		t.Fatalf("old instance was %s during the pull, want healthy", oldAtPull)
	}
}

// A pull that fails leaves the old version running and routed, and the deployment says nothing
// about the previous version being stopped.
func TestRecreatePullFailureKeepsOldServing(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", statefulVol)
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() != nil {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "manifest unknown"}, nil, true
		}
		return nil, nil, false
	})
	f := e.wait(e.queue("svc_db", nil).ID, core.DeployFailed)
	if strings.Contains(f.Error, "already stopped") || !strings.Contains(f.Error, "manifest unknown") {
		t.Fatalf("error = %q", f.Error)
	}
	for _, k := range e.agents.kinds() {
		if k == "stop" || k == "remove" || k == "run" || k == "routes" {
			t.Fatalf("old version touched after a failed pull: %v", e.agents.kinds())
		}
	}
	if got := e.instances(d1.ID)[0]; got.State != core.InstanceHealthy || got.Weight != 100 {
		t.Fatalf("old instance %+v", got)
	}
	if e.dep(d1.ID).Status != core.DeployLive {
		t.Fatalf("old deployment %s", e.dep(d1.ID).Status)
	}
}

// The pull happens while the deployment can still be cancelled; a cancel then leaves the old
// version untouched.
func TestRecreateCancelDuringPull(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_db", statefulVol)
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	inPull := make(chan struct{}, 1)
	release := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() != nil {
			select {
			case inPull <- struct{}{}:
			default:
			}
			<-release
		}
		return nil, nil, false
	})
	d2 := e.queue("svc_db", nil)
	<-inPull
	if err := e.st.Org(e.org).UpdateDeploymentStatus(context.Background(), d2.ID, core.DeployStarting, core.DeployCancelled, "", time.Now()); err != nil {
		t.Fatalf("cancel during the pull: %v", err)
	}
	time.Sleep(50 * time.Millisecond) // let the watcher see it
	close(release)
	waitEvent(t, e, d2.ID, "Deployment cancelled")
	e.settle()
	for _, k := range e.agents.kinds() {
		if k == "stop" || k == "run" {
			t.Fatalf("cancelled recreate touched instances: %v", e.agents.kinds())
		}
	}
	if got := e.instances(d1.ID)[0]; got.State != core.InstanceHealthy || got.Weight != 100 {
		t.Fatalf("old instance %+v", got)
	}
}

func shrinkNode(t *testing.T, e *tenv, id string, mut func(*core.Node)) {
	t.Helper()
	n, err := e.st.System().Node(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	mut(n)
	if err := e.st.System().UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
}

// Volumes are node-local: a stateful service keeps running on the node that holds them even
// when the scheduler would prefer another node, and even when the old copy still uses the
// node's memory.
func TestStatefulStaysOnVolumeNode(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_db", statefulVol)
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	home := e.instances(d1.ID)[0].NodeID
	shrinkNode(t, e, home, func(n *core.Node) { n.MemoryMB = 100 }) // the new copy does not "fit"
	e.agents.reset()
	d2 := e.queue("svc_db", nil)
	e.wait(d2.ID, core.DeployLive)
	if got := e.instances(d2.ID)[0].NodeID; got != home {
		t.Fatalf("stateful service moved from %s to %s, away from its volume", home, got)
	}
	for _, s := range e.agents.cmds("pull") {
		if s.node != home {
			t.Fatalf("pulled on %s", s.node)
		}
	}
}

// With volume_overlap the service deploys blue-green (new copies start before the old ones
// stop), may run several replicas, and every copy runs on the node with the volumes.
func TestVolumeOverlapBlueGreenOnOneNode(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_up", func(s *core.Service) {
		s.Volumes = []core.Volume{{Name: "uploads", MountPath: "/uploads"}}
		s.VolumeOverlap, s.Replicas = true, 2
	})
	d1 := e.queue("svc_up", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	is := e.instances(d1.ID)
	if len(is) != 2 || is[0].NodeID != is[1].NodeID {
		t.Fatalf("first deploy spread copies sharing volumes: %+v", is)
	}
	home := is[0].NodeID
	e.agents.reset()
	d2 := e.queue("svc_up", nil)
	e.wait(d2.ID, core.DeployLive)
	e.settle()
	k := e.agents.kinds()
	firstStop := slices.Index(k, "stop")
	lastRun := -1
	for i, x := range k {
		if x == "run" {
			lastRun = i
		}
	}
	if firstStop < 0 || lastRun < 0 || firstStop < lastRun {
		t.Fatalf("not blue-green: %v", k)
	}
	for _, i := range e.instances(d2.ID) {
		if i.NodeID != home {
			t.Fatalf("copy on %s, volumes on %s", i.NodeID, home)
		}
	}
	if strings.Contains(e.events(d2.ID), "recreate") {
		t.Fatal(e.events(d2.ID))
	}
}

func TestFirstSharedVolumePlacementUsesAggregateCPUCapacity(t *testing.T) {
	e := newTestEnv(t, 2)
	e.stop()
	ctx := context.Background()
	shrinkNode(t, e, "node1", func(n *core.Node) { n.CPUMilli = 1000 })
	shrinkNode(t, e, "node2", func(n *core.Node) { n.CPUMilli, n.MemoryMB = 1000, 4000 })
	if err := e.st.Org("other").CreateInstance(ctx, &core.Instance{ID: "busy", NodeID: "node1", State: core.InstanceHealthy, Resources: &core.Resources{CPURequestMilli: 400}}); err != nil {
		t.Fatal(err)
	}
	sched := scheduler.New(e.st.System(), nil)
	sched.SetReservationStore(e.st)
	e.o.placer = sched
	svc := e.service("svc_up", func(s *core.Service) {
		s.Volumes = []core.Volume{{Name: "uploads", MountPath: "/uploads"}}
		s.VolumeOverlap, s.Replicas = true, 2
		s.Resources.CPURequestMilli = 400
	})
	r := &run{o: e.o, os: e.st.Org(e.org), svc: svc, dep: &core.Deployment{ID: "first", OrgID: e.org}, env: &core.Environment{ID: e.env}}
	defer r.releaseReservations()
	nodes, err := r.place(ctx, 2)
	if err != nil || len(nodes) != 2 || nodes[0].ID != "node2" || nodes[1].ID != "node2" {
		t.Fatalf("shared volumes must land together on the CPU-capable node: nodes=%v err=%v", nodes, err)
	}
	// Both starting rows consume their holds; no extra placement may overbook either node.
	for i, node := range nodes {
		if err := r.persistStarting(ctx, &core.Instance{ID: []string{"first", "second"}[i], DeploymentID: "first", NodeID: node.ID, State: core.InstanceStarting, Resources: &svc.Resources}); err != nil {
			t.Fatal(err)
		}
	}
	_, release, err := sched.ReservePlace(ctx, 1, core.Resources{CPURequestMilli: 100}, []string{"node2"}, nil, false)
	if err != nil {
		t.Fatalf("starting rows and pending holds were double-counted: %v", err)
	}
	release("", nil)
}

// When the volume node cannot run the service, the deployment fails instead of starting on
// empty volumes elsewhere, and the old version is untouched.
func TestVolumeNodeOfflineDoesNotMove(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_up", func(s *core.Service) {
		s.Volumes = []core.Volume{{Name: "uploads", MountPath: "/uploads"}}
		s.VolumeOverlap = true
	})
	d1 := e.queue("svc_up", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	home := e.instances(d1.ID)[0].NodeID
	shrinkNode(t, e, home, func(n *core.Node) { n.Status = core.NodeOffline })
	f := e.wait(e.queue("svc_up", nil).ID, core.DeployFailed)
	if !strings.Contains(f.Error, "volumes are on node "+home) {
		t.Fatalf("error = %q", f.Error)
	}
	if got := e.instances(d1.ID)[0]; got.State != core.InstanceHealthy {
		t.Fatalf("old instance %+v", got)
	}
}

// A removed node took its volumes with it: the pin is released, loudly.
func TestVolumeNodeRemovedReleasesPin(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_db", statefulVol)
	shrinkNode(t, e, "node1", func(n *core.Node) { n.MemoryMB = 100 }) // land on node2, not the ingress
	d1 := e.queue("svc_db", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()
	home := e.instances(d1.ID)[0].NodeID
	if home != "node2" {
		t.Fatalf("first deploy on %s", home)
	}
	if err := e.st.System().DeleteNode(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	d2 := e.queue("svc_db", nil)
	e.wait(d2.ID, core.DeployLive)
	if got := e.instances(d2.ID)[0].NodeID; got == home {
		t.Fatalf("placed on the removed node %s", got)
	}
	if !strings.Contains(e.events(d2.ID), "has been removed") {
		t.Fatal(e.events(d2.ID))
	}
}

// A managed object store must never silently replace lost data with an empty volume.
func TestStorageRemovedVolumeNodeFailsClosed(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_storage", func(s *core.Service) { statefulVol(s); s.Platform = core.PlatformStorage })
	shrinkNode(t, e, "node1", func(n *core.Node) { n.MemoryMB = 100 })
	first := e.queue("svc_storage", nil)
	e.wait(first.ID, core.DeployLive)
	e.settle()
	node := e.instances(first.ID)[0].NodeID
	if err := e.st.System().DeleteNode(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	second := e.queue("svc_storage", nil)
	e.wait(second.ID, core.DeployFailed)
	if pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), "svc_storage", e.env); pin != node {
		t.Fatalf("lost data pin: %q", pin)
	}
	// The failure event is written just after the status: wait for it rather than race it.
	for deadline := time.Now().Add(2 * time.Second); !strings.Contains(e.events(second.ID), "restore its data"); {
		if time.Now().After(deadline) {
			t.Fatal(e.events(second.ID))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Without a registry a built service with volumes is built on its volume node, also when that
// node is cordoned (drain keeps such services in place), and runs there.
func TestBuiltVolumeServiceBuildsOnCordonedVolumeNode(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d nodes", n), func(t *testing.T) {
			e := newTestEnv(t, n)
			e.service("svc_app", func(s *core.Service) {
				gitService(0)(s)
				s.Volumes = []core.Volume{{Name: "uploads", MountPath: "/uploads"}}
			})
			d1 := e.queue("svc_app", nil)
			e.wait(d1.ID, core.DeployLive)
			e.settle()
			home := e.instances(d1.ID)[0].NodeID
			if err := e.st.System().SetNodeScheduling(context.Background(), home, store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
				t.Fatal(err)
			}
			e.agents.reset()
			d2 := e.queue("svc_app", nil)
			e.wait(d2.ID, core.DeployLive)
			for _, b := range e.agents.cmds("build") {
				if b.node != home {
					t.Fatalf("built on %s, volumes on %s", b.node, home)
				}
			}
			if got := e.instances(d2.ID)[0].NodeID; got != home {
				t.Fatalf("instance on %s, volumes on %s", got, home)
			}
		})
	}
}
