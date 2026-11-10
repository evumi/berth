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

func waitMigration(t *testing.T, e *tenv, svcID string) core.ServiceMigration {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		ms, err := e.st.Org(e.org).ServiceMigrations(context.Background(), svcID, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(ms) == 1 && ms[0].State != core.MigrationMoving {
			return ms[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("migration did not finish (possible deployment hold deadlock)")
	return core.ServiceMigration{}
}

// runningOn deploys the service and returns the node its volumes are on and the other node.
func runningOn(t *testing.T, e *tenv, s *core.Service) (from, to string, d *core.Deployment) {
	t.Helper()
	d = e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	e.settle()
	from = e.instances(d.ID)[0].NodeID
	to = "node1"
	if from == "node1" {
		to = "node2"
	}
	return from, to, d
}

func setRegion(t *testing.T, e *tenv, node, region string) {
	t.Helper()
	if err := e.st.System().SetNodeRegion(context.Background(), node, region); err != nil {
		t.Fatal(err)
	}
}

// removedVolumes records the RemoveOrphanVolume commands the agents got, as "node:volume".
func removedVolumes(e *tenv) func() []string {
	var mu sync.Mutex
	var got []string
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if r := m.GetRemoveOrphanVolume(); r != nil {
			mu.Lock()
			got = append(got, node+":"+r.GetName())
			mu.Unlock()
		}
		return nil, nil, false
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string{}, got...)
	}
}

func liveOn(t *testing.T, e *tenv, svcID, not string) []core.Instance {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		live, err := e.st.Org(e.org).LiveDeployment(context.Background(), svcID, e.env)
		if err == nil && live.ID != not {
			e.wait(live.ID, core.DeployLive)
			return e.instances(live.ID)
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no new live deployment")
	return nil
}

func TestMigrateServiceMovesVolumesToTheChosenNode(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	e := newOfflineEnv(t)
	e.stop()
	e.start(func(c *Config) { c.Now = func() time.Time { return now } })
	s := e.service("svc_data", func(s *core.Service) {
		statefulVol(s)
		s.Volumes = append(s.Volumes, core.Volume{Name: "cache", MountPath: "/cache"})
	})
	from, to, d := runningOn(t, e, s)
	var copies atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(ctx context.Context, src, dst, name string) error {
		if src != from || dst != to || !strings.HasPrefix(name, "berth-") {
			return fmt.Errorf("bad copy %s -> %s %s", src, dst, name)
		}
		insts, _ := e.st.Org(e.org).ServiceInstances(ctx, s.ID, e.env)
		for _, i := range insts {
			if i.State == core.InstanceStarting || i.State == core.InstanceHealthy || i.State == core.InstanceDraining {
				return fmt.Errorf("copied while a writer is %s on %s", i.State, i.NodeID)
			}
		}
		if pin, _ := e.st.Org(e.org).VolumeNode(ctx, s.ID, e.env); pin != from {
			return errors.New("the pin moved before the copy was verified")
		}
		copies.Add(1)
		return nil
	}))
	m, err := e.o.MigrateService(context.Background(), e.org, s.ID, e.env, to, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	if m.State != core.MigrationMoving || m.FromNodeID != from || m.ToNodeID != to || len(m.Volumes) != 2 {
		t.Fatalf("%+v", m)
	}
	got := waitMigration(t, e, s.ID)
	if got.State != core.MigrationDone || got.Phase != core.MigrationSwitched || copies.Load() != 2 || got.CreatedBy != "usr_admin" {
		t.Fatalf("%+v copies %d", got, copies.Load())
	}
	// The source volumes are kept three days.
	if !got.SourceCleanupAt.Equal(now.Add(72*time.Hour)) || !got.SourceRemovedAt.IsZero() {
		t.Fatalf("cleanup at %v removed %v", got.SourceCleanupAt, got.SourceRemovedAt)
	}
	if pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env); pin != to {
		t.Fatalf("pin %q, want %s", pin, to)
	}
	for _, i := range liveOn(t, e, s.ID, d.ID) {
		if i.NodeID != to || i.State != core.InstanceHealthy {
			t.Fatalf("instance %+v", i)
		}
	}
	for _, i := range e.instances(d.ID) {
		if i.State != core.InstanceStopped {
			t.Fatalf("source instance still %s", i.State)
		}
	}
	// Every later deployment stays on the destination.
	d2 := e.queue(s.ID, nil)
	e.wait(d2.ID, core.DeployLive)
	if n := e.instances(d2.ID)[0].NodeID; n != to {
		t.Fatalf("next deployment ran on %s", n)
	}
}

