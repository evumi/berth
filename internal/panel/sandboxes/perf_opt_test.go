package sandboxes

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestBuildPoolSyncPopulatesWarmTargets(t *testing.T) {
	settings := core.SandboxPlatformSettings{
		PrepullTemplates: []string{"alpine"},
		WarmPool: map[string]int{
			"code-interpreter": 2,
			"python":           3,
			"alpine":           0,
		},
	}

	ps := buildPoolSync(settings, true)
	if !ps.GetUseRunsc() {
		t.Fatal("expected UseRunsc=true on runsc node")
	}
	if len(ps.GetWarmTargets()) != 2 {
		t.Fatalf("expected 2 WarmTargets, got %+v", ps.GetWarmTargets())
	}
	// Sorted deterministically by image name: ghcr.io/... < python:3.13-slim.
	ci := ps.GetWarmTargets()[0]
	py := ps.GetWarmTargets()[1]
	if ci.GetImage() != "ghcr.io/evumi/berth-sandbox-code-interpreter:latest" ||
		ci.GetCount() != 2 || ci.GetCpuMilli() != 2000 || ci.GetMemoryMb() != 2048 || ci.GetDiskMb() != 1024 || ci.GetPidsLimit() != int32(core.DefaultSandboxPids) {
		t.Fatalf("unexpected code-interpreter warm target: %+v", ci)
	}
	if py.GetImage() != "python:3.13-slim" ||
		py.GetCount() != 3 || py.GetCpuMilli() != int32(core.DefaultSandboxCPUMilli) || py.GetMemoryMb() != int32(core.DefaultSandboxMemoryMB) || py.GetDiskMb() != int32(core.DefaultSandboxDiskMB) || py.GetPidsLimit() != int32(core.DefaultSandboxPids) {
		t.Fatalf("unexpected python warm target: %+v", py)
	}
	if ps.GetWarmPool()[ci.GetImage()] != 2 || ps.GetWarmPool()[py.GetImage()] != 3 {
		t.Fatalf("expected backwards-compatible WarmPool map populated: %+v", ps.GetWarmPool())
	}

	// Non-runsc node with AllowStandardRuntime=false must receive empty WarmTargets (fail closed).
	blocked := buildPoolSync(settings, false)
	if !blocked.GetUseRunsc() || len(blocked.GetWarmTargets()) != 0 || len(blocked.GetWarmPool()) != 0 {
		t.Fatalf("expected empty warm targets on non-runsc node when standard runtime disallowed: %+v", blocked)
	}
}

type blockingReapAgents struct {
	mu       sync.Mutex
	firstHit chan struct{}
	unblock  chan struct{}
	calls    []string
}

func (a *blockingReapAgents) Send(ctx context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if ds := cmd.GetDestroySandbox(); ds != nil {
		id := ds.GetSandboxId()
		a.mu.Lock()
		a.calls = append(a.calls, id)
		a.mu.Unlock()
		if id == "sbx_slow" {
			select {
			case <-a.firstHit:
			default:
				close(a.firstHit)
			}
			select {
			case <-a.unblock:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		} else if id == "sbx_fast" {
			// If ReapOnce ran serially and picked sbx_slow first, sbx_fast would never arrive
			// to close a.unblock and the test would time out.
			select {
			case <-a.unblock:
			default:
				close(a.unblock)
			}
		}
	}
	return &agentpb.CommandResult{Ok: true}, nil
}

func (a *blockingReapAgents) OpenSandboxExec(context.Context, string, *agentpb.SandboxExecStart) (core.SandboxExecStream, error) {
	return nil, core.ErrNotFound
}
func (a *blockingReapAgents) ConnectedNodes() []string { return []string{"node_1"} }
func (a *blockingReapAgents) Sandboxes(string) bool    { return true }

func TestReapOnceParallelUnblockedBySlowSandbox(t *testing.T) {
	st := newMemStore()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	expiredAt := now.Add(-time.Minute)

	st.sandboxes["sbx_slow"] = &core.Sandbox{
		ID: "sbx_slow", OrgID: "org_a", NodeID: "node_1", ContainerID: "ctr_slow",
		Status: core.SandboxRunning, ExpiresAt: expiredAt, CreatedAt: now.Add(-time.Hour),
	}
	st.sandboxes["sbx_fast"] = &core.Sandbox{
		ID: "sbx_fast", OrgID: "org_a", NodeID: "node_1", ContainerID: "ctr_fast",
		Status: core.SandboxRunning, ExpiresAt: expiredAt, CreatedAt: now.Add(-time.Hour),
	}

	ag := &blockingReapAgents{
		firstHit: make(chan struct{}),
		unblock:  make(chan struct{}),
	}
	mgr := New(Config{
		Store:  st,
		Agents: ag,
		Now:    func() time.Time { return now },
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.ReapOnce(context.Background())
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		close(ag.unblock)
		t.Fatal("ReapOnce deadlocked: slow sandbox blocked fast sandbox from reaping in parallel")
	}

	for _, id := range []string{"sbx_slow", "sbx_fast"} {
		sbx, err := st.Org("org_a").Sandbox(context.Background(), id)
		if err != nil || sbx.Status != core.SandboxExpired {
			t.Fatalf("sandbox %s status = %v err = %v, want expired", id, sbx, err)
		}
	}
}
