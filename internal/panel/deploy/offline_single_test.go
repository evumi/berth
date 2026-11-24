package deploy

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/scheduler"
	"github.com/evumi/berth/internal/panel/store"
)

// A database that runs as one copy moves off the node being taken offline by replication (a
// second member copies it, the primary is switched over, the old member is removed), so it is
// not down while its volume is copied. The cases here use the fakes of the cluster tests.

// singleEngine is what differs between the engines' tests: how the database is created, the
// simulator its agents need, and how to tell that the primary was switched over.
type singleEngine struct {
	name    string
	create  func(e *tenv, id string) *core.Service
	prepare func(e *tenv, id string) (switched func() bool)
}

var singleEngines = []singleEngine{
	{name: "postgres", create: func(e *tenv, id string) *core.Service { return pgCluster(e, id, 1) },
		prepare: func(e *tenv, id string) func() bool {
			return func() bool { return slices.Contains(e.controls(), "fence") && slices.Contains(e.controls(), "promote") }
		}},
	{name: "mysql", create: func(e *tenv, id string) *core.Service { return mysqlCluster(e, id, 1) },
		prepare: func(e *tenv, id string) func() bool {
			return func() bool { return slices.Contains(e.controls(), "fence") && slices.Contains(e.controls(), "promote") }
		}},
	{name: "redis", create: func(e *tenv, id string) *core.Service { return redisCluster(e, id, 1) },
		prepare: func(e *tenv, id string) func() bool {
			e.agents.setHook(handoverHook(e, id))
			return func() bool {
				return slices.ContainsFunc(e.controls(), func(c string) bool { return strings.HasPrefix(c, "handover>") })
			}
		}},
	{name: "mongodb", create: func(e *tenv, id string) *core.Service { return mongoCluster(e, id, 1) },
		prepare: func(e *tenv, id string) func() bool {
			set := newMongoSet(e)
			return func() bool {
				_, _, log, _ := set.snapshot()
				return slices.ContainsFunc(log, func(s string) bool { return strings.HasPrefix(s, "stepup ") })
			}
		}},
}

// singleEnv deploys a one-member database of the engine on a four-node cluster (every node an
// ingress, so none is the last one) and counts the volume copies a move asks for.
func singleEnv(t *testing.T, eng singleEngine, mut ...envOpt) (e *tenv, svc *core.Service, switched func() bool, copies *atomic.Int32) {
	t.Helper()
	e = newTestEnv(t, 4, mut...)
	allIngress(t, e, "node2", "node3", "node4")
	svc = eng.create(e, "svc_x")
	switched = eng.prepare(e, "svc_x")
	e.wait(e.queue(svc.ID, nil).ID, core.DeployLive)
	e.settle()
	copies = new(atomic.Int32)
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { copies.Add(1); return nil }))
	e.agents.reset()
	return e, svc, switched, copies
}