func TestMigrateServiceRefusals(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	plain := e.service("svc_plain", nil)
	if _, err := e.o.MigrateService(ctx, e.org, plain.ID, e.env, "node2", ""); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("no volumes: %v", err)
	}
	s := e.service("svc_data", statefulVol)
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, "node2", ""); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("never deployed: %v", err)
	}
	from, to, d := runningOn(t, e, s)
	for name, tc := range map[string]struct {
		org, svc, env, node string
		want                error
	}{
		"same node":    {e.org, s.ID, e.env, from, core.ErrConflict},
		"unknown node": {e.org, s.ID, e.env, "node9", core.ErrNotFound},
		"other org":    {"org2", s.ID, e.env, to, core.ErrNotFound},
		"unknown env":  {e.org, s.ID, "env_none", to, core.ErrNotFound},
		"unknown svc":  {e.org, "svc_none", e.env, to, core.ErrNotFound},
	} {
		if _, err := e.o.MigrateService(ctx, tc.org, tc.svc, tc.env, tc.node, ""); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if err := e.st.System().SetNodeScheduling(ctx, to, store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, ""); !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), "cordoned") {
		t.Fatalf("cordoned node: %v", err)
	}
	// A refusal changes nothing: no row, the service still runs on its node.
	if ms, _ := e.st.Org(e.org).ServiceMigrations(ctx, s.ID, 10); len(ms) != 0 {
		t.Fatalf("refused migrations left rows: %+v", ms)
	}
	if i := e.instances(d.ID)[0]; i.State != core.InstanceHealthy || i.NodeID != from {
		t.Fatalf("a refusal touched the instance: %+v", i)
	}
}

// One service has one migration at a time, and taking its node offline meanwhile leaves it to
// that migration instead of copying the same volumes twice.
func TestMigrateServiceExcludesASecondMove(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	s := e.service("svc_data", statefulVol)
	from, to, _ := runningOn(t, e, s)
	started, release := make(chan struct{}), make(chan struct{})
	var copies atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error {
		if copies.Add(1) == 1 {
			close(started)
		}
		<-release
		return nil
	}))
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, ""); err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, ""); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second migration: %v", err)
	}
	if err := e.o.TakeNodeOffline(ctx, from); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, from)
	if len(r.Items) != 1 || r.Items[0].Status != OfflineFailed || !strings.Contains(r.Items[0].Reason, "being migrated") {
		t.Fatalf("%+v", r)
	}
	close(release)
	if got := waitMigration(t, e, s.ID); copies.Load() != 1 {
		t.Fatalf("volumes copied %d times; migration %+v", copies.Load(), got)
	}
}

func TestMigrateServiceCopyFailureRestartsTheSource(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_data", statefulVol)
	from, to, d := runningOn(t, e, s)
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return errors.New("copy failed") }))
	if _, err := e.o.MigrateService(context.Background(), e.org, s.ID, e.env, to, ""); err != nil {
		t.Fatal(err)
	}
	got := waitMigration(t, e, s.ID)
	if got.State != core.MigrationFailed || got.Phase != core.MigrationCopying || !got.SourceCleanupAt.IsZero() || !strings.Contains(got.Reason, "source data retained") {
		t.Fatalf("%+v", got)
	}
	if pin, _ := e.st.Org(e.org).VolumeNode(context.Background(), s.ID, e.env); pin != from {
		t.Fatalf("pin %q, want the source %s", pin, from)
	}
	for _, i := range liveOn(t, e, s.ID, d.ID) {
		if i.NodeID != from {
			t.Fatal("the service was not restarted on its source")
		}
	}
}

