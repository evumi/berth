package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// Deployment regions through real deployments (ARCHITECTURE §10 "Deployment regions"). The
// scheduler's own rules are covered in scheduler/regions_test.go.

// newRegionEnv starts a test environment with one node per label (node1 has labels[0], ...).
func newRegionEnv(t *testing.T, labels ...string) *tenv {
	t.Helper()
	e := newTestEnv(t, len(labels))
	for i, r := range labels {
		e.setRegion(fmt.Sprintf("node%d", i+1), r)
	}
	return e
}

func (e *tenv) setRegion(id, region string) {
	e.t.Helper()
	if err := e.st.System().SetNodeRegion(context.Background(), id, region); err != nil {
		e.t.Fatal(err)
	}
}

func (e *tenv) setDeploymentRegions(svcID string, regions ...string) {
	e.t.Helper()
	os := e.st.Org(e.org)
	svc, err := os.Service(context.Background(), svcID)
	if err != nil {
		e.t.Fatal(err)
	}
	svc.DeploymentRegions = regions
	if err := os.UpdateService(context.Background(), svc); err != nil {
		e.t.Fatal(err)
	}
}

func (e *tenv) cordon(id string) {
	e.t.Helper()
	if err := e.st.System().SetNodeScheduling(context.Background(), id, store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		e.t.Fatal(err)
	}
}

// nodeCounts counts the instances of a deployment per node.
func (e *tenv) nodeCounts(depID string) map[string]int {
	out := map[string]int{}
	for _, i := range e.instances(depID) {
		out[i.NodeID]++
	}
	return out
}

// runNodes are the nodes that got a container start since the last reset.
func (e *tenv) runNodes() []string {
	var out []string
	for _, c := range e.agents.cmds("run") {
		out = append(out, c.node)
	}
	sort.Strings(out)
	return out
}