func takeOffline(t *testing.T, e *tenv, node string) OfflineReport {
	t.Helper()
	if err := e.o.TakeNodeOffline(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	return waitOffline(t, e.o, node)
}

// checkMovedOff: the database is one primary member on a node other than from, its containers
// (member and proxies) are all gone from from, the saved replicas did not change, and the pin
// of its volumes names the member's node.
func checkMovedOff(t *testing.T, e *tenv, svc *core.Service, from string) core.DBMember {
	t.Helper()
	ms := e.members(svc.ID)
	if len(ms) != 1 || ms[0].NodeID == from || ms[0].Role != core.DBPrimary {
		t.Fatalf("members %+v after taking %s offline", ms, from)
	}
	for ord, is := range e.live(svc.ID) {
		for _, i := range is {
			if i.NodeID == from {
				t.Errorf("instance %s (member %d) still on %s", i.ID, ord, from)
			}
		}
	}
	if len(e.live(svc.ID)[ms[0].Ordinal]) != 1 {
		t.Errorf("the member does not run: %+v", e.live(svc.ID))
	}
	cur, err := e.st.Org(e.org).Service(context.Background(), svc.ID)
	if err != nil || cur.Replicas != 1 {
		t.Errorf("saved replicas %v, %v: a move never changes them", cur, err)
	}
	if pin, err := e.st.Org(e.org).VolumeNode(context.Background(), svc.ID, e.env); err != nil || pin != ms[0].NodeID {
		t.Errorf("volume pin %q (%v), want the member's node %s", pin, err, ms[0].NodeID)
	}
	return ms[0]
}

// A running single copy (postgres, mysql, redis, mongodb) ends on another node as the only
// member: a second member copied it, the primary was switched over, and no volume was copied.
func TestOfflineSingleCopyMovesByReplication(t *testing.T) {
	for _, eng := range singleEngines {
		t.Run(eng.name, func(t *testing.T) {
			e, svc, switched, copies := singleEnv(t, eng)
			node := e.members(svc.ID)[0].NodeID
			r := takeOffline(t, e, node)
			if r.State != core.NodeOfflineDone || len(r.Items) != 1 || r.Items[0].Status != OfflineMoved || r.Items[0].Reason != "" {
				t.Fatalf("report %+v", r)
			}
			if n := copies.Load(); n != 0 {
				t.Fatalf("%d volume copy(ies): the database was down while it was copied", n)
			}
			if !switched() {
				t.Fatalf("no switchover: controls %v", e.controls())
			}
			checkMovedOff(t, e, svc, node)
			// Nothing of the old member was removed from its node: its volume stays there.
			if n := len(e.agents.cmds("removevolumes")); n != 0 {
				t.Fatalf("%d volume removal(s)", n)
			}
		})
	}
}

// A database that never ran as members (a single copy from before member rows) cannot be a
// replication source until a deployment makes it member 0 (a restart in place, which a node being
// taken offline refuses): its volume is copied, and the item says what to do for next time.
func TestOfflineLegacySingleCopyCopiesVolumeAndSaysWhy(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, 3)
	allIngress(t, e, "node2", "node3")
	svc := pgCluster(e, "svc_pg", 1)
	os := e.st.Org(e.org)
	svc.Command = nil
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	dep := &core.Deployment{ID: "dep_legacy", ProjectID: e.proj, ServiceID: svc.ID, EnvironmentID: e.env, Status: core.DeployLive}
	if err := os.CreateDeployment(ctx, dep); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{ID: "ins_legacy", OrgID: e.org, DeploymentID: dep.ID, ServiceID: svc.ID, EnvironmentID: e.env,
		NodeID: "node2", ContainerID: "ctr-legacy", BackendAddr: "10.0.0.2:5432", State: core.InstanceHealthy, Weight: 100}); err != nil {
		t.Fatal(err)
	}
	if err := os.SetVolumeNode(ctx, svc.ID, e.env, "node2"); err != nil {
		t.Fatal(err)
	}
	var copies atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { copies.Add(1); return nil }))
	r := takeOffline(t, e, "node2")
	if r.State != core.NodeOfflineDone || r.Items[0].Status != OfflineMoved || copies.Load() != 1 {
		t.Fatalf("report %+v, %d copies", r, copies.Load())
	}
	if !strings.Contains(r.Items[0].Reason, "becomes member 0") && !strings.Contains(r.Items[0].Reason, "become member 0") {
		t.Fatalf("reason %q does not say why the volume was copied", r.Items[0].Reason)
	}
}