// A service limited to regions only deploys on a volume node inside them, so the destination's
// region joins the list with the switch, and leaves it again when the move rolls back.
func TestMigrateServiceAddsTheDestinationRegion(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("destination fails=%v", fails), func(t *testing.T) {
			e := newOfflineEnv(t)
			ctx := context.Background()
			s := e.service("svc_data", statefulVol)
			from, to, d := runningOn(t, e, s)
			setRegion(t, e, from, "us")
			setRegion(t, e, to, "hk")
			cur, _ := e.st.Org(e.org).Service(ctx, s.ID)
			cur.DeploymentRegions = []string{"us"}
			if err := e.st.Org(e.org).UpdateService(ctx, cur); err != nil {
				t.Fatal(err)
			}
			e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
			if fails {
				e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
					if node == to && m.GetRun() != nil {
						return nil, errors.New("image is not available on this node"), true
					}
					return nil, nil, false
				})
			}
			if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, ""); err != nil {
				t.Fatal(err)
			}
			got := waitMigration(t, e, s.ID)
			after, _ := e.st.Org(e.org).Service(ctx, s.ID)
			pin, _ := e.st.Org(e.org).VolumeNode(ctx, s.ID, e.env)
			if fails {
				// The destination never ran a container: the source still has the only data.
				if got.State != core.MigrationFailed || pin != from || fmt.Sprint(after.DeploymentRegions) != "[us]" {
					t.Fatalf("%+v pin %s regions %v", got, pin, after.DeploymentRegions)
				}
				for _, i := range liveOn(t, e, s.ID, d.ID) {
					if i.NodeID != from {
						t.Fatal("rollback did not restart the source")
					}
				}
				return
			}
			if got.State != core.MigrationDone || pin != to || fmt.Sprint(after.DeploymentRegions) != "[us hk]" {
				t.Fatalf("%+v pin %s regions %v", got, pin, after.DeploymentRegions)
			}
			if n := liveOn(t, e, s.ID, d.ID)[0].NodeID; n != to {
				t.Fatalf("live on %s", n)
			}
		})
	}
}

// A destination node without a region cannot join a region list: refused before anything stops.
func TestMigrateServiceRefusesARegionlessNodeForARegionLimitedService(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	s := e.service("svc_data", statefulVol)
	from, to, d := runningOn(t, e, s)
	setRegion(t, e, from, "us")
	cur, _ := e.st.Org(e.org).Service(ctx, s.ID)
	cur.DeploymentRegions = []string{"us"}
	_ = e.st.Org(e.org).UpdateService(ctx, cur)
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, ""); !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), "has no region") {
		t.Fatalf("%v", err)
	}
	if i := e.instances(d.ID)[0]; i.State != core.InstanceHealthy {
		t.Fatal("refusal stopped the service")
	}
}

// A panel restart mid-move. The pin and the destination's deployment are one transaction, so a
// pin still on the source means no destination ever started: the service is deployed there
// again. A pin on the destination means its deployment exists; nothing is restarted on the
// stale source: when none of the destination's deployments is waiting to run (the restart
// fails one that had started), one is queued for the destination.
func TestRecoverServiceMigrations(t *testing.T) {
	for name, tc := range map[string]struct {
		phase    string
		switched bool
		redeploy bool
	}{
		"before anything stopped": {"", false, false},
		"while stopping":          {core.MigrationStopping, false, true},
		"while copying":           {core.MigrationCopying, false, true},
		"after the switch":        {core.MigrationCopying, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newOfflineEnv(t)
			ctx := context.Background()
			os := e.st.Org(e.org)
			s := e.service("svc_recover", statefulVol)
			pin := "node1"
			if tc.switched {
				pin = "node2"
			}
			if err := os.SetVolumeNode(ctx, s.ID, e.env, pin); err != nil {
				t.Fatal(err)
			}
			m := &core.ServiceMigration{ID: "mig_1", ServiceID: s.ID, EnvironmentID: e.env, FromNodeID: "node1", ToNodeID: "node2",
				State: core.MigrationMoving, Phase: tc.phase, Volumes: []string{"berth-org1-svc_recover-env-data"}, CreatedAt: time.Now()}
			if err := os.CreateServiceMigration(ctx, m); err != nil {
				t.Fatal(err)
			}
			if err := e.o.RecoverServiceMigrations(ctx); err != nil {
				t.Fatal(err)
			}
			ms, _ := os.ServiceMigrations(ctx, s.ID, 1)
			if ms[0].State != core.MigrationFailed || !strings.Contains(ms[0].Reason, "panel restart") || ms[0].FinishedAt.IsZero() || !ms[0].SourceCleanupAt.IsZero() {
				t.Fatalf("%+v", ms[0])
			}
			if tc.switched != (ms[0].Phase == core.MigrationSwitched) {
				t.Fatalf("phase %q", ms[0].Phase)
			}
			if got, _ := os.VolumeNode(ctx, s.ID, e.env); got != pin {
				t.Fatal("recovery changed the volume pin")
			}
			ds, _ := os.Deployments(ctx, s.ID, e.env, 10)
			if (len(ds) == 1) != tc.redeploy {
				t.Fatalf("%d deployments queued, redeploy=%v", len(ds), tc.redeploy)
			}
			if tc.redeploy {
				e.wait(ds[0].ID, core.DeployLive)
				if n := e.instances(ds[0].ID)[0].NodeID; n != pin {
					t.Fatalf("restarted on %s, not where the data is (%s)", n, pin)
				}
			}
			// Settled once: a second start finds nothing to do.
			if err := e.o.RecoverServiceMigrations(ctx); err != nil {
				t.Fatal(err)
			}
			if again, _ := os.Deployments(ctx, s.ID, e.env, 10); len(again) != len(ds) {
				t.Fatal("recovery ran twice")
			}
		})
	}
}

