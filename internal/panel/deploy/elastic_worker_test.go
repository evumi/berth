package deploy

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeWorkerScaler returns as the real one does once the agent is connected; the node becomes
// schedulable (it has joined the mesh; here: uncordoned) only later, or never.
type fakeWorkerScaler struct {
	e        *tenv
	joinIn   time.Duration // 0: never
	onWorker func()
	mu       sync.Mutex
	parked   int // parked run slots while EnsureWorker / EnsureBuilder waited
	released []string
}

func (s *fakeWorkerScaler) EnsureBuilder(context.Context, string, string, bool, string) (func(string), error) {
	s.e.o.mu.Lock()
	parked := s.e.o.parked
	s.e.o.mu.Unlock()
	s.mu.Lock()
	s.parked = parked
	s.mu.Unlock()
	if s.joinIn > 0 {
		time.AfterFunc(s.joinIn, func() {
			_ = s.e.st.System().SetNodeScheduling(context.Background(), "node1", store.NodeScheduling{Worker: true, Builder: true})
		})
	}
	return func(outcome string) {
		s.mu.Lock()
		s.released = append(s.released, outcome)
		s.mu.Unlock()
	}, nil
}

func (s *fakeWorkerScaler) EnsureWorker(context.Context, string, string, string, string) (func(string), error) {
	s.e.o.mu.Lock()
	parked := s.e.o.parked
	s.e.o.mu.Unlock()
	s.mu.Lock()
	s.parked = parked
	s.mu.Unlock()
	if s.onWorker != nil {
		s.onWorker()
	} else if s.joinIn > 0 {
		time.AfterFunc(s.joinIn, func() {
			_ = s.e.st.System().SetNodeScheduling(context.Background(), "node1", store.NodeScheduling{Worker: true})
		})
	}
	return func(outcome string) {
		s.mu.Lock()
		s.released = append(s.released, outcome)
		s.mu.Unlock()
	}, nil
}

func TestFirstDeploymentWaitsForNewElasticWorker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		joinIn time.Duration
		want   core.DeployStatus
	}{
		{"joins the mesh after the agent connected", 150 * time.Millisecond, core.DeployLive},
		{"never joins", 0, core.DeployFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := elasticWorkerReadyWait
			elasticWorkerReadyWait = time.Second
			t.Cleanup(func() { elasticWorkerReadyWait = old })
			e := newTestEnv(t, 1)
			// A cordoned node counts as "a worker exists" but the scheduler skips it, as it
			// skips a node that has not joined the mesh.
			if err := e.st.System().SetNodeScheduling(context.Background(), "node1", store.NodeScheduling{Worker: true, Cordoned: true}); err != nil {
				t.Fatal(err)
			}
			sc := &fakeWorkerScaler{e: e, joinIn: tc.joinIn}
			e.o.SetMachineScaler(sc)
			e.service("svc_app", nil)
			d := e.queue("svc_app", nil)
			e.wait(d.ID, tc.want)
			sc.mu.Lock()
			defer sc.mu.Unlock()
			if sc.parked == 0 {
				t.Fatal("the deployment kept its slot while the machine booted")
			}
			if tc.want == core.DeployFailed && (len(sc.released) != 1 || sc.released[0] != "failed") {
				t.Fatalf("lease released as %v", sc.released)
			}
		})
	}
}

// EnsureBuilder must park the deployment slot while booting and wait for the builder to join
// the mesh before picking it, releasing the builder lease on both success and failure.
func TestFirstBuildWaitsForNewElasticBuilder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		joinIn time.Duration
		want   core.DeployStatus
		rel    string
	}{
		{"joins the mesh after the agent connected", 150 * time.Millisecond, core.DeployLive, "completed"},
		{"never joins", 0, core.DeployFailed, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := elasticWorkerReadyWait
			elasticWorkerReadyWait = time.Second
			t.Cleanup(func() { elasticWorkerReadyWait = old })
			e := newTestEnv(t, 1)
			if err := e.st.System().SetNodeScheduling(context.Background(), "node1", store.NodeScheduling{Worker: true, Builder: true, Cordoned: true}); err != nil {
				t.Fatal(err)
			}
			sc := &fakeWorkerScaler{e: e, joinIn: tc.joinIn}
			e.o.SetMachineScaler(sc)
			e.service("svc_git", func(s *core.Service) {
				s.Source = core.Source{Type: core.SourceGit, RepoURL: "https://example.org/app.git", Branch: "main"}
			})
			d := e.queue("svc_git", nil)
			e.wait(d.ID, tc.want)
			sc.mu.Lock()
			defer sc.mu.Unlock()
			if sc.parked == 0 {
				t.Fatal("the build kept its slot while the elastic builder booted")
			}
			if len(sc.released) != 1 || sc.released[0] != tc.rel {
				t.Fatalf("builder lease released as %v, want [%s]", sc.released, tc.rel)
			}
		})
	}
}

type trackingReservingPlacer struct {
	Placer
	ReservingPlacer
	mu      sync.Mutex
	active  int
	onProbe func(active int)
}

