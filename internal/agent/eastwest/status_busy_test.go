package eastwest

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type slowPull struct {
	*fakeDocker
	pulling, release chan struct{}
}

func (d slowPull) PullImage(context.Context, string) error {
	close(d.pulling)
	<-d.release
	return nil
}

type blockingListDocker struct {
	*fakeDocker
	mu       sync.Mutex
	blocking bool
	entered  chan struct{}
	release  chan struct{}
}

func (d *blockingListDocker) ListProxies(ctx context.Context) ([]ProxyContainer, error) {
	d.mu.Lock()
	b, entered, release := d.blocking, d.entered, d.release
	d.blocking = false
	d.mu.Unlock()
	if b {
		close(entered)
		<-release
	}
	return d.fakeDocker.ListProxies(ctx)
}

func (d *blockingListDocker) armBlock() (entered, release chan struct{}) {
	entered = make(chan struct{})
	release = make(chan struct{})
	d.mu.Lock()
	d.blocking, d.entered, d.release = true, entered, release
	d.mu.Unlock()
	return entered, release
}

// The heartbeat reads DBIngressStatus: it must not wait for a reconcile, which can spend
// minutes pulling the proxy image, or the panel takes the node for offline.
func TestDBIngressStatusDoesNotWaitForAReconcile(t *testing.T) {
	d := slowPull{fakeDocker: newFakeDocker("berth-env_a"), pulling: make(chan struct{}), release: make(chan struct{})}
	ap := &fakeRouteApplier{}
	m := New(Config{Docker: d, Ingress: ap, Log: quiet(), HostAddrs: hosts})
	m.spawn = func(func()) {}
	ctx := context.Background()
	if _, err := m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{{
		Id: "in_1", Port: 25432, Kind: "postgres", Backends: []string{"192.0.2.2:6432"},
	}}}); err != nil {
		t.Fatal(err)
	}
	applied := make(chan error, 1)
	go func() {
		_, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{{
			EnvId: "env_a", Network: "berth-env_a",
			Services: []*agentpb.ProxiedService{{Alias: "db", Port: 5432, Backends: []string{"192.0.2.3:5432"}}},
		}}})
		applied <- err
	}()
	defer func() {
		close(d.release)
		if err := <-applied; err != nil {
			t.Error(err)
		}
	}()
	<-d.pulling
	got := make(chan *agentpb.DBIngressStatus, 1)
	go func() { got <- m.DBIngressStatus() }()
	select {
	case st := <-got:
		if st.GetVersion() != "1" || len(st.GetListeners()) != 1 {
			t.Fatalf("status = %+v", st)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DBIngressStatus waited for the image pull")
	}
}

