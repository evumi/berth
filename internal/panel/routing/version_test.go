package routing

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// versionAgent behaves like internal/agent/traefik: it ignores a version older than the one it
// applied and answers with the applied one.
type versionAgent struct {
	mu      sync.Mutex
	applied map[string]string
	pushes  int
}

func (a *versionAgent) Send(ctx context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pushes++
	v := m.GetRoutes().GetVersion()
	if last := a.applied[node]; last != "" && v < last {
		return &agentpb.CommandResult{Ok: true, Error: "stale route version ignored",
			Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: last}}}, nil
	}
	a.applied[node] = v
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: v, Confirmed: true}}}, nil
}

func TestRouteVersionsSurviveRestartsAndClockSteps(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	_ = st.Org("org1").CreateService(ctx, &core.Service{ID: "svc_web", Port: 3000, Public: true})
	_ = st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "i1", ServiceID: "svc_web", EnvironmentID: "env1", BackendAddr: "127.0.0.1:1", Weight: 100, State: core.InstanceHealthy})
	_ = st.Org("org1").CreateDomain(ctx, &core.Domain{ID: "d1", ServiceID: "svc_web", EnvironmentID: "env1", Hostname: "web.example.org"})
	ag := &versionAgent{applied: map[string]string{}}
	seq := filepath.Join(t.TempDir(), "route-seq")
	nodes := ingress{{ID: "n1"}}

	r1 := NewRefresher(st, ag, nodes, kek{}, Options{SeqFile: seq}, nil)
	if err := r1.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	v1 := ag.applied["n1"]

	// A restarted panel whose clock went back an hour still produces a newer version.
	_ = st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "i2", ServiceID: "svc_web", EnvironmentID: "env1", BackendAddr: "127.0.0.1:2", Weight: 100, State: core.InstanceHealthy})
	r2 := NewRefresher(st, ag, nodes, kek{}, Options{SeqFile: seq}, nil)
	r2.now = func() time.Time { return time.Now().Add(-time.Hour) }
	if err := r2.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	if v2 := ag.applied["n1"]; v2 <= v1 {
		t.Fatalf("version went backwards: %s after %s", v2, v1)
	}

	// The agent runs a version ahead of ours (sequence file lost): the push is not counted as
	// confirmed; the refresher moves past it and the agent applies the routes.
	ahead := "9000000000000000-aaaaaaaaaaaaaaaa"
	ag.applied["n1"] = ahead
	_ = st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "i3", ServiceID: "svc_web", EnvironmentID: "env1", BackendAddr: "127.0.0.1:3", Weight: 100, State: core.InstanceHealthy})
	r3 := NewRefresher(st, ag, nodes, kek{}, Options{}, nil)
	if err := r3.RefreshRoutes(ctx); err != nil {
		t.Fatalf("after bump: %v", err)
	}
	if got := ag.applied["n1"]; got <= ahead {
		t.Fatalf("agent still on %s, refresher did not move past it", got)
	}
}