// awaitMove waits for a deployment of the service other than the known ones.
func (e *tenv) awaitMove(svcID string, known ...string) *core.Deployment {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ds, _ := e.st.Org(e.org).Deployments(context.Background(), svcID, e.env, 20)
		for i := range ds {
			if !slices.Contains(known, ds[i].ID) {
				return &ds[i]
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.t.Fatal("no move deployment was queued")
	return nil
}

// startReserving restarts the orchestrator with a CPU-reserving scheduler (start() uses a plain
// one). Every node gets cpu capacity.
func (e *tenv) startReserving(cpu map[string]int) {
	e.t.Helper()
	e.stop()
	for id, c := range cpu {
		shrinkNode(e.t, e, id, func(n *core.Node) { n.CPUMilli = c })
	}
	sched := scheduler.New(e.st.System(), e.agents)
	sched.SetReservationStore(e.st)
	router := routing.NewRefresher(e.st, e.agents, sched, e.secrets, routing.Options{}, nil)
	cfg := Config{
		RuntimeHealthInterval: -1, DataDir: e.dir, PollInterval: 20 * time.Millisecond, CancelPoll: 10 * time.Millisecond, RouteRetry: 10 * time.Millisecond,
		Sleep: func(ctx context.Context, d time.Duration) error { return ctx.Err() },
	}
	o, err := New(cfg, Deps{Store: e.st, Agents: e.agents, Placer: sched, Router: router, Secrets: e.secrets, Hooks: e.hooks, GitTokens: StaticGitToken("ghp_tokenvalue123"), Registry: e.reg})
	if err != nil {
		e.t.Fatal(err)
	}
	o.SetExternalTLSDependencies(filesCapability(true), func(core.Node) string { return "198.51.100.1" }, "", nil)
	ctx, cancel := context.WithCancel(context.Background())
	e.o, e.cancel, e.done = o, cancel, make(chan struct{})
	go func() { _ = o.Run(ctx); close(e.done) }()
	<-o.Loaded()
}

// Auto ([]) places exactly as without regions: labels change nothing.
func TestRegionsAutoUnchanged(t *testing.T) {
	place := func(labels ...string) map[string]int {
		e := newRegionEnv(t, labels...)
		e.service("svc_api", func(s *core.Service) { s.Replicas = 5; s.Strategy = core.StrategyRolling })
		d := e.queue("svc_api", nil)
		e.wait(d.ID, core.DeployLive)
		return e.nodeCounts(d.ID)
	}
	plain := place("", "", "")
	labelled := place("hk", "hk", "sg")
	if fmt.Sprint(plain) != fmt.Sprint(labelled) {
		t.Fatalf("Auto placement changed with region labels: %v vs %v", labelled, plain)
	}
}

func TestRegionsFilterMultiRegion(t *testing.T) {
	e := newRegionEnv(t, "hk", "sg", "us-west")
	e.service("svc_api", func(s *core.Service) { s.Replicas = 4; s.DeploymentRegions = []string{"sg", "us-west"} })
	d := e.queue("svc_api", nil)
	e.wait(d.ID, core.DeployLive)
	if got := e.nodeCounts(d.ID); got["node1"] != 0 || got["node2"] != 2 || got["node3"] != 2 {
		t.Fatalf("placement %v: hk must get nothing, sg and us-west two each", got)
	}
}

// One-replica rolling batches still spread over regions first: the second batch counts the
// first one (scheduler.WithExisting).
func TestRegionsRollingBatchOneSpreadsAcrossRegions(t *testing.T) {
	for _, strategy := range []core.Strategy{core.StrategyRolling, core.StrategyBlueGreen} {
		t.Run(string(strategy), func(t *testing.T) {
			e := newRegionEnv(t, "us", "us", "hk")
			e.service("svc_api", func(s *core.Service) {
				s.Replicas, s.Strategy = 2, strategy
				s.DeploymentRegions = []string{"us", "hk"}
			})
			d := e.queue("svc_api", nil)
			e.wait(d.ID, core.DeployLive)
			got := e.nodeCounts(d.ID)
			if got["node3"] != 1 || got["node1"]+got["node2"] != 1 {
				t.Fatalf("placement %v: want one copy in us and one in hk", got)
			}
			// A redeploy keeps the distribution (old copies are replaced, not counted).
			e.settle()
			d2 := e.queue("svc_api", nil)
			e.wait(d2.ID, core.DeployLive)
			if got := e.nodeCounts(d2.ID); got["node3"] != 1 || got["node1"]+got["node2"] != 1 {
				t.Fatalf("redeploy placement %v", got)
			}
		})
	}
}

func TestRegionsIntraRegionNodeSpreading(t *testing.T) {
	e := newRegionEnv(t, "us", "us", "hk")
	e.service("svc_api", func(s *core.Service) {
		s.Replicas, s.Strategy = 4, core.StrategyRolling
		s.DeploymentRegions = []string{"us"}
	})
	d := e.queue("svc_api", nil)
	e.wait(d.ID, core.DeployLive)
	if got := e.nodeCounts(d.ID); got["node1"] != 2 || got["node2"] != 2 || got["node3"] != 0 {
		t.Fatalf("placement %v: want 2+2 on the us nodes", got)
	}
}

// Not enough CPU in the regions fails the deployment with the reason; nothing starts, even
// though the out-of-region node has room.
func TestRegionsInsufficientCapacityFailsAndStartsNothing(t *testing.T) {
	e := newRegionEnv(t, "us", "hk")
	e.startReserving(map[string]int{"node1": 1000, "node2": 16000})
	e.service("svc_api", func(s *core.Service) {
		s.Replicas = 2
		s.Resources.CPURequestMilli = 800
		s.DeploymentRegions = []string{"us"}
	})
	d := e.queue("svc_api", nil)
	f := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "no capacity in the deployment regions") || !strings.Contains(f.Error, "deployment regions us") {
		t.Fatalf("error = %q", f.Error)
	}
	if got := e.runNodes(); len(got) != 0 {
		t.Fatalf("containers started on %v", got)
	}
}

// Two deployments at once share the CPU ledger: each takes a different in-region node, none
// spills over to the roomy node outside, and a third one fails.
func TestRegionsConcurrentCPUReservations(t *testing.T) {
	e := newRegionEnv(t, "us", "us", "hk")
	e.startReserving(map[string]int{"node1": 1000, "node2": 1000, "node3": 16000})
	for _, id := range []string{"svc_a", "svc_b", "svc_c"} {
		e.service(id, func(s *core.Service) {
			s.Resources.CPURequestMilli = 800
			s.DeploymentRegions = []string{"us"}
		})
	}
	// Both runs hold their CPU reservation at the same time: each waits in its image pull
	// (after placement, before its starting row exists) until the other one pulls too.
	var mu sync.Mutex
	pulls := 0
	both := make(chan struct{})
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetPull() == nil {
			return nil, nil, false
		}
		mu.Lock()
		pulls++
		if pulls == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-both:
		case <-time.After(3 * time.Second):
		}
		return nil, nil, false
	})
	deps := []*core.Deployment{e.queue("svc_a", nil), e.queue("svc_b", nil)}
	used := map[string]bool{}
	for _, d := range deps {
		e.wait(d.ID, core.DeployLive)
		for n := range e.nodeCounts(d.ID) {
			if n == "node3" || used[n] {
				t.Fatalf("instance on %s (used %v)", n, used)
			}
			used[n] = true
		}
	}
	select {
	case <-both:
	default:
		t.Fatal("the two deployments did not hold their reservations concurrently")
	}
	d := e.queue("svc_c", nil)
	if f := e.wait(d.ID, core.DeployFailed); !strings.Contains(f.Error, "no capacity in the deployment regions") {
		t.Fatalf("error = %q", f.Error)
	}
}