// After a restart, Init restores the ingress state from disk and reconciles it: DBIngressStatus
// must not return nil if a subsequent reconcile holds m.mu before any uncontended status read.
func TestDBIngressStatusAfterRestartDuringReconcile(t *testing.T) {
	ctx := context.Background()
	stateFile := filepath.Join(t.TempDir(), "state.json")

	m1 := New(Config{
		Docker:    newFakeDocker("berth-env_a"),
		Ingress:   &fakeRouteApplier{},
		StateFile: stateFile,
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m1.spawn = func(func()) {}
	m1.Init(ctx)
	if _, err := m1.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{{
		Id: "in_1", Port: 25432, Kind: "postgres", Backends: []string{"192.0.2.2:6432"},
	}}}); err != nil {
		t.Fatal(err)
	}

	// Restarted manager restores state in Init, then immediately enters a blocking reconcile
	// without any prior uncontended DBIngressStatus call.
	d := &blockingListDocker{fakeDocker: newFakeDocker("berth-env_a")}
	m2 := New(Config{
		Docker:    d,
		Ingress:   &fakeRouteApplier{},
		StateFile: stateFile,
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m2.spawn = func(func()) {}
	m2.Init(ctx)

	entered, release := d.armBlock()
	refreshed := make(chan error, 1)
	go func() { refreshed <- m2.Refresh(ctx) }()
	<-entered
	defer func() {
		close(release)
		if err := <-refreshed; err != nil {
			t.Error(err)
		}
	}()

	st := m2.DBIngressStatus()
	if st == nil {
		t.Fatal("DBIngressStatus returned nil during reconcile after restart")
	}
	if st.GetVersion() != "1" || len(st.GetListeners()) != 1 || st.GetListeners()[0].GetState() != IngressListening {
		t.Fatalf("unexpected status during reconcile after restart: %+v", st)
	}
}

// ProbeIngress and reconcile enforcement transitions must publish updated snapshots atomically
// so DBIngressStatus never returns stale "listening" (or stale "serving") while m.mu is held.
func TestDBIngressStatusReflectsProbeAndReconcileDuringLockContention(t *testing.T) {
	ctx := context.Background()
	d := &blockingListDocker{fakeDocker: newFakeDocker("berth-env_a")}
	fe := &fakeExec{}
	ap := &fakeRouteApplier{}
	m := New(Config{
		Docker:    d,
		Isolator:  &Isolator{Exec: fe},
		Ingress:   ap,
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m.spawn = func(func()) {}
	var probeErr error
	var probeMu sync.Mutex
	m.ingress.probeFn = func(context.Context, string, *agentpb.DBIngressListener) error {
		probeMu.Lock()
		defer probeMu.Unlock()
		return probeErr
	}
	m.Init(ctx)

	st0, err := m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: []*agentpb.DBIngressListener{{
		Id: "in_1", Port: 25432, Kind: "postgres", Backends: []string{"192.0.2.2:6432"}, AllowCidrs: []string{"203.0.113.0/24"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if st0.GetListeners()[0].GetState() != IngressListening {
		t.Fatalf("initial state = %+v", st0)
	}

	readDuringReconcile := func() *agentpb.DBIngressStatus {
		t.Helper()
		entered, release := d.armBlock()
		done := make(chan error, 1)
		go func() { done <- m.Refresh(ctx) }()
		<-entered
		st := m.DBIngressStatus()
		close(release)
		_ = <-done
		return st
	}

	// 1. Passing probe updates status to "serving" without needing an uncontended read first.
	m.ProbeIngress(ctx)
	st := readDuringReconcile()
	if st == nil || len(st.GetListeners()) != 1 || st.GetListeners()[0].GetState() != IngressServing || st.GetListeners()[0].GetServingSinceUnix() == 0 {
		t.Fatalf("during reconcile after passing probe: %+v", st)
	}

	// 2. Failing probe updates status back to "listening" with failure reason.
	probeMu.Lock()
	probeErr = errProbe{"backend_unreachable"}
	probeMu.Unlock()
	m.ProbeIngress(ctx)
	st = readDuringReconcile()
	if st == nil || st.GetListeners()[0].GetState() != IngressListening || st.GetListeners()[0].GetReason() != "backend_unreachable" {
		t.Fatalf("during reconcile after failing probe: %+v", st)
	}

	// 3. Reconcile that withholds the listener (changed allowlist while iptables fails) updates
	// the published snapshot so the next reconcile sees IngressWithheld, not stale listening.
	fe.mu.Lock()
	fe.fail = func(cmd string) bool { return strings.HasPrefix(cmd, "iptables-restore") }
	fe.mu.Unlock()
	_, _ = m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "2", Listeners: []*agentpb.DBIngressListener{{
		Id: "in_1", Port: 25432, Kind: "postgres", Backends: []string{"192.0.2.2:6432"}, AllowCidrs: []string{"198.51.100.0/24"},
	}}})
	st = readDuringReconcile()
	if st == nil || st.GetVersion() != "2" || st.GetListeners()[0].GetState() != IngressWithheld || st.GetListeners()[0].GetReason() != "allowlist_not_enforced" {
		t.Fatalf("during reconcile after withhold: %+v", st)
	}
}