// The member that a move leaves has ordinal 1, and the pin of the volumes names its node: taking
// that node offline in turn moves it again (it used to wait for a member reconciliation), and
// the node the database left no longer plans it.
func TestOfflineSingleCopyMovesAgainAndLeavesNoPlanBehind(t *testing.T) {
	ctx := context.Background()
	e, svc, _, copies := singleEnv(t, singleEngines[0])
	first := e.members(svc.ID)[0].NodeID
	if r := takeOffline(t, e, first); r.State != core.NodeOfflineDone {
		t.Fatalf("first move: %+v", r)
	}
	if jobs, _, err := e.o.planOffline(ctx, first); err != nil || len(jobs) != 0 {
		t.Fatalf("the node left behind still plans %d job(s) (%v): its old volume would replace the live data", len(jobs), err)
	}
	m := e.members(svc.ID)[0]
	if m.Ordinal != 1 {
		t.Fatalf("member %+v, want ordinal 1", m)
	}
	e.agents.reset()
	if r := takeOffline(t, e, m.NodeID); r.State != core.NodeOfflineDone || r.Items[0].Status != OfflineMoved {
		t.Fatalf("second move: %+v", r)
	}
	if copies.Load() != 0 {
		t.Fatal("a volume was copied")
	}
	got := checkMovedOff(t, e, svc, m.NodeID)
	if got.NodeID == first {
		t.Fatalf("the database came back to %s, which is offline", first)
	}
}

// A single copy that does not run has nothing to replicate from: its volume is copied, as before.
func TestOfflineStoppedSingleCopyStillCopiesVolume(t *testing.T) {
	ctx := context.Background()
	e, svc, _, copies := singleEnv(t, singleEngines[0])
	node := e.members(svc.ID)[0].NodeID
	for _, i := range e.live(svc.ID)[0] {
		if err := e.st.Org(e.org).UpdateInstanceRouting(ctx, i.ID, "", core.InstanceStopped, 0); err != nil {
			t.Fatal(err)
		}
	}
	r := takeOffline(t, e, node)
	if r.State != core.NodeOfflineDone || copies.Load() != 1 {
		t.Fatalf("report %+v, %d copies", r, copies.Load())
	}
	if m := e.members(svc.ID)[0]; m.NodeID == node {
		t.Fatalf("member stayed on %s", node)
	}
	if slices.Contains(e.controls(), "promote") {
		t.Fatal("a switchover ran for a stopped database")
	}
}

// A project Valkey or D2 with one member is not a replicated database: it has no member to
// replicate, so its volume is copied.
func TestOfflineUnreplicatedSingleCopyStillCopiesVolume(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_kv", func(s *core.Service) {
		s.Platform = core.PlatformValkey
		s.Port, s.Stateful, s.Replicas = 6379, true, 1
		s.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", Image: "valkey/valkey:8"}
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	})
	e.wait(e.queue(s.ID, nil).ID, core.DeployLive)
	e.settle()
	node := e.live(s.ID)[0][0].NodeID
	var copies atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { copies.Add(1); return nil }))
	if r := takeOffline(t, e, node); r.State != core.NodeOfflineDone || copies.Load() != 1 {
		t.Fatalf("report %+v, %d copies", r, copies.Load())
	}
}

// noSecondMember refuses the placement of a new database member (several candidate nodes, no
// `together`), as a cluster with no room for another member would. The volume move's room check
// (together) and a member restarting on its own node (one candidate) pass.
type noSecondMember struct{ *scheduler.Scheduler }

func (n noSecondMember) ReservePlace(ctx context.Context, replicas int, res core.Resources, only, replace []string, together bool) ([]core.Node, func(string, func() error) (bool, error), error) {
	if !together && len(only) != 1 {
		return nil, nil, scheduler.ErrNoNode
	}
	return n.Scheduler.ReservePlace(ctx, replicas, res, only, replace, together)
}

