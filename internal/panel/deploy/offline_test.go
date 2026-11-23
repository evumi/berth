package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Offline migration fixtures retain an ingress after either worker moves.
func newOfflineEnv(t *testing.T) *tenv {
	e := newTestEnv(t, 2)
	n, err := e.st.System().Node(context.Background(), "node2")
	if err != nil {
		t.Fatal(err)
	}
	n.Ingress = true
	if err := e.st.System().UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestOfflineRejectsLastIngress(t *testing.T) {
	e := newTestEnv(t, 2)
	if err := e.o.TakeNodeOffline(context.Background(), "node1"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("last ingress: %v", err)
	}
	n, _ := e.st.System().Node(context.Background(), "node1")
	if n.Cordoned || n.OfflineState != core.NodeInService {
		t.Fatal("rejected operation changed node scheduling")
	}
}

type volumeMoveFunc func(context.Context, string, string, string) error

func (f volumeMoveFunc) MoveVolume(ctx context.Context, from, to, volume string) error {
	return f(ctx, from, to, volume)
}

func waitOffline(t *testing.T, o *Orchestrator, id string) OfflineReport {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		r, ok := o.NodeOfflineReport(id)
		if ok && r.State != core.NodeOfflineMoving {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("offline move did not complete (possible deployment hold deadlock)")
	return OfflineReport{}
}

func TestOfflineMovesEveryVolumeAfterWritersStop(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_data", func(s *core.Service) {
		statefulVol(s)
		s.Volumes = append(s.Volumes, core.Volume{Name: "cache", MountPath: "/cache"})
	})
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	var calls atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(ctx context.Context, from, to, name string) error {
		if from != source || from == to || !strings.HasPrefix(name, "berth-") {
			return errors.New("bad copy endpoints")
		}
		insts, _ := e.st.Org(e.org).ServiceInstances(ctx, s.ID, e.env)
		for _, i := range insts {
			if i.NodeID == from && i.State != core.InstanceStopped {
				return fmt.Errorf("copied live data: %s", i.State)
			}
		}
		calls.Add(1)
		return nil
	}))
	if err := e.o.TakeNodeOffline(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, source)
	if r.State != core.NodeOfflineDone || len(r.Items) != 1 || r.Items[0].Status != OfflineMoved || calls.Load() != 2 {
		t.Fatalf("report %+v copies %d", r, calls.Load())
	}
	pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env)
	if pin == source || pin == "" {
		t.Fatalf("pin %q", pin)
	}
}

func TestOfflineFailedStopNeverCopiesOrMarksStopped(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_data", statefulVol)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	var copies atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { copies.Add(1); return nil }))
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetStop() != nil {
			return nil, errors.New("disconnected"), true
		}
		return nil, nil, false
	})
	if err := e.o.TakeNodeOffline(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, source)
	if r.State != core.NodeOfflineFailed || copies.Load() != 0 {
		t.Fatalf("report %+v copies %d", r, copies.Load())
	}
	i := e.instances(d.ID)[0]
	if i.State != core.InstanceHealthy || i.Weight == 0 {
		t.Fatalf("failed stop lost source route %+v", i)
	}
}