func TestMigrationSourceVolumesRemovedAfterRetention(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC).UnixNano())
	e := newOfflineEnv(t)
	e.stop()
	e.start(func(c *Config) { c.Now = func() time.Time { return time.Unix(0, clock.Load()).UTC() } })
	ctx := context.Background()
	s := e.service("svc_data", statefulVol)
	from, to, _ := runningOn(t, e, s)
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	removed := removedVolumes(e)
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, ""); err != nil {
		t.Fatal(err)
	}
	if got := waitMigration(t, e, s.ID); got.State != core.MigrationDone {
		t.Fatalf("%+v", got)
	}
	clock.Add(int64(72*time.Hour - time.Minute))
	e.o.sweepMigrationSources(ctx)
	if got := removed(); len(got) != 0 {
		t.Fatalf("source volumes removed before three days: %v", got)
	}
	clock.Add(int64(2 * time.Minute))
	e.o.sweepMigrationSources(ctx)
	got := removed()
	if len(got) != 1 || !strings.HasPrefix(got[0], from+":berth-") {
		t.Fatalf("removed %v, want the volume on %s", got, from)
	}
	ms, _ := e.st.Org(e.org).ServiceMigrations(ctx, s.ID, 1)
	if ms[0].SourceRemovedAt.IsZero() {
		t.Fatal("removal not recorded")
	}
	e.o.sweepMigrationSources(ctx)
	if len(removed()) != 1 {
		t.Fatal("removed twice")
	}
}

// The volumes have the same names on every node. After a move back, the copy the first move
// kept on the source is the service's live data again and must never be swept; the kept copy
// is replaced (not refused by the import) before the move back copies onto that node.
func TestMigrationBackNeverSweepsLiveVolumes(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC).UnixNano())
	e := newOfflineEnv(t)
	e.stop()
	e.start(func(c *Config) { c.Now = func() time.Time { return time.Unix(0, clock.Load()).UTC() } })
	ctx := context.Background()
	s := e.service("svc_data", statefulVol)
	a, b, _ := runningOn(t, e, s)
	removed := removedVolumes(e)
	var order []string
	var mu sync.Mutex
	e.o.SetVolumeMover(volumeMoveFunc(func(_ context.Context, from, to, _ string) error {
		mu.Lock()
		order = append(order, fmt.Sprintf("copy %s->%s after %d removals", from, to, len(removed())))
		mu.Unlock()
		return nil
	}))
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, b, ""); err != nil {
		t.Fatal(err)
	}
	if got := waitMigration(t, e, s.ID); got.State != core.MigrationDone {
		t.Fatalf("%+v", got)
	}
	e.settle()
	clock.Add(int64(time.Hour))
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, a, ""); err != nil {
		t.Fatal(err)
	}
	back := waitMigration(t, e, s.ID)
	if back.State != core.MigrationDone || back.FromNodeID != b || back.ToNodeID != a {
		t.Fatalf("%+v", back)
	}
	// The copy kept on a was removed there before the move back copied onto a.
	got := removed()
	if len(got) != 1 || !strings.HasPrefix(got[0], a+":") {
		t.Fatalf("removed %v, want the kept copy on %s only", got, a)
	}
	mu.Lock()
	if len(order) != 2 || order[1] != fmt.Sprintf("copy %s->%s after 1 removals", b, a) {
		t.Fatalf("order %v", order)
	}
	mu.Unlock()
	// Long after both retentions: only b's kept copy goes; a holds the live data.
	clock.Add(int64(200 * time.Hour))
	e.o.sweepMigrationSources(ctx)
	got = removed()
	if len(got) != 2 || !strings.HasPrefix(got[1], b+":") {
		t.Fatalf("removed %v, want only %s's kept copy swept", got, b)
	}
	e.o.sweepMigrationSources(ctx)
	if len(removed()) != 2 {
		t.Fatalf("live volumes swept: %v", removed())
	}
}