// Only out-of-region workers are schedulable: the deployment fails, nothing runs outside.
func TestRegionsStrictNoWorkerInRegion(t *testing.T) {
	e := newRegionEnv(t, "us", "hk")
	e.cordon("node1")
	e.service("svc_api", func(s *core.Service) { s.DeploymentRegions = []string{"us"} })
	d := e.queue("svc_api", nil)
	f := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "no schedulable worker in the deployment regions (us)") {
		t.Fatalf("error = %q", f.Error)
	}
	if got := e.runNodes(); len(got) != 0 {
		t.Fatalf("containers started on %v", got)
	}
}

// homeAndOther deploys svc once (Auto) and labels its node hk and the other one us-west.
func homeAndOther(t *testing.T, e *tenv, svcID string) (d *core.Deployment, home, other string) {
	t.Helper()
	d = e.queue(svcID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	home = e.instances(d.ID)[0].NodeID
	other = "node1"
	if home == other {
		other = "node2"
	}
	e.setRegion(home, "hk")
	e.setRegion(other, "us-west")
	e.agents.reset()
	return d, home, other
}

func TestRegionsVolumeOutsideRequiresDataMigration(t *testing.T) {
	e := newTestEnv(t, 2)
	s := e.service("svc_data", statefulVol)
	d1, home, _ := homeAndOther(t, e, s.ID)
	e.setDeploymentRegions(s.ID, "us-west")
	d2 := e.queue(s.ID, nil)
	f := e.wait(d2.ID, core.DeployFailed)
	for _, want := range []string{"data migration required", "node " + home, "(region hk)", "deployment regions us-west"} {
		if !strings.Contains(strings.ToLower(f.Error), strings.ToLower(want)) {
			t.Fatalf("error %q lacks %q", f.Error, want)
		}
	}
	if len(e.agents.cmds("run")) != 0 || len(e.agents.cmds("stop")) != 0 {
		t.Fatalf("commands %v: the old copy must stay and nothing start", e.agents.kinds())
	}
	if got := e.routed(s.ID); got[d1.ID] != 1 {
		t.Fatalf("routed = %v", got)
	}
	if pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env); pin != home {
		t.Fatalf("pin %q, want %q kept", pin, home)
	}
}

// A database's external access port pins it; outside the regions it fails clearly.
func TestRegionsExternalAccessPinOutside(t *testing.T) {
	e := newTestEnv(t, 2)
	r := &run{o: e.o, os: e.st.Org(e.org), svc: &core.Service{ID: "svc_db"}, env: &core.Environment{ID: e.env}, dep: &core.Deployment{ID: "d"},
		ext: &store.ExternalAccess{NodeID: "node2", Enabled: true}}
	e.setRegion("node1", "us-west")
	e.setRegion("node2", "hk")
	ctx := scheduler.WithRegions(context.Background(), []string{"us-west"})
	_, err := r.placeWithReplacement(ctx, 1, false)
	if !errors.Is(err, scheduler.ErrOutsideRegions) || !strings.Contains(err.Error(), "external access keeps this database on node node2 (region hk)") {
		t.Fatalf("err = %v", err)
	}
	// Auto: the pin applies as before.
	nodes, err := r.placeWithReplacement(context.Background(), 1, false)
	if err != nil || nodes[0].ID != "node2" {
		t.Fatalf("auto: %v %v", nodes, err)
	}
}

