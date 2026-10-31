package deploy

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

func TestOfflineReplicatedDatabaseExplicitlyBlocked(t *testing.T) {
	e := newOfflineEnv(t)
	s := pgCluster(e, "svc_pg_many", 2)
	if err := e.st.Org(e.org).SetVolumeNode(context.Background(), s.ID, e.env, "node1"); err != nil {
		t.Fatal(err)
	}
	if err := e.o.TakeNodeOffline(context.Background(), "node1"); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, "node1")
	if r.State != core.NodeOfflineFailed || len(r.Items) != 1 || !strings.Contains(r.Items[0].Reason, "replicated") {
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
			if err := e.o.RecoverNodeOffline(ctx); err != nil {
				t.Fatal(err)
			}
			n, _ := e.st.System().Node(ctx, "node1")
			if n.OfflineState != core.NodeOfflineFailed {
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