// Taking a node offline within the retention: the destination may be the node the service
// left, which still holds the kept copy under the same names. It is removed before the copy,
// or the import would refuse the volume and the node could never go offline.
func TestOfflineAfterMigrationReplacesTheKeptCopy(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	s := e.service("svc_data", statefulVol)
	a, b, _ := runningOn(t, e, s)
	removed := removedVolumes(e)
	var copies []string
	var mu sync.Mutex
	e.o.SetVolumeMover(volumeMoveFunc(func(_ context.Context, from, to, _ string) error {
		mu.Lock()
		copies = append(copies, fmt.Sprintf("%s->%s after %d removals", from, to, len(removed())))
		mu.Unlock()
		return nil
	}))
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, b, ""); err != nil {
		t.Fatal(err)
	}
	if got := waitMigration(t, e, s.ID); got.State != core.MigrationDone {
		t.Fatalf("%+v", got)
	}
	e.settle()
	if err := e.o.TakeNodeOffline(ctx, b); err != nil {
		t.Fatal(err)
	}
	r := waitOffline(t, e.o, b)
	if r.State != core.NodeOfflineDone || len(r.Items) != 1 || r.Items[0].Status != OfflineMoved {
		t.Fatalf("%+v", r)
	}
	got := removed()
	if len(got) != 1 || !strings.HasPrefix(got[0], a+":") {
		t.Fatalf("removed %v, want the kept copy on %s", got, a)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(copies) != 2 || copies[1] != fmt.Sprintf("%s->%s after 1 removals", b, a) {
		t.Fatalf("copies %v", copies)
	}
	if pin, _ := e.st.Org(e.org).VolumeNode(ctx, s.ID, e.env); pin != a {
		t.Fatalf("pin %s", pin)
	}
	// The kept copy is accounted for: the sweep later removes nothing on the node the service runs on.
	// The take-offline's own move is recorded too, without a removal date for what it left on b.
	ms, _ := e.st.Org(e.org).ServiceMigrations(ctx, s.ID, 5)
	if len(ms) != 2 || ms[1].FromNodeID != a || ms[1].SourceRemovedAt.IsZero() {
		t.Fatalf("the replaced copy is still scheduled for removal: %+v", ms)
	}
	if off := ms[0]; off.State != core.MigrationDone || off.Phase != core.MigrationSwitched || off.FromNodeID != b || off.ToNodeID != a || off.CreatedBy != "" || !off.SourceCleanupAt.IsZero() {
		t.Fatalf("the take-offline's move: %+v", off)
	}
}

// A service whose copies share its volumes runs every replica on the volume node, so the
// destination must have room for all of them before anything is stopped.
func TestMigrateServiceChecksCapacityForEveryReplica(t *testing.T) {
	st := newOfflineEnv(t)
	st.stop()
	st.reserve = true
	ctx := context.Background()
	for id, cpu := range map[string]int{"node1": 4000, "node2": 1000} {
		n, err := st.st.System().Node(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		n.CPUMilli = cpu
		if err := st.st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	st.start()
	e := st
	var moved atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { moved.Add(1); return nil }))
	s := e.service("svc_shared", func(s *core.Service) {
		s.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
		s.VolumeOverlap, s.Replicas = true, 3
		s.Resources.CPURequestMilli = 400 // one fits node2 (900m after the platform's share), three do not
	})
	from, to, d := runningOn(t, e, s)
	if from != "node1" || to != "node2" {
		t.Fatalf("fixture: running on %s", from)
	}
	_, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, "")
	if !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), "3 replica(s)") {
		t.Fatalf("three replicas onto a node with room for two: %v", err)
	}
	if ms, _ := e.st.Org(e.org).ServiceMigrations(ctx, s.ID, 10); len(ms) != 0 || moved.Load() != 0 {
		t.Fatalf("a refused migration started: %+v, %d copies", ms, moved.Load())
	}
	for _, i := range e.instances(d.ID) {
		if i.State != core.InstanceHealthy || i.NodeID != from {
			t.Fatalf("a refusal touched the instance: %+v", i)
		}
	}
	// With room for the whole group it moves.
	if err := e.st.Org(e.org).UpdateService(ctx, func() *core.Service {
		cur, _ := e.st.Org(e.org).Service(ctx, s.ID)
		cur.Resources.CPURequestMilli = 300
		return cur
	}()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, ""); err != nil {
		t.Fatal(err)
	}
	if m := waitMigration(t, e, s.ID); m.State != core.MigrationDone {
		t.Fatalf("migration: %+v", m)
	}
	if insts := liveOn(t, e, s.ID, d.ID); len(insts) != 3 {
		t.Fatalf("instances after the move: %+v", insts)
	}
}