// With no room for the second member the redeploy fails before it changes anything, and the
// volume is copied instead; the item says why.
func TestOfflineSingleCopyFallsBackToVolumeCopyWithoutCapacity(t *testing.T) {
	e, svc, _, copies := singleEnv(t, singleEngines[0])
	node := e.members(svc.ID)[0].NodeID
	e.o.placer = noSecondMember{e.o.placer.(*scheduler.Scheduler)}
	r := takeOffline(t, e, node)
	if r.State != core.NodeOfflineDone || len(r.Items) != 1 || r.Items[0].Status != OfflineMoved {
		t.Fatalf("report %+v", r)
	}
	if reason := r.Items[0].Reason; !strings.Contains(reason, "moved by copying its volume") || !strings.Contains(reason, "not possible") {
		t.Fatalf("reason %q does not say why the volume was copied", reason)
	}
	if copies.Load() != 1 {
		t.Fatalf("%d volume copies, want 1", copies.Load())
	}
	ms := e.members(svc.ID)
	if len(ms) != 1 || ms[0].Ordinal != 0 || ms[0].NodeID == node {
		t.Fatalf("members %+v", ms)
	}
	if len(e.live(svc.ID)[0]) != 1 {
		t.Fatalf("the database does not run on its new node: %+v", e.live(svc.ID))
	}
	if cur, _ := e.st.Org(e.org).Service(context.Background(), svc.ID); cur.Replicas != 1 {
		t.Fatalf("replicas %d", cur.Replicas)
	}
}

// An external-access port reserved on the node moves with a volume copy (the reservation moves
// with the data); replication does not move it, so that is decided before any member starts.
func TestOfflineSingleCopyWithExternalAccessCopiesVolume(t *testing.T) {
	e := newTestEnv(t, 3)
	allIngress(t, e, "node2", "node3")
	svc := pgCluster(e, "svc_pg", 1)
	e.setExternal(&store.ExternalAccess{ServiceID: svc.ID, Enabled: true, RequestedPort: 25432, Port: 25432})
	e.wait(e.queue(svc.ID, nil).ID, core.DeployLive)
	e.settle()
	node := e.members(svc.ID)[0].NodeID
	if a := e.external(svc.ID); a.NodeID != node {
		t.Fatalf("fixture: external access on %q, member on %q", a.NodeID, node)
	}
	var copies atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { copies.Add(1); return nil }))
	r := takeOffline(t, e, node)
	if r.State != core.NodeOfflineDone || copies.Load() != 1 || !strings.Contains(r.Items[0].Reason, "external-access port") {
		t.Fatalf("report %+v, %d copies", r, copies.Load())
	}
	if a := e.external(svc.ID); a.NodeID == node {
		t.Fatal("external access stayed on the node taken offline")
	}
}

// A new member that does not catch up fails the redeploy after it changed things (a member
// was added): the item fails and nothing is copied (the volume copy would race the members).
// The old member keeps serving, and taking the node offline again continues the move.
func TestOfflineSingleCopyFailureAfterChangesDoesNotCopyVolume(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e, svc, _, copies := singleEnv(t, singleEngines[0], func(c *Config) {
		c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			clock = clock.Add(d)
			mu.Unlock()
			return ctx.Err()
		}
	})
	node := e.members(svc.ID)[0].NodeID
	old := e.live(svc.ID)[0][0]
	e.agents.setHook(func(n string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "status" && n != node {
			res := okRes(m)
			res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: false, Position: "0/1"}}
			return res, nil, true
		}
		return nil, nil, false
	})
	r := takeOffline(t, e, node)
	if r.State != core.NodeOfflineFailed || r.Items[0].Status != OfflineFailed || !strings.Contains(r.Items[0].Reason, "no replication progress") {
		t.Fatalf("report %+v", r)
	}
	if copies.Load() != 0 {
		t.Fatal("the volume was copied after members had changed")
	}
	if live := e.live(svc.ID)[0]; len(live) != 1 || live[0].ID != old.ID {
		t.Fatalf("the old member does not serve: %+v", e.live(svc.ID))
	}
	if e.primaryOf(svc.ID) != 0 {
		t.Fatalf("primary %d", e.primaryOf(svc.ID))
	}
	// The retry continues from the member that was added.
	e.agents.setHook(nil)
	if r := takeOffline(t, e, node); r.State != core.NodeOfflineDone || r.Items[0].Status != OfflineMoved {
		t.Fatalf("retry %+v", r)
	}
	if copies.Load() != 0 {
		t.Fatal("the retry copied the volume")
	}
	checkMovedOff(t, e, svc, node)
}
