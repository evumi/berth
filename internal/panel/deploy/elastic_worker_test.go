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
	mu       sync.Mutex
	parked   int // parked run slots while EnsureWorker waited
	released []string
}

func (s *fakeWorkerScaler) EnsureBuilder(context.Context, string, string, bool, string) (func(string), error) {
	return func(string) {}, nil
}

func (s *fakeWorkerScaler) EnsureWorker(context.Context, string, string, string, string) (func(string), error) {
	s.e.o.mu.Lock()
	parked := s.e.o.parked
	s.e.o.mu.Unlock()
	s.mu.Lock()
	s.parked = parked
	s.mu.Unlock()
	if s.joinIn > 0 {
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