// Taking a node offline picks a destination with room for every replica of a service whose
// copies share its volumes, not the node that fits one.
func TestOfflineTargetHasRoomForEveryReplica(t *testing.T) {
	e := newTestEnv(t, 3)
	e.stop()
	e.reserve = true
	ctx := context.Background()
	// node2 has the most free memory but CPU for two copies; node3 fits all three.
	for id, n := range map[string]core.Node{"node1": {CPUMilli: 4000, MemoryMB: 8000}, "node2": {CPUMilli: 1000, MemoryMB: 16000}, "node3": {CPUMilli: 4000, MemoryMB: 8000}} {
		cur, err := e.st.System().Node(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		cur.CPUMilli, cur.MemoryMB = n.CPUMilli, n.MemoryMB
		if err := e.st.System().UpsertNode(ctx, cur); err != nil {
			t.Fatal(err)
		}
	}
	e.start()
	svc := &core.Service{ID: "svc_shared", OrgID: e.org, Replicas: 3, Resources: core.Resources{CPURequestMilli: 400}}
	if err := e.st.System().SetNodeScheduling(ctx, "node1", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	got, err := e.o.offlineTarget(ctx, svc, e.env)
	if err != nil || got != "node3" {
		t.Fatalf("destination %q, %v; want node3", got, err)
	}
	svc.Resources.CPURequestMilli = 2000
	if _, err := e.o.offlineTarget(ctx, svc, e.env); err == nil || !strings.Contains(err.Error(), "3 replica(s)") {
		t.Fatalf("no node fits three copies: %v", err)
	}
}

func setArch(t *testing.T, e *tenv, node, arch string) {
	t.Helper()
	n, err := e.st.System().Node(context.Background(), node)
	if err != nil {
		t.Fatal(err)
	}
	n.Arch = arch
	if err := e.st.System().UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
}

// The move starts the live image on the destination, so a node of another architecture is
// refused before anything is stopped. Unknown on either side refuses nothing.
func TestMigrateServiceRefusesANodeOfAnotherArchitecture(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	var moved atomic.Int32
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { moved.Add(1); return nil }))
	s := e.service("svc_data", statefulVol)
	from, to, d := runningOn(t, e, s)
	setArch(t, e, from, "amd64")
	setArch(t, e, to, "arm64")
	if err := e.st.Org(e.org).SetDeploymentArch(ctx, d.ID, "amd64"); err != nil {
		t.Fatal(err)
	}
	_, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, "")
	if !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), "arm64") || !strings.Contains(err.Error(), "amd64") {
		t.Fatalf("amd64 image to an arm64 node: %v", err)
	}
	if ms, _ := e.st.Org(e.org).ServiceMigrations(ctx, s.ID, 10); len(ms) != 0 || moved.Load() != 0 {
		t.Fatalf("a refused migration started: %+v", ms)
	}
	if i := e.instances(d.ID)[0]; i.State != core.InstanceHealthy {
		t.Fatalf("a refusal touched the instance: %+v", i)
	}
	// An older agent does not report its architecture: the move is allowed.
	setArch(t, e, to, "")
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, to, ""); err != nil {
		t.Fatal(err)
	}
	if m := waitMigration(t, e, s.ID); m.State != core.MigrationDone {
		t.Fatalf("migration: %+v", m)
	}
}