func TestOfflineCopyFailureRestoresSource(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_data", statefulVol)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return errors.New("copy failed") }))
	if err := e.o.TakeNodeOffline(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, source)
	if r.State != core.NodeOfflineFailed {
		t.Fatalf("%+v", r)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		live, err := e.st.Org(e.org).LiveDeployment(context.Background(), s.ID, e.env)
		if err == nil && live.ID != d.ID {
			e.wait(live.ID, core.DeployLive)
			for _, i := range e.instances(live.ID) {
				if i.NodeID != source {
					t.Fatal("rollback lost source pin")
				}
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("source was not restarted")
}

func TestOfflinePlanIncludesDormantAndPlatformVolumes(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_sleep", statefulVol)
	os := e.st.Org(e.org)
	ctx := context.Background()
	if err := os.SetVolumeNode(ctx, s.ID, e.env, "node1"); err != nil {
		t.Fatal(err)
	}
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	if err := e.o.TakeNodeOffline(ctx, "node1"); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, "node1")
	if r.State != core.NodeOfflineDone || len(r.Items) != 1 {
		t.Fatalf("%+v", r)
	}
	ds, _ := os.Deployments(ctx, s.ID, e.env, 10)
	if len(ds) != 0 {
		t.Fatal("dormant service was unexpectedly started")
	}
}

func TestOfflineOnlineRacesRejected(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_data", statefulVol)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	entered, release := make(chan struct{}), make(chan struct{})
	e.o.SetVolumeMover(volumeMoveFunc(func(ctx context.Context, _, _, _ string) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	if err := e.o.TakeNodeOffline(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	<-entered
	if err := e.o.BringNodeOnline(context.Background(), source); !errors.Is(err, core.ErrConflict) {
		t.Errorf("online while copying: %v", err)
	}
	if err := e.o.TakeNodeOffline(context.Background(), source); !errors.Is(err, core.ErrConflict) {
		t.Errorf("duplicate move: %v", err)
	}
	close(release)
	waitOffline(t, e.o, source)
}

func TestOfflineSingleDatabaseMovesMemberAndProxy(t *testing.T) {
	e := newOfflineEnv(t)
	s := pgCluster(e, "svc_pg", 1)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.members(s.ID)[0].NodeID
	var copies atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(ctx context.Context, from, to, name string) error {
		if name != dockerVolumeName(e.org, s.ID, e.env, "data") {
			return fmt.Errorf("unexpected member zero volume %s", name)
		}
		for _, i := range e.instances(d.ID) {
			if i.NodeID == from && i.State != core.InstanceStopped {
				return errors.New("writer or proxy still running")
			}
		}
		copies.Add(1)
		return nil
	}))
	if err := e.o.TakeNodeOffline(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, source)
	if r.State != core.NodeOfflineDone || copies.Load() != 1 {
		t.Fatalf("report %+v copies %d", r, copies.Load())
	}
	if e.members(s.ID)[0].NodeID == source {
		t.Fatal("member pin did not move")
	}
}

func TestOfflinePartialCopyCleansOnlyCompletedTargetVolumes(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_multi", func(s *core.Service) {
		statefulVol(s)
		s.Volumes = append(s.Volumes, core.Volume{Name: "two", MountPath: "/two"})
	})
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	var copied, removed atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error {
		if copied.Add(1) == 2 {
			return errors.New("transfer failed")
		}
		return nil
	}))
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetRemoveOrphanVolume(); q != nil {
			if node == source || q.Name != dockerVolumeName(e.org, s.ID, e.env, "data") {
				return nil, errors.New("unsafe cleanup"), true
			}
			removed.Add(1)
			return okRes(m), nil, true
		}
		return nil, nil, false
	})
	if err := e.o.TakeNodeOffline(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, source)
	if r.State != core.NodeOfflineFailed || removed.Load() != 1 {
		t.Fatalf("report %+v cleanup count %d", r, removed.Load())
	}
}

func TestOfflineExternalMovePreservesNewPolicy(t *testing.T) {
	e := newOfflineEnv(t)
	s := dbService(e, "svc_policy")
	ctx := context.Background()
	os := e.st.Org(e.org)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: s.ID, Enabled: false, NodeID: "node1", Port: 25432, AllowCIDRs: []string{"203.0.113.1/32"}}))
	must(e.st.Tx(ctx, func(tx store.Store) error {
		return e.o.moveOfflineExternal(ctx, tx, e.org, s.ID, "node1", "node2")
	}))
	a, err := os.ExternalAccess(ctx, s.ID)
	must(err)
	if a.Enabled || a.NodeID != "node2" || len(a.AllowCIDRs) != 1 || a.AllowCIDRs[0] != "203.0.113.1/32" {
		t.Fatalf("migration overwrote access policy: %+v", a)
	}
}

func TestOfflineStatelessExternalPinMoves(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_libsql", func(s *core.Service) {
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "libsql", Image: "ghcr.io/tursodatabase/libsql-server:latest"}
		s.Port = 8080
	})
	ctx := context.Background()
	os := e.st.Org(e.org)
	if err := os.SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: s.ID, Enabled: true, NodeID: "node1", Port: 25432}); err != nil {
		t.Fatal(err)
	}
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	if err := e.o.TakeNodeOffline(ctx, "node1"); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, "node1")
	if r.State != core.NodeOfflineDone {
		t.Fatalf("%+v", r)
	}
	ext, _ := os.ExternalAccess(ctx, s.ID)
	if ext.NodeID == "node1" {
		t.Fatal("external pin stayed on source")
	}
}

// A replicated Postgres with a member on the node is evacuated by a redeploy: a member is added
// on another node (it copies the primary), the primary moves off by a switchover when it was
// there, and the member and proxy on the node are removed. Nothing of it stays on the node.
func TestOfflineEvacuatesReplicatedDatabase(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, 3)
	for _, id := range []string{"node2", "node3"} {
		n, _ := e.st.System().Node(ctx, id)
		n.Ingress = true
		if err := e.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	s := pgCluster(e, "svc_pg_many", 2)
	e.wait(e.queue(s.ID, nil).ID, core.DeployLive)
	e.settle()
	node := ""
	for _, i := range e.live(s.ID)[0] {
		node = i.NodeID // the primary's node: the hardest case (a switchover first)
	}
	if err := e.o.TakeNodeOffline(ctx, node); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, node)
	if r.State != core.NodeOfflineDone {
		t.Fatalf("%+v", r)
	}
	ms, err := e.st.Org(e.org).DBMembers(ctx, s.ID, e.env)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 {
		t.Fatalf("%d members after the move, want 2", len(ms))
	}
	for _, m := range ms {
		if m.NodeID == node {
			t.Fatalf("member %d still on %s", m.Ordinal, node)
		}
	}
	for _, is := range e.live(s.ID) {
		for _, i := range is {
			if i.NodeID == node {
				t.Fatalf("instance %s (member %d) still on %s", i.ID, i.Member, node)
			}
		}
	}
}