// A local image (no registry) exists only on its build node: a rollback to it from outside the
// regions fails with the fix, and a new build runs on an in-region worker.
func TestRegionsImageOnlyOnNodeOutside(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_app", gitService(0))
	d1, home, other := homeAndOther(t, e, "svc_app")
	e.setDeploymentRegions("svc_app", "us-west")
	rb := e.queue("svc_app", func(d *core.Deployment) { d.RollbackOf = d1.ID; d.Trigger = "rollback" })
	f := e.wait(rb.ID, core.DeployFailed)
	for _, want := range []string{"image exists only on node(s) " + home + " (region hk)", "deployment regions us-west", "configure a registry"} {
		if !strings.Contains(strings.ToLower(f.Error), strings.ToLower(want)) {
			t.Fatalf("error %q lacks %q", f.Error, want)
		}
	}
	if len(e.agents.cmds("run")) != 0 {
		t.Fatal("rollback started a container")
	}
	d3 := e.queue("svc_app", nil)
	e.wait(d3.ID, core.DeployLive)
	for _, b := range e.agents.cmds("build") {
		if b.node != other {
			t.Fatalf("built on %s, want the us-west worker %s", b.node, other)
		}
	}
	if got := e.nodeCounts(d3.ID); got[other] != 1 || len(got) != 1 {
		t.Fatalf("placement %v", got)
	}
}

// Without a registry the image stays on its build node, so a build needs an in-region worker.
func TestRegionsBuildWithoutRegistryNeedsInRegionWorker(t *testing.T) {
	e := newRegionEnv(t, "us", "hk")
	e.cordon("node1")
	e.service("svc_app", func(s *core.Service) { gitService(0)(s); s.DeploymentRegions = []string{"us"} })
	d := e.queue("svc_app", nil)
	f := e.wait(d.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "No node is available to build on") || !strings.Contains(f.Error, "deployment regions (us)") || !strings.Contains(f.Error, "without a registry") {
		t.Fatalf("error = %q", f.Error)
	}
	if len(e.agents.cmds("build")) != 0 {
		t.Fatal("built outside the regions")
	}
}

// With a registry the build may run anywhere; only the instances are constrained.
func TestRegionsRegistryBuildRunsAnywhereInstancesInRegion(t *testing.T) {
	e := newRegionEnv(t, "us", "hk")
	e.stop()
	e.reg = &fakeRegistry{ready: true}
	e.start()
	e.cordon("node2") // the hk node cannot run instances but builds are not region-bound
	e.service("svc_app", func(s *core.Service) { gitService(0)(s); s.Replicas = 2; s.DeploymentRegions = []string{"us"} })
	d := e.queue("svc_app", nil)
	e.wait(d.ID, core.DeployLive)
	if got := e.nodeCounts(d.ID); got["node1"] != 2 {
		t.Fatalf("placement %v", got)
	}
}

// A built service with volumes builds on its volume node: outside the regions it fails before
// anything is built.
func TestRegionsVolumeBuildNodeOutsideFailsBeforeBuild(t *testing.T) {
	e := newTestEnv(t, 2)
	e.service("svc_app", func(s *core.Service) {
		gitService(0)(s)
		s.Volumes = []core.Volume{{Name: "uploads", MountPath: "/uploads"}}
	})
	d1, home, _ := homeAndOther(t, e, "svc_app")
	e.setDeploymentRegions("svc_app", "us-west")
	d2 := e.queue("svc_app", nil)
	f := e.wait(d2.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "Data migration required") || !strings.Contains(f.Error, home+" (region hk)") {
		t.Fatalf("error = %q", f.Error)
	}
	if len(e.agents.cmds("build")) != 0 || len(e.agents.cmds("run")) != 0 {
		t.Fatalf("commands %v", e.agents.kinds())
	}
	if got := e.routed("svc_app"); got[d1.ID] != 1 {
		t.Fatalf("routed = %v", got)
	}
}