// Taking a node offline never picks a destination that cannot start the service's image.
func TestOfflineTargetSkipsNodesOfAnotherArchitecture(t *testing.T) {
	e := newTestEnv(t, 3)
	ctx := context.Background()
	s := e.service("svc_data", statefulVol)
	d := e.queue(s.ID, nil)
	e.wait(d.ID, core.DeployLive)
	if err := e.st.Org(e.org).SetDeploymentArch(ctx, d.ID, "amd64"); err != nil {
		t.Fatal(err)
	}
	svc, err := e.st.Org(e.org).Service(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.System().SetNodeScheduling(ctx, "node1", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
		t.Fatal(err)
	}
	// node2 has the most free memory and the wrong architecture.
	n2, _ := e.st.System().Node(ctx, "node2")
	n2.MemoryMB, n2.Arch = 32000, "arm64"
	if err := e.st.System().UpsertNode(ctx, n2); err != nil {
		t.Fatal(err)
	}
	setArch(t, e, "node3", "amd64")
	if got, err := e.o.offlineTarget(ctx, svc, e.env); err != nil || got != "node3" {
		t.Fatalf("destination %q, %v; want node3", got, err)
	}
	setArch(t, e, "node3", "arm64")
	_, err = e.o.offlineTarget(ctx, svc, e.env)
	if !errors.Is(err, errNoArchDestination) || !strings.Contains(offlineTargetReason(svc, err), "amd64") {
		t.Fatalf("only arm64 destinations: %v", err)
	}
	// Unknown node architecture: still a destination.
	setArch(t, e, "node3", "")
	if got, err := e.o.offlineTarget(ctx, svc, e.env); err != nil || got != "node3" {
		t.Fatalf("destination %q, %v; want node3", got, err)
	}
}

// The copy has no time limit of its own; what the mover reports is visible while it runs and
// adds up over the service's volumes.
func TestMoveReportsCopiedBytes(t *testing.T) {
	twoVolumes := func(s *core.Service) {
		statefulVol(s)
		s.Volumes = append(s.Volumes, core.Volume{Name: "cache", MountPath: "/cache"})
	}
	// Each volume reports 100, then 300 bytes; the second waits until the test has looked.
	mover := func(look chan struct{}) volumeMoveFunc {
		var n atomic.Int32
		return func(ctx context.Context, _, _, _ string) error {
			report := core.VolumeProgress(ctx)
			if report == nil {
				return errors.New("no progress callback")
			}
			report(100)
			if n.Add(1) == 2 {
				look <- struct{}{}
				<-look
			}
			report(300)
			return nil
		}
	}
	t.Run("migration", func(t *testing.T) {
		e := newOfflineEnv(t)
		e.stop()
		e.start(func(c *Config) { c.ProgressInterval = time.Nanosecond })
		s := e.service("svc_data", twoVolumes)
		_, to, _ := runningOn(t, e, s)
		look := make(chan struct{})
		e.o.SetVolumeMover(mover(look))
		if _, err := e.o.MigrateService(context.Background(), e.org, s.ID, e.env, to, ""); err != nil {
			t.Fatal(err)
		}
		<-look
		ms, err := e.st.Org(e.org).ServiceMigrations(context.Background(), s.ID, 1)
		if err != nil || len(ms) != 1 || ms[0].State != core.MigrationMoving || ms[0].Phase != core.MigrationCopying || ms[0].CopiedBytes != 400 {
			t.Fatalf("during the second volume: %+v %v", ms, err)
		}
		look <- struct{}{}
		if m := waitMigration(t, e, s.ID); m.State != core.MigrationDone || m.CopiedBytes != 600 {
			t.Fatalf("done: %+v", m)
		}
	})
	t.Run("take offline", func(t *testing.T) {
		e := newOfflineEnv(t)
		s := e.service("svc_data", twoVolumes)
		from, _, _ := runningOn(t, e, s)
		look := make(chan struct{})
		e.o.SetVolumeMover(mover(look))
		if err := e.o.TakeNodeOffline(context.Background(), from); err != nil {
			t.Fatal(err)
		}
		<-look
		if r, ok := e.o.NodeOfflineReport(from); !ok || len(r.Items) != 1 || r.Items[0].Status != OfflineMoving || r.Items[0].CopiedBytes != 400 {
			t.Fatalf("during the second volume: %+v", r)
		}
		look <- struct{}{}
		if r := waitOffline(t, e.o, from); r.State != core.NodeOfflineDone || r.Items[0].CopiedBytes != 600 {
			t.Fatalf("done: %+v", r)
		}
	})
}

// A copy that stopped moving fails the move with that reason, and the service starts again on
// its source like after any failed copy.
func TestMigrateServiceStalledCopyRestartsTheSource(t *testing.T) {
	e := newOfflineEnv(t)
	s := e.service("svc_data", statefulVol)
	from, to, d := runningOn(t, e, s)
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error {
		return fmt.Errorf("volume move: no data moved for 10m0s: %w", core.ErrVolumeStalled)
	}))
	if _, err := e.o.MigrateService(context.Background(), e.org, s.ID, e.env, to, ""); err != nil {
		t.Fatal(err)
	}
	got := waitMigration(t, e, s.ID)
	if got.State != core.MigrationFailed || got.Phase != core.MigrationCopying || !strings.Contains(got.Reason, "stalled") || !strings.Contains(got.Reason, "source data retained") {
		t.Fatalf("%+v", got)
	}
	for _, i := range liveOn(t, e, s.ID, d.ID) {
		if i.NodeID != from {
			t.Fatal("the service was not restarted on its source")
		}
	}
}