// MongoDB cannot move its members by replication: the item fails with what to do.
func TestOfflineReplicatedMongoBlocked(t *testing.T) {
	e := newTestEnv(t, 3)
	for _, id := range []string{"node2", "node3"} {
		n, _ := e.st.System().Node(context.Background(), id)
		n.Ingress = true
		if err := e.st.System().UpsertNode(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	s := mongoCluster(e, "svc_mongo_many", 3)
	e.wait(e.queue(s.ID, nil).ID, core.DeployLive)
	e.settle()
	node := e.live(s.ID)[0][0].NodeID
	if err := e.o.TakeNodeOffline(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, node)
	if r.State != core.NodeOfflineFailed || len(r.Items) != 1 || !strings.Contains(r.Items[0].Reason, "cannot move its members by replication") {
		t.Fatalf("%+v", r)
	}
}

func TestOfflineTargetMayHaveWrittenNeverRestartsStaleSource(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_writer", statefulVol)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if node != source && m.GetHealth() != nil {
			r := okRes(m)
			r.Result = &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Healthy: false, Detail: "application may have written before readiness"}}
			return r, nil, true
		}
		return nil, nil, false
	})
	if err := e.o.TakeNodeOffline(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, source)
	if r.State != core.NodeOfflineFailed || !strings.Contains(r.Items[0].Reason, "newer writes") {
		t.Fatalf("%+v", r)
	}
	pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env)
	if pin == source {
		t.Fatal("stale source became authoritative")
	}
	ds, _ := e.st.Org(e.org).Deployments(context.Background(), s.ID, e.env, 10)
	if len(ds) != 2 {
		t.Fatalf("unsafe automatic rollback queued: %d", len(ds))
	}
	for _, i := range e.instances(d.ID) {
		if i.State != core.InstanceStopped {
			t.Fatal("source writer restarted")
		}
	}
}