// A rollback loads the current service: today's regions apply to the old image.
func TestRegionsRollbackRespectsRegions(t *testing.T) {
	e := newRegionEnv(t, "hk", "us")
	e.service("svc_api", func(s *core.Service) { s.DeploymentRegions = []string{"us"} })
	d1 := e.queue("svc_api", nil)
	e.wait(d1.ID, core.DeployLive)
	if got := e.nodeCounts(d1.ID); got["node2"] != 1 {
		t.Fatalf("first placement %v", got)
	}
	e.settle()
	e.setDeploymentRegions("svc_api", "hk")
	rb := e.queue("svc_api", func(d *core.Deployment) { d.RollbackOf = d1.ID; d.Trigger = "rollback" })
	e.wait(rb.ID, core.DeployLive)
	if got := e.nodeCounts(rb.ID); got["node1"] != 1 || len(got) != 1 {
		t.Fatalf("rollback placement %v", got)
	}
}

func TestRegionsFailoverReplacesInRegion(t *testing.T) {
	e := newRegionEnv(t, "hk", "us", "us")
	e.service("svc_api", func(s *core.Service) { s.DeploymentRegions = []string{"us"} })
	d := e.queue("svc_api", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	src := e.instances(d.ID)[0].NodeID
	want := "node2"
	if src == want {
		want = "node3"
	}
	mustOffline(t, e, src, time.Now())
	_ = e.o.failoverNow(context.Background(), src)
	moved := e.awaitMove("svc_api", d.ID)
	e.wait(moved.ID, core.DeployLive)
	if got := e.nodeCounts(moved.ID); got[want] != 1 || len(got) != 1 {
		t.Fatalf("failover placement %v, want %s (us)", got, want)
	}
}

func TestRegionsFailoverWithoutInRegionWorkerFails(t *testing.T) {
	e := newRegionEnv(t, "hk", "us")
	e.service("svc_api", func(s *core.Service) { s.DeploymentRegions = []string{"us"} })
	d := e.queue("svc_api", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	mustOffline(t, e, "node2", time.Now())
	_ = e.o.failoverNow(context.Background(), "node2")
	moved := e.awaitMove("svc_api", d.ID)
	f := e.wait(moved.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "no schedulable worker in the deployment regions (us)") {
		t.Fatalf("error = %q", f.Error)
	}
	if got := e.runNodes(); len(got) != 0 {
		t.Fatalf("containers started on %v", got)
	}
}

func TestRegionsDrainMovesInRegion(t *testing.T) {
	e := newRegionEnv(t, "hk", "us", "us")
	e.service("svc_api", func(s *core.Service) { s.DeploymentRegions = []string{"us"} })
	d := e.queue("svc_api", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	src := e.instances(d.ID)[0].NodeID
	want := "node2"
	if src == want {
		want = "node3"
	}
	e.cordon(src)
	rep, err := e.o.DrainNode(context.Background(), src)
	if err != nil || len(rep.Moved) != 1 {
		t.Fatalf("drain %+v %v", rep, err)
	}
	moved := e.awaitMove("svc_api", d.ID)
	e.wait(moved.ID, core.DeployLive)
	if got := e.nodeCounts(moved.ID); got[want] != 1 || len(got) != 1 {
		t.Fatalf("drain placement %v, want %s", got, want)
	}
}

func TestRegionsTakeOfflineDestinationInRegion(t *testing.T) {
	e := newRegionEnv(t, "hk", "us", "us")
	s := e.service("svc_data", func(s *core.Service) { statefulVol(s); s.DeploymentRegions = []string{"us"} })
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	src := e.instances(d.ID)[0].NodeID
	want := "node2"
	if src == want {
		want = "node3"
	}
	var mu sync.Mutex
	var targets []string
	e.o.SetVolumeMover(volumeMoveFunc(func(ctx context.Context, from, to, name string) error {
		mu.Lock()
		targets = append(targets, to)
		mu.Unlock()
		return nil
	}))
	if err := e.o.TakeNodeOffline(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, src)
	if r.State != core.NodeOfflineDone || r.Items[0].Status != OfflineMoved {
		t.Fatalf("report %+v", r)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(targets) != 1 || targets[0] != want {
		t.Fatalf("volume copied to %v, want %s (us)", targets, want)
	}
	if pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env); pin != want {
		t.Fatalf("pin %q", pin)
	}
}

func TestRegionsTakeOfflineBlockedWithoutInRegionDestination(t *testing.T) {
	for _, stateful := range []bool{true, false} {
		t.Run(fmt.Sprintf("stateful=%v", stateful), func(t *testing.T) {
			e := newRegionEnv(t, "hk", "us")
			s := e.service("svc_data", func(s *core.Service) {
				if stateful {
					statefulVol(s)
				}
				s.DeploymentRegions = []string{"us"}
			})
			d := e.queue(s.ID, nil)
			e.wait(d.ID, core.DeployLive)
			e.settle()
			e.agents.reset()
			moves := 0
			e.o.SetVolumeMover(volumeMoveFunc(func(ctx context.Context, from, to, name string) error { moves++; return nil }))
			if err := e.o.TakeNodeOffline(context.Background(), "node2"); err != nil {
				t.Fatal(err)
			}
			r := waitOffline(t, e.o, "node2")
			if r.State != core.NodeOfflineFailed || r.Items[0].Status != OfflineFailed || !strings.Contains(r.Items[0].Reason, "deployment regions us") || !strings.Contains(r.Items[0].Reason, "stays on this node with its data") {
				t.Fatalf("report %+v", r)
			}
			if moves != 0 || len(e.agents.cmds("run")) != 0 || len(e.agents.cmds("stop")) != 0 {
				t.Fatalf("moves %d, commands %v", moves, e.agents.kinds())
			}
			if got := e.routed(s.ID); got[d.ID] != 1 {
				t.Fatalf("routed = %v: the source must keep serving", got)
			}
			if stateful {
				if pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env); pin != "node2" {
					t.Fatalf("pin %q", pin)
				}
			}
		})
	}
}

func TestRegionsPreviewRespectsRegions(t *testing.T) {
	e := newRegionEnv(t, "hk", "us")
	e.service("svc_api", func(s *core.Service) { s.Replicas = 2; s.DeploymentRegions = []string{"us"} })
	env := e.openPreview("env_pr")
	d := e.queueIn("svc_api", env)
	e.wait(d.ID, core.DeployLive)
	if got := e.nodeCounts(d.ID); got["node2"] != 2 {
		t.Fatalf("preview placement %v", got)
	}
}

// Placement reads the live node labels: after a relabel the next deployment moves in-region.
func TestRegionsNodeRelabelMovesOnNextDeploy(t *testing.T) {
	e := newRegionEnv(t, "us", "hk")
	e.service("svc_api", func(s *core.Service) { s.DeploymentRegions = []string{"us"} })
	d1 := e.queue("svc_api", nil)
	e.wait(d1.ID, core.DeployLive)
	if got := e.nodeCounts(d1.ID); got["node1"] != 1 {
		t.Fatalf("first placement %v", got)
	}
	e.settle()
	e.setRegion("node1", "hk")
	e.setRegion("node2", "us")
	d2 := e.queue("svc_api", nil)
	e.wait(d2.ID, core.DeployLive)
	if got := e.nodeCounts(d2.ID); got["node2"] != 1 || len(got) != 1 {
		t.Fatalf("placement after relabel %v", got)
	}
	e.settle()
	if got := e.routed("svc_api"); got[d1.ID] != 0 || got[d2.ID] != 1 {
		t.Fatalf("routed = %v", got)
	}
}

// migrate-backend recreates instances in place: one outside the regions needs a normal deploy.
func TestRegionsMigrateBackendOutsideSuggestsRedeploy(t *testing.T) {
	e := newTestEnv(t, 1)
	e.addNode("node2", "")
	e.service("svc_web", func(s *core.Service) { s.Replicas = 2 })
	d := e.queue("svc_web", nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	if got := e.nodeCounts(d.ID); len(got) != 2 {
		t.Fatalf("precondition: placement %v", got)
	}
	joinMesh(e)
	e.setRegion("node1", "us")
	e.setRegion("node2", "hk")
	e.setDeploymentRegions("svc_web", "us")
	e.agents.reset()
	m := e.migrate("svc_web")
	f := e.wait(m.ID, core.DeployFailed)
	if !strings.Contains(f.Error, "outside the deployment regions us") || !strings.Contains(f.Error, "deploy the service normally") {
		t.Fatalf("error = %q", f.Error)
	}
	if len(e.agents.cmds("run")) != 0 {
		t.Fatal("migration started a container")
	}
	if got := e.routed("svc_web"); got[d.ID] != 2 {
		t.Fatalf("routed = %v", got)
	}
}