// A retry that picks another destination also removes what the failed copy left on the first
// one: nothing else ever would.
func TestMoveRemovesAFailedCopyOnAnotherNode(t *testing.T) {
	e, s, d := threeNodes(t, map[string]string{})
	ctx := context.Background()
	os := e.st.Org(e.org)
	_ = d
	at := time.Now().Add(-time.Hour)
	if err := os.CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_failed", ServiceID: s.ID, EnvironmentID: e.env, FromNodeID: "node1", ToNodeID: "node3",
		State: core.MigrationFailed, Phase: core.MigrationCopying, Volumes: serviceVolumeNames(e.org, s, e.env), CreatedAt: at, FinishedAt: at}); err != nil {
		t.Fatal(err)
	}
	removed := removedVolumes(e)
	e.o.SetVolumeMover(volumeMoveFunc(func(context.Context, string, string, string) error { return nil }))
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, "node2", ""); err != nil {
		t.Fatal(err)
	}
	if m := waitMigration(t, e, s.ID); m.State != core.MigrationDone {
		t.Fatalf("%+v", m)
	}
	first := removed()
	if len(first) == 0 {
		t.Fatal("the failed copy on node3 was left there")
	}
	for _, r := range first {
		if !strings.HasPrefix(r, "node3:") {
			t.Fatalf("removed %v, want only the failed copy on node3", first)
		}
	}
	// Once the data has settled, that old row is history: a later move leaves node3 alone.
	e.settle()
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, "node1", ""); err != nil {
		t.Fatal(err)
	}
	if m := waitMigration(t, e, s.ID); m.State != core.MigrationDone {
		t.Fatalf("%+v", m)
	}
	for _, r := range removed()[len(first):] {
		if strings.HasPrefix(r, "node3:") {
			t.Fatalf("a later move removed volumes on node3 again: %v", removed())
		}
	}
}

// A move that failed after the switch keeps its source volumes like a done one. Moving the
// service back to that node replaces them: the import would refuse a volume that exists.
func TestMoveBackAfterASwitchedFailureReplacesTheSourceCopy(t *testing.T) {
	e := newOfflineEnv(t)
	ctx := context.Background()
	os := e.st.Org(e.org)
	s := e.service("svc_data", statefulVol)
	a, b, _ := runningOn(t, e, s)
	at := time.Now().Add(-time.Hour)
	// As settleInterrupted leaves a move b -> a that a restart interrupted after the switch.
	if err := os.CreateServiceMigration(ctx, &core.ServiceMigration{ID: "mig_switched", ServiceID: s.ID, EnvironmentID: e.env, FromNodeID: b, ToNodeID: a,
		State: core.MigrationFailed, Phase: core.MigrationSwitched, Volumes: serviceVolumeNames(e.org, s, e.env), CreatedAt: at, FinishedAt: at}); err != nil {
		t.Fatal(err)
	}
	removed := removedVolumes(e)
	var copies []string
	var mu sync.Mutex
	e.o.SetVolumeMover(volumeMoveFunc(func(_ context.Context, from, to, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		if len(removed()) == 0 {
			return errors.New("volume already exists on the destination")
		}
		copies = append(copies, from+"->"+to)
		return nil
	}))
	if _, err := e.o.MigrateService(ctx, e.org, s.ID, e.env, b, ""); err != nil {
		t.Fatal(err)
	}
	if m := waitMigration(t, e, s.ID); m.State != core.MigrationDone {
		t.Fatalf("the move back: %+v", m)
	}
	if got := removed(); len(got) != 1 || !strings.HasPrefix(got[0], b+":") {
		t.Fatalf("removed %v, want the stale copy on %s", got, b)
	}
	ms, _ := os.ServiceMigrations(ctx, s.ID, 5)
	if ms[1].ID != "mig_switched" || ms[1].SourceRemovedAt.IsZero() {
		t.Fatalf("the replaced copy is not accounted for: %+v", ms[1])
	}
}