// waitOfflineState waits until the node's persisted take-offline state is no longer moving.
func waitOfflineState(t *testing.T, e *tenv, id string) *core.Node {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		n, err := e.st.System().Node(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if n.OfflineState != core.NodeOfflineMoving {
			e.settle()
			return n
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the interrupted take-offline never left the moving state")
	return nil
}

// A take-offline continued after a restart knows nothing about a service but what the store
// says: without a recorded move that stopped it, a service that runs nothing is asleep. Its
// data is moved (or already was), the pin follows only a finished copy, and nothing starts.
func TestOfflineRestartRecoveryNeverReplaysStaleSource(t *testing.T) {
	for _, targetPinned := range []bool{false, true} {
		t.Run(fmt.Sprint(targetPinned), func(t *testing.T) {
			e := newOfflineEnv(t)
			s := e.service("svc_recover", statefulVol)
			ctx := context.Background()
			os := e.st.Org(e.org)
			pin := "node1"
			if targetPinned {
				pin = "node2"
			}
			if err := os.SetVolumeNode(ctx, s.ID, e.env, pin); err != nil {
				t.Fatal(err)
			}
			at := time.Now()
			if err := e.st.System().SetNodeOffline(ctx, "node1", core.NodeOfflineMoving, "", &at); err != nil {
				t.Fatal(err)
			}
			// No volume mover: a service still on the node cannot be moved.
			if err := e.o.RecoverNodeOffline(ctx); err != nil {
				t.Fatal(err)
			}
			n := waitOfflineState(t, e, "node1")
			want := core.NodeOfflineFailed
			if targetPinned {
				want = core.NodeOfflineDone // nothing is left on the node
			}
			if n.OfflineState != want {
				t.Fatalf("%+v", n)
			}
			got, _ := os.VolumeNode(ctx, s.ID, e.env)
			if got != pin {
				t.Fatal("recovery changed authoritative volume pin")
			}
			ds, _ := os.Deployments(ctx, s.ID, e.env, 10)
			if len(ds) > 0 {
				t.Fatal("recovery automatically restarted stale source")
			}
		})
	}
}

// crashedOffline leaves the store as a panel killed during a take-offline of node1 does: the
// node cordoned and moving, the service's instance stopped for the copy, and the move's row
// still moving at phase (with pin as the volume node). It returns the orchestrator's next
// start with node1 not yet reconnected, so the test can set the volume mover first.
func crashedOffline(t *testing.T, e *tenv, s *core.Service, d *core.Deployment, phase, pin string, dormant bool, opts ...envOpt) {
	t.Helper()
	ctx := context.Background()
	os := e.st.Org(e.org)
	if e.cancel != nil {
		e.settle()
		e.stop()
	}
	at := time.Now()
	if err := e.st.System().SetNodeScheduling(ctx, "node1", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.System().SetNodeOffline(ctx, "node1", core.NodeOfflineMoving, "", &at); err != nil {
		t.Fatal(err)
	}
	for _, i := range e.instances(d.ID) {
		if err := os.UpdateInstanceRouting(ctx, i.ID, i.State, core.InstanceStopped, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.SetVolumeNode(ctx, s.ID, e.env, pin); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_crashed", ServiceID: s.ID, EnvironmentID: e.env, FromNodeID: "node1", ToNodeID: "node2",
		State: core.MigrationMoving, Phase: phase, Volumes: serviceVolumeNames(e.org, s, e.env), Dormant: dormant, CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
	e.agents.mu.Lock()
	e.agents.offline["node1"] = true
	e.agents.mu.Unlock()
	e.start(opts...)
}

func reconnect(e *tenv, node string) {
	e.agents.mu.Lock()
	e.agents.offline[node] = false
	e.agents.mu.Unlock()
}

// onNode1 deploys a service with a volume on node1 (node2 is cordoned meanwhile).
func onNode1(t *testing.T, e *tenv, id string) (*core.Service, *core.Deployment) {
	t.Helper()
	ctx := context.Background()
	if err := e.st.System().SetNodeScheduling(ctx, "node2", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	s := e.service(id, statefulVol)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	if got := e.instances(d.ID)[0].NodeID; got != "node1" {
		t.Fatalf("fixture: running on %s", got)
	}
	if err := e.st.System().SetNodeScheduling(ctx, "node2", store.NodeScheduling{Worker: true}); err != nil {
		t.Fatal(err)
	}
	return s, d
}

// A panel restart during a volume copy: the take-offline continues by itself once the node is
// back. The copy starts again from nothing (what it had left on the destination is removed
// first), and the service the interrupted move had stopped is started on the destination,
// never on the node again.
func TestOfflineContinuesAfterAPanelRestartDuringTheCopy(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	os := e.st.Org(e.org)
	s, d := onNode1(t, e, "svc_data")
	crashedOffline(t, e, s, d, core.MigrationCopying, "node1", false)
	removed := removedVolumes(e)
	var copies []string
	var mu sync.Mutex
	e.o.SetVolumeMover(volumeMoveFunc(func(_ context.Context, from, to, name string) error {
		mu.Lock()
		defer mu.Unlock()
		copies = append(copies, fmt.Sprintf("%s->%s after %d removals", from, to, len(removed())))
		return nil
	}))
	// Until the node reconnects nothing happens, and nothing else may start on the node.
	time.Sleep(60 * time.Millisecond)
	if n, _ := e.st.System().Node(ctx, "node1"); n.OfflineState != core.NodeOfflineMoving {
		t.Fatalf("before the node is back: %+v", n)
	}
	if err := e.o.TakeNodeOffline(ctx, "node1"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("a second take-offline while one is being continued: %v", err)
	}
	if err := e.o.BringNodeOnline(ctx, "node1"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("bring online while the take-offline is being continued: %v", err)
	}
	if ds, _ := os.Deployments(ctx, s.ID, e.env, 10); len(ds) != 1 {
		t.Fatalf("the service was queued to start on the node being taken offline: %+v", ds)
	}
	reconnect(e, "node1")
	n := waitOfflineState(t, e, "node1")
	if n.OfflineState != core.NodeOfflineDone {
		t.Fatalf("%+v", n)
	}
	if r, ok := e.o.NodeOfflineReport("node1"); !ok || r.State != core.NodeOfflineDone || len(r.Items) != 1 || r.Items[0].Status != OfflineMoved {
		t.Fatalf("report %+v", r)
	}
	mu.Lock()
	if len(copies) != 1 || copies[0] != "node1->node2 after 1 removals" {
		t.Fatalf("copies %v: the copy starts again after the partial one is removed", copies)
	}
	mu.Unlock()
	if got := removed(); len(got) != 1 || !strings.HasPrefix(got[0], "node2:") {
		t.Fatalf("removed %v, want the interrupted copy on node2", got)
	}
	if pin, _ := os.VolumeNode(ctx, s.ID, e.env); pin != "node2" {
		t.Fatalf("pin %q", pin)
	}
	for _, i := range liveOn(t, e, s.ID, d.ID) {
		if i.NodeID != "node2" || i.State != core.InstanceHealthy {
			t.Fatalf("the stopped service was not started on the destination: %+v", i)
		}
	}
	ms, _ := os.ServiceMigrations(ctx, s.ID, 5)
	if len(ms) != 2 || ms[0].State != core.MigrationDone || ms[0].ToNodeID != "node2" || ms[1].ID != "mig_crashed" || ms[1].State != core.MigrationFailed || !strings.Contains(ms[1].Reason, "continues") {
		t.Fatalf("rows %+v", ms)
	}
}

// What the restart finds decides what continuing does: a move whose data had switched is not
// made again, and a service that was asleep stays asleep on its new node.
func TestOfflineContinuesFromTheRecordedStep(t *testing.T) {
	t.Run("already switched", func(t *testing.T) {
		e := newOfflineEnv(t)
		ctx := context.Background()
		os := e.st.Org(e.org)
		s, d := onNode1(t, e, "svc_data")
		// The switch commits the pin, the row's step and the destination's deployment together;
		// the panel died before that deployment ran.
		e.settle()
		e.stop()
		dest := e.queue(s.ID, func(d *core.Deployment) { d.Trigger = "config" })
		crashedOffline(t, e, s, d, core.MigrationSwitched, "node2", false)
		var copies atomic.Int32
		e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { copies.Add(1); return nil }))
		reconnect(e, "node1")
		if n := waitOfflineState(t, e, "node1"); n.OfflineState != core.NodeOfflineDone {
			t.Fatalf("%+v", n)
		}
		if copies.Load() != 0 {
			t.Fatal("a service whose data had switched was moved again")
		}
		// The fixture's row is newer than the destination's deployment (a real switch
		// creates them the other way round), so settling may queue one more: either way
		// the service ends up running on the destination.
		_ = dest
		for _, i := range liveOn(t, e, s.ID, d.ID) {
			if i.NodeID != "node2" {
				t.Fatalf("destination instance on %s", i.NodeID)
			}
		}
		ms, _ := os.ServiceMigrations(ctx, s.ID, 5)
		if len(ms) != 1 || ms[0].State != core.MigrationFailed || ms[0].Phase != core.MigrationSwitched {
			t.Fatalf("rows %+v", ms)
		}
	})
	t.Run("asleep", func(t *testing.T) {
		e := newOfflineEnv(t)
		ctx := context.Background()
		os := e.st.Org(e.org)
		s, d := onNode1(t, e, "svc_data")
		crashedOffline(t, e, s, d, core.MigrationCopying, "node1", true)
		var copies atomic.Int32
		e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { copies.Add(1); return nil }))
		reconnect(e, "node1")
		if n := waitOfflineState(t, e, "node1"); n.OfflineState != core.NodeOfflineDone {
			t.Fatalf("%+v", n)
		}
		if pin, _ := os.VolumeNode(ctx, s.ID, e.env); pin != "node2" || copies.Load() != 1 {
			t.Fatalf("pin %q after %d copies", pin, copies.Load())
		}
		if ds, _ := os.Deployments(ctx, s.ID, e.env, 10); len(ds) != 1 {
			t.Fatalf("a service that ran nothing was started: %+v", ds)
		}
	})
}

// The node does not come back: the take-offline is given up, the node can be retried or
// brought online, and the service the interrupted move had stopped is deployed on it again.
func TestOfflineInterruptedGivesUpWhenTheNodeStaysAway(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	os := e.st.Org(e.org)
	s, d := onNode1(t, e, "svc_data")
	crashedOffline(t, e, s, d, core.MigrationCopying, "node1", false, func(c *Config) { c.OfflineResumeWait = 50 * time.Millisecond })
	n := waitOfflineState(t, e, "node1")
	if n.OfflineState != core.NodeOfflineFailed || !strings.Contains(n.OfflineError, "did not reconnect") {
		t.Fatalf("%+v", n)
	}
	if pin, _ := os.VolumeNode(ctx, s.ID, e.env); pin != "node1" {
		t.Fatalf("pin %q", pin)
	}
	ms, _ := os.ServiceMigrations(ctx, s.ID, 5)
	if len(ms) != 1 || ms[0].State != core.MigrationFailed || !strings.Contains(ms[0].Reason, "deployed again") {
		t.Fatalf("rows %+v", ms)
	}
	ds, _ := os.Deployments(ctx, s.ID, e.env, 10)
	if len(ds) != 2 {
		t.Fatalf("no deployment restarts the stopped service on its node: %+v", ds)
	}
	// Retryable: the node is no longer held.
	if err := e.o.BringNodeOnline(ctx, "node1"); err != nil {
		t.Fatal(err)
	}
}

// A later take-offline finds a service that an earlier, failed move left stopped: it is moved
// and started, not treated as asleep.
func TestOfflineRetryStartsAServiceAFailedMoveLeftStopped(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	os := e.st.Org(e.org)
	s, d := onNode1(t, e, "svc_data")
	for _, i := range e.instances(d.ID) {
		if err := os.UpdateInstanceRouting(ctx, i.ID, i.State, core.InstanceStopped, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_failed", ServiceID: s.ID, EnvironmentID: e.env, FromNodeID: "node1", ToNodeID: "node2",
		State: core.MigrationFailed, Phase: core.MigrationCopying, Volumes: serviceVolumeNames(e.org, s, e.env), CreatedAt: time.Now(), FinishedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	if err := e.o.TakeNodeOffline(ctx, "node1"); err != nil {
		t.Fatal(err)
	}
	if r := waitOffline(t, e.o, "node1"); r.State != core.NodeOfflineDone {
		t.Fatalf("%+v", r)
	}
	for _, i := range liveOn(t, e, s.ID, d.ID) {
		if i.NodeID != "node2" {
			t.Fatalf("instance on %s", i.NodeID)
		}
	}
}

// A destination whose container never started (the start was refused, the image missing) holds
// no writes: the move rolls back to the source instead of leaving the service down.
func TestOfflineDestinationNeverRanRollsBackToSource(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_data", statefulVol)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	source := e.instances(d.ID)[0].NodeID
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if node != source && m.GetRun() != nil {
			return nil, errors.New("image is not available on this node"), true
		}
		return nil, nil, false
	})
	if err := e.o.TakeNodeOffline(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, source)
	if r.State != core.NodeOfflineFailed || strings.Contains(r.Items[0].Reason, "newer writes") {
		t.Fatalf("%+v", r)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		live, err := e.st.Org(e.org).LiveDeployment(context.Background(), s.ID, e.env)
		if err == nil && live.ID != d.ID && live.Trigger == "config" {
			e.wait(live.ID, core.DeployLive)
			pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env)
			if pin != source {
				t.Fatalf("pin %s, want the source %s", pin, source)
			}
			for _, i := range e.instances(live.ID) {
				if i.NodeID != source {
					t.Fatal("rollback lost source pin")
				}
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("source was not restarted")
}

// A node the admin had cordoned before taking it offline is still cordoned when it comes back
// online; one that was not is not.
func TestBringNodeOnlineRestoresPriorCordon(t *testing.T) {
	e := newTestEnv(t, 3)
	ctx := context.Background()
	for _, id := range []string{"node1", "node2"} {
		n, err := e.st.System().Node(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		n.Ingress = true
		if err := e.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.st.System().SetNodeScheduling(ctx, "node3", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		node string
		want bool
	}{{"node3", true}, {"node2", false}} {
		if err := e.o.TakeNodeOffline(ctx, tt.node); err != nil {
			t.Fatal(err)
		}
		if r := waitOffline(t, e.o, tt.node); r.State != core.NodeOfflineDone {
			t.Fatalf("%s: %+v", tt.node, r)
		}
		if err := e.o.BringNodeOnline(ctx, tt.node); err != nil {
			t.Fatal(err)
		}
		n, err := e.st.System().Node(ctx, tt.node)
		if err != nil {
			t.Fatal(err)
		}
		if n.Cordoned != tt.want || n.OfflineState != core.NodeInService {
			t.Fatalf("%s after online: cordoned=%v offline=%q, want cordoned=%v", tt.node, n.Cordoned, n.OfflineState, tt.want)
		}
	}
}

// Taking a node offline again after an attempt failed or a panel restart must not mistake the
// cordon that attempt set for the admin's: the node comes back online uncordoned.
func TestRetriedOfflineDoesNotKeepItsOwnCordon(t *testing.T) {
	e := newTestEnv(t, 3)
	ctx := context.Background()
	for _, id := range []string{"node1", "node2"} {
		n, err := e.st.System().Node(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		n.Ingress = true
		if err := e.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	// What a failed attempt before a panel restart leaves: cordoned, failed, nothing in memory.
	if err := e.st.System().SetNodeScheduling(ctx, "node3", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.System().SetNodeOffline(ctx, "node3", core.NodeOfflineFailed, "1 service(s) could not be moved", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.o.TakeNodeOffline(ctx, "node3"); err != nil {
		t.Fatal(err)
	}
	if r := waitOffline(t, e.o, "node3"); r.State != core.NodeOfflineDone {
		t.Fatalf("%+v", r)
	}
	if err := e.o.BringNodeOnline(ctx, "node3"); err != nil {
		t.Fatal(err)
	}
	n, err := e.st.System().Node(ctx, "node3")
	if err != nil {
		t.Fatal(err)
	}
	if n.Cordoned {
		t.Fatal("the retry restored the cordon of the failed attempt")
	}
}

// Stopping the panel in the middle of a copy is not a failed move: nothing is rolled back or
// reported, and the next start continues the take-offline, as after a crash.
func TestOfflineContinuesAfterAPanelStopDuringTheCopy(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	os := e.st.Org(e.org)
	s, d := onNode1(t, e, "svc_data")
	copying := make(chan struct{})
	e.o.SetVolumeMover(volumeMoveFunc(func(ctx context.Context, _, _, _ string) error {
		close(copying)
		<-ctx.Done()
		return ctx.Err()
	}))
	if err := e.o.TakeNodeOffline(ctx, "node1"); err != nil {
		t.Fatal(err)
	}
	<-copying
	e.stop()
	n, _ := e.st.System().Node(ctx, "node1")
	ms, _ := os.ServiceMigrations(ctx, s.ID, 5)
	if n.OfflineState != core.NodeOfflineMoving || len(ms) != 1 || ms[0].State != core.MigrationMoving || ms[0].Phase != core.MigrationCopying || ms[0].Dormant {
		t.Fatalf("after the stop: node %s, rows %+v", n.OfflineState, ms)
	}
	if ds, _ := os.Deployments(ctx, s.ID, e.env, 10); len(ds) != 1 {
		t.Fatalf("the stop queued a deployment: %+v", ds)
	}
	e.agents.mu.Lock()
	e.agents.offline["node1"] = true
	e.agents.mu.Unlock()
	e.start()
	var copies atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { copies.Add(1); return nil }))
	reconnect(e, "node1")
	if n := waitOfflineState(t, e, "node1"); n.OfflineState != core.NodeOfflineDone {
		t.Fatalf("%+v", n)
	}
	if pin, _ := os.VolumeNode(ctx, s.ID, e.env); pin != "node2" || copies.Load() != 1 {
		t.Fatalf("pin %q after %d copies", pin, copies.Load())
	}
	for _, i := range liveOn(t, e, s.ID, d.ID) {
		if i.NodeID != "node2" {
			t.Fatalf("instance on %s", i.NodeID)
		}
	}
}

// serving reports whether the service has a live instance or a deployment that will run.
func serving(t *testing.T, e *tenv, svcID string) (live int, queued int) {
	t.Helper()
	ctx := context.Background()
	os := e.st.Org(e.org)
	insts, err := os.ServiceInstances(ctx, svcID, e.env)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range insts {
		if liveInstance(i.State) {
			live++
		}
	}
	ds, _ := os.Deployments(ctx, svcID, e.env, 20)
	for _, d := range ds {
		if !d.Status.Terminal() {
			queued++
		}
	}
	return live, queued
}

// The switch committed and the destination's deployment had started (pulling, health checks)
// when the panel stopped. Startup recovery fails a deployment in flight, so something else
// has to start the service where its data now is: it must never end with the data on the
// destination, nothing running and nothing queued.
func TestSwitchedMoveInterruptedWhileTheDestinationStartsIsStartedAgain(t *testing.T) {
	for _, offline := range []bool{true, false} {
		name := "migration"
		if offline {
			name = "take-offline"
		}
		t.Run(name, func(t *testing.T) {
			e := newOfflineEnv(t)
			ctx := context.Background()
			os := e.st.Org(e.org)
			s, d := onNode1(t, e, "svc_data")
			e.settle()
			e.stop()
			dest := e.queue(s.ID, func(d *core.Deployment) { d.Trigger = "config" })
			if err := os.UpdateDeploymentStatus(ctx, dest.ID, core.DeployQueued, core.DeployStarting, "", time.Now()); err != nil {
				t.Fatal(err)
			}
			if offline {
				crashedOffline(t, e, s, d, core.MigrationSwitched, "node2", false)
				e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
				reconnect(e, "node1")
				if n := waitOfflineState(t, e, "node1"); n.OfflineState != core.NodeOfflineDone {
					t.Fatalf("%+v", n)
				}
			} else {
				for _, i := range e.instances(d.ID) {
					if err := os.UpdateInstanceRouting(ctx, i.ID, i.State, core.InstanceStopped, 0); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.SetVolumeNode(ctx, s.ID, e.env, "node2"); err != nil {
					t.Fatal(err)
				}
				if err := os.CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_crashed", ServiceID: s.ID, EnvironmentID: e.env, FromNodeID: "node1", ToNodeID: "node2",
					State: core.MigrationMoving, Phase: core.MigrationSwitched, Volumes: serviceVolumeNames(e.org, s, e.env), CreatedBy: "u", CreatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
				e.start()
			}
			for _, i := range liveOn(t, e, s.ID, d.ID) {
				if i.NodeID != "node2" || i.State != core.InstanceHealthy {
					t.Fatalf("instance %+v", i)
				}
			}
			if got := e.dep(dest.ID); got.Status != core.DeployFailed {
				t.Fatalf("fixture: the deployment in flight ended %s", got.Status)
			}
		})
	}
}

// threeNodes deploys a service with a volume on node1 of three workers (all ingress, so any
// may go) and gives the nodes their architectures.
func threeNodes(t *testing.T, archs map[string]string) (*tenv, *core.Service, *core.Deployment) {
	t.Helper()
	e := newTestEnv(t, 3)
	ctx := context.Background()
	for id, arch := range archs {
		n, err := e.st.System().Node(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		n.Arch, n.Ingress = arch, true
		if err := e.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"node2", "node3"} {
		if err := e.st.System().SetNodeScheduling(ctx, id, store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
			t.Fatal(err)
		}
	}
	s := e.service("svc_data", statefulVol)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	for _, id := range []string{"node2", "node3"} {
		if err := e.st.System().SetNodeScheduling(ctx, id, store.NodeScheduling{Worker: true}); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.st.Org(e.org).SetDeploymentArch(ctx, d.ID, "amd64"); err != nil {
		t.Fatal(err)
	}
	return e, s, d
}

// Continuing finds no destination for a service the interrupted move had stopped (the one it
// had chosen stays away, the worker that is back has another architecture): the service is
// not left stopped, it is deployed on its node again.
func TestOfflineContinuedWithoutADestinationRestartsTheStoppedService(t *testing.T) {
	e, s, d := threeNodes(t, map[string]string{"node1": "amd64", "node2": "amd64", "node3": "arm64"})
	e.agents.mu.Lock()
	e.agents.offline["node2"] = true
	e.agents.mu.Unlock()
	crashedOffline(t, e, s, d, core.MigrationCopying, "node1", false, func(c *Config) { c.OfflineResumeWait = 80 * time.Millisecond })
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	reconnect(e, "node1")
	n := waitOfflineState(t, e, "node1")
	if n.OfflineState != core.NodeOfflineFailed {
		t.Fatalf("%+v", n)
	}
	for _, i := range liveOn(t, e, s.ID, d.ID) {
		if i.NodeID != "node1" || i.State != core.InstanceHealthy {
			t.Fatalf("instance %+v", i)
		}
	}
	if live, _ := serving(t, e, s.ID); live == 0 {
		t.Fatal("the service the interrupted move stopped runs nowhere")
	}
	if pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env); pin != "node1" {
		t.Fatalf("pin %q", pin)
	}
}

// Continuing waits for the destination the interrupted move had chosen instead of taking the
// first worker that reconnects.
func TestOfflineContinuingWaitsForTheRecordedDestination(t *testing.T) {
	e, s, d := threeNodes(t, map[string]string{"node1": "amd64", "node2": "amd64", "node3": "amd64"})
	e.agents.mu.Lock()
	e.agents.offline["node2"] = true
	e.agents.mu.Unlock()
	crashedOffline(t, e, s, d, core.MigrationCopying, "node1", false)
	var mu sync.Mutex
	var copies []string
	e.o.SetVolumeMover(volumeMoveFunc(func(_ context.Context, from, to, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		copies = append(copies, from+"->"+to)
		return nil
	}))
	reconnect(e, "node1")
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	early := len(copies)
	mu.Unlock()
	if n, _ := e.st.System().Node(context.Background(), "node1"); n.OfflineState != core.NodeOfflineMoving || early != 0 {
		t.Fatalf("continued before the recorded destination was back: %s, %d copies", n.OfflineState, early)
	}
	reconnect(e, "node2")
	if n := waitOfflineState(t, e, "node1"); n.OfflineState != core.NodeOfflineDone {
		t.Fatalf("%+v", n)
	}
	if live, _ := serving(t, e, s.ID); live == 0 {
		t.Fatal("nothing runs after the move")
	}
}

// Giving up after some interrupted moves were already closed for the plan (which then failed):
// their services are still stopped, and are deployed on the node again like the others.
func TestOfflineAbandonRestartsServicesAlreadyTakenOver(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	os := e.st.Org(e.org)
	s, d := onNode1(t, e, "svc_data")
	crashedOffline(t, e, s, d, core.MigrationCopying, "node1", false, func(c *Config) { c.OfflineResumeWait = time.Hour })
	// What takeOverOffline does before the plan: the row is closed without a restart.
	ms, _ := os.ServiceMigrations(ctx, s.ID, 1)
	if err := e.o.settleInterrupted(ctx, ms[0], false); err != nil {
		t.Fatal(err)
	}
	if live, queued := serving(t, e, s.ID); live != 0 || queued != 0 {
		t.Fatalf("fixture: %d live, %d queued", live, queued)
	}
	// No destination: the waiting resume does not take over while the test abandons.
	if err := e.st.System().SetNodeScheduling(ctx, "node2", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	reconnect(e, "node1")
	e.o.abandonOffline(ctx, "node1", ms, "the moves could not be planned again")
	for _, i := range liveOn(t, e, s.ID, d.ID) {
		if i.NodeID != "node1" {
			t.Fatalf("instance on %s", i.NodeID)
		}
	}
	if n, _ := e.st.System().Node(ctx, "node1"); n.OfflineState != core.NodeOfflineFailed {
		t.Fatalf("%+v", n)
	}
}