func (p *trackingReservingPlacer) ReservePlace(ctx context.Context, count int, res core.Resources, only, replace []string, together bool) ([]core.Node, func(string, func() error) (bool, error), error) {
	nodes, consume, err := p.ReservingPlacer.ReservePlace(ctx, count, res, only, replace, together)
	if err != nil {
		return nil, nil, err
	}
	p.mu.Lock()
	p.active++
	p.mu.Unlock()
	released := false
	wrapped := func(nodeID string, fn func() error) (bool, error) {
		consumed, cerr := consume(nodeID, fn)
		if nodeID == "" || consumed {
			p.mu.Lock()
			if !released {
				released = true
				p.active--
			}
			active := p.active
			onProbe := p.onProbe
			p.mu.Unlock()
			if nodeID == "" && onProbe != nil {
				onProbe(active)
			}
		}
		return consumed, cerr
	}
	return nodes, wrapped, nil
}

// A deployment parked waiting for an elastic worker must not hold CPU reservations while
// waiting to unpark its slot: otherwise an active deployment holding the sole concurrency slot
// cannot place on the new worker (CPU starvation / deadlock).
func TestElasticWorkerWaitDoesNotHoldCPUReservationWhileParked(t *testing.T) {
	old := elasticWorkerReadyWait
	elasticWorkerReadyWait = 2 * time.Second
	t.Cleanup(func() { elasticWorkerReadyWait = old })

	e := newTestEnv(t, 1, func(c *Config) { c.Concurrency = 1 })
	e.stop()
	e.reserve = true

	aParked := make(chan struct{})
	bHoldsSlot := make(chan struct{})
	allowBToPlace := make(chan struct{})
	aProbed := make(chan int, 1)

	var bOnce sync.Once
	e.hooks.Prepare = func(_ context.Context, _ store.OrgStore, svc *core.Service, _ *core.Environment) error {
		if svc.ID == "svc_b" {
			bOnce.Do(func() { close(bHoldsSlot) })
			<-allowBToPlace
		}
		return nil
	}
	e.start(e.opts...)

	// Node has 1000m CPU; each service needs 600m, so only one can hold a reservation at a time.
	e.editNode("node1", func(n *core.Node) {
		n.CPUMilli = 1000
		n.MemoryMB = 8000
		n.Worker = true
		n.Cordoned = true
	})

	var probeOnce sync.Once
	tp := &trackingReservingPlacer{
		Placer:          e.o.placer,
		ReservingPlacer: e.o.placer.(ReservingPlacer),
		onProbe: func(active int) {
			probeOnce.Do(func() { aProbed <- active })
		},
	}
	e.o.placer = tp

	sc := &fakeWorkerScaler{
		e: e,
		onWorker: func() {
			close(aParked)
			<-bHoldsSlot
			_ = e.st.System().SetNodeScheduling(context.Background(), "node1", store.NodeScheduling{Worker: true})
		},
	}
	e.o.SetMachineScaler(sc)

	e.service("svc_a", func(s *core.Service) {
		s.Resources = core.Resources{CPUMilli: 600, CPURequestMilli: 600, MemoryMB: 512}
	})
	// Volumes prevent svc_b from parking/calling EnsureWorker: if svc_a leaked a CPU
	// reservation while parked, svc_b would fail immediately with ErrNoNode.
	e.service("svc_b", func(s *core.Service) {
		statefulVol(s)
		s.Resources = core.Resources{CPUMilli: 600, CPURequestMilli: 600, MemoryMB: 512}
	})

	da := e.queue("svc_a", nil)
	select {
	case <-aParked:
	case <-time.After(5 * time.Second):
		t.Fatal("svc_a did not park and call EnsureWorker")
	}

	db := e.queue("svc_b", nil)
	select {
	case <-bHoldsSlot:
	case <-time.After(5 * time.Second):
		t.Fatal("svc_b did not acquire the parked deployment slot")
	}

	// Wait until svc_a has probed the newly ready node and moved on to unpark(ctx).
	select {
	case active := <-aProbed:
		if active != 0 {
			t.Fatalf("svc_a kept %d active reservation(s) while parked waiting to unpark", active)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("svc_a did not probe the ready worker while parked")
	}

	// Double-check scheduler has 0 reservations held while svc_a is waiting to unpark.
	tp.mu.Lock()
	activeWhileParked := tp.active
	tp.mu.Unlock()
	if activeWhileParked != 0 {
		t.Fatalf("active reservations while svc_a parked = %d, want 0", activeWhileParked)
	}

	// Release svc_b to place on node1: must succeed and go Live!
	close(allowBToPlace)
	e.wait(db.ID, core.DeployLive)

	// Give node1 enough CPU for both services so svc_a can also finish cleanly after unparking.
	e.editNode("node1", func(n *core.Node) {
		n.CPUMilli = 2000
		n.Worker = true
		n.Cordoned = false
	})
	e.wait(da.ID, core.DeployLive)
}
