package sandboxes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/store"
)

// volumeFixture creates a persistent volume sandbox with secrets, as Bosun does.
func volumeFixture(t *testing.T, idle core.SandboxIdleAction) (*testFixture, *core.Sandbox) {
	t.Helper()
	f := newFixture(t)
	sbx, err := f.mgr.Create(context.Background(), "org_a", "usr_1", CreateInput{
		Template: "debian", StorageMode: core.SandboxStorageVolume, LifecycleMode: core.SandboxLifecyclePersistent,
		IdleAction: idle, NetworkMode: core.SandboxNetworkInternet, Env: map[string]string{"API_KEY": "keep-this-secret"},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.agents.reset()
	return f, sbx
}

func (f *fakeAgent) reset() {
	f.mu.Lock()
	f.calls, f.sendFn = nil, nil
	f.mu.Unlock()
}

func (f *fakeAgent) fail(fn func(ctx context.Context, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error)) {
	f.mu.Lock()
	f.sendFn = func(ctx context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return fn(ctx, cmd)
	}
	f.mu.Unlock()
}

// volumeCommands counts commands that destroy the volume and stops that keep it.
func (f *fakeAgent) volumeCommands(id string) (destroyed, kept int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if d := c.msg.GetDestroySandbox(); d.GetSandboxId() == id {
			destroyed++
		}
		if s := c.msg.GetStopSandbox(); s.GetSandboxId() == id {
			if s.GetKeepVolume() {
				kept++
			} else {
				destroyed++
			}
		}
	}
	return destroyed, kept
}

func (f *testFixture) hello(id, state string) {
	f.mgr.ReconcileHello(context.Background(), core.Node{ID: "node_1"}, &agentpb.Hello{
		SandboxesRunning: []*agentpb.RunningSandbox{{SandboxId: id, OrgId: "org_a", ContainerId: "ctr_" + id, State: state}},
	})
}

func (f *testFixture) requireKept(t *testing.T, id string, status core.SandboxStatus) *core.Sandbox {
	t.Helper()
	if d, _ := f.agents.volumeCommands(id); d != 0 {
		t.Fatalf("%d commands destroyed the volume", d)
	}
	got := f.st.sandboxes[id]
	if got == nil || got.Status != status || got.VolumeName == "" || len(got.EnvCiphertext) == 0 {
		t.Fatalf("sandbox not kept as %s: %+v", status, got)
	}
	return got
}

func TestIdleFailureKeepsPersistentVolume(t *testing.T) {
	timeout := func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, context.DeadlineExceeded
	}
	offline := func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, agentsrv.ErrNodeOffline
	}
	refused := func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Error: "engine busy"}, nil
	}
	for name, tc := range map[string]struct {
		idle core.SandboxIdleAction
		fail func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error)
	}{
		"stop times out":       {core.SandboxIdleStop, timeout},
		"stop on offline node": {core.SandboxIdleStop, offline},
		"stop refused":         {core.SandboxIdleStop, refused},
		"pause refused":        {core.SandboxIdlePause, refused},
		"pause offline":        {core.SandboxIdlePause, offline},
	} {
		t.Run(name, func(t *testing.T) {
			f, sbx := volumeFixture(t, tc.idle)
			ctx := context.Background()
			f.agents.fail(tc.fail)
			f.now = f.st.sandboxes[sbx.ID].ExpiresAt.Add(time.Second)
			f.mgr.ReapOnce(ctx)
			got := f.requireKept(t, sbx.ID, core.SandboxRunning)
			if want := f.now.Add(idleRetryBase); !got.ExpiresAt.Equal(want) {
				t.Fatalf("retry at %v, want %v", got.ExpiresAt, want)
			}

			// The next failure waits longer, and nothing is sent before it is due.
			f.now = got.ExpiresAt.Add(time.Second)
			f.mgr.ReapOnce(ctx)
			got = f.requireKept(t, sbx.ID, core.SandboxRunning)
			if want := f.now.Add(2 * idleRetryBase); !got.ExpiresAt.Equal(want) {
				t.Fatalf("second retry at %v, want %v", got.ExpiresAt, want)
			}

			// The node is back and still runs the container: reconnecting changes nothing, and the
			// due retry stops it with the volume.
			f.agents.reset()
			f.hello(sbx.ID, "running")
			f.requireKept(t, sbx.ID, core.SandboxRunning)
			f.now = got.ExpiresAt.Add(time.Second)
			f.mgr.ReapOnce(ctx)
			f.requireKept(t, sbx.ID, core.SandboxStopped)
			if _, kept := f.agents.volumeCommands(sbx.ID); kept != 1 {
				t.Fatalf("keep-volume stops = %d, want 1", kept)
			}
		})
	}
}

func TestIdleRetryBackoffIsCapped(t *testing.T) {
	f, sbx := volumeFixture(t, core.SandboxIdleStop)
	f.agents.fail(func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, agentsrv.ErrNodeOffline
	})
	for range 12 {
		f.now = f.st.sandboxes[sbx.ID].ExpiresAt.Add(time.Second)
		f.mgr.ReapOnce(context.Background())
	}
	got := f.requireKept(t, sbx.ID, core.SandboxRunning)
	if d := got.ExpiresAt.Sub(f.now); d != idleRetryMax {
		t.Fatalf("backoff = %v, want %v", d, idleRetryMax)
	}
}

func TestDrainOfflineNodeThenReconnectKeepsVolume(t *testing.T) {
	f, sbx := volumeFixture(t, core.SandboxIdleStop)
	f.agents.fail(func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, agentsrv.ErrNodeOffline
	})
	if err := f.mgr.DrainNode(context.Background(), "node_1"); err != nil {
		t.Fatal(err)
	}
	f.requireKept(t, sbx.ID, core.SandboxStopped)
	f.agents.reset()
	f.hello(sbx.ID, "running")
	f.requireKept(t, sbx.ID, core.SandboxStopped)
	if _, kept := f.agents.volumeCommands(sbx.ID); kept != 1 {
		t.Fatalf("leftover container stops = %d, want 1", kept)
	}
}

func TestStartTimeoutThenReconnectKeepsVolume(t *testing.T) {
	f, sbx := volumeFixture(t, core.SandboxIdleStop)
	ctx := context.Background()
	if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatal(err)
	}
	f.agents.fail(func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, context.DeadlineExceeded
	})
	if _, err := f.mgr.Start(ctx, "org_a", "usr_1", sbx.ID); err == nil {
		t.Fatal("start must fail")
	}
	f.requireKept(t, sbx.ID, core.SandboxStopped)
	f.agents.reset()
	f.hello(sbx.ID, "running")
	f.requireKept(t, sbx.ID, core.SandboxStopped)
	if _, err := f.mgr.Start(ctx, "org_a", "usr_1", sbx.ID); err != nil {
		t.Fatalf("start after a failed start: %v", err)
	}
}

func TestInterruptedStartIsStoppedNotExpired(t *testing.T) {
	f, sbx := volumeFixture(t, core.SandboxIdleStop)
	f.st.sandboxes[sbx.ID].Status = core.SandboxStarting
	f.now = f.st.sandboxes[sbx.ID].ExpiresAt.Add(time.Hour)
	f.mgr.ReapOnce(context.Background())
	f.requireKept(t, sbx.ID, core.SandboxStopped)
}

func TestExplicitRemovalDestroysVolume(t *testing.T) {
	ctx := context.Background()
	kill := func(f *testFixture, id string) error {
		_, err := f.mgr.Kill(ctx, "org_a", id, "user killed")
		return err
	}
	del := func(f *testFixture, id string) error { return f.mgr.Delete(ctx, "org_a", id) }
	for name, tc := range map[string]struct {
		remove  func(*testFixture, string) error
		stopped bool
	}{
		"kill running":   {kill, false},
		"delete running": {del, false},
		"delete stopped": {del, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, sbx := volumeFixture(t, core.SandboxIdleStop)
			if tc.stopped {
				if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
					t.Fatal(err)
				}
				f.agents.reset()
			}
			if err := tc.remove(f, sbx.ID); err != nil {
				t.Fatal(err)
			}
			if d, _ := f.agents.volumeCommands(sbx.ID); d == 0 {
				t.Fatal("volume was not destroyed")
			}
		})
	}
}

// A kill the node never received still removes the volume once the node reports the container.
func TestKillOnOfflineNodeDestroysVolumeOnReconnect(t *testing.T) {
	f, sbx := volumeFixture(t, core.SandboxIdleStop)
	ctx := context.Background()
	f.agents.fail(func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return nil, agentsrv.ErrNodeOffline
	})
	if _, err := f.mgr.Kill(ctx, "org_a", sbx.ID, "user killed"); err != nil {
		t.Fatal(err)
	}
	f.agents.reset()
	f.hello(sbx.ID, "running")
	if d, _ := f.agents.volumeCommands(sbx.ID); d != 1 {
		t.Fatalf("destroys after reconnect = %d, want 1", d)
	}
	var state *StateError
	if _, err := f.mgr.Start(ctx, "org_a", "usr_1", sbx.ID); !errors.As(err, &state) {
		t.Fatalf("start after kill = %v, want StateError", err)
	}
}

func TestEphemeralVolumeStillExpires(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	sbx, err := f.mgr.Create(ctx, "org_a", "usr_1", CreateInput{
		Template: "debian", StorageMode: core.SandboxStorageVolume, LifecycleMode: core.SandboxLifecycleEphemeral, IdleAction: core.SandboxIdleKill,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.agents.reset()
	f.now = f.st.sandboxes[sbx.ID].ExpiresAt.Add(time.Second)
	f.mgr.ReapOnce(ctx)
	if d, _ := f.agents.volumeCommands(sbx.ID); d != 1 {
		t.Fatalf("destroys = %d, want 1", d)
	}
	if got := f.st.sandboxes[sbx.ID].Status; got != core.SandboxExpired {
		t.Fatalf("status = %s, want expired", got)
	}
}

// A delete removes the row at once, so the node has to hear of it later, also when the sandbox was
// stopped and its node has no container to report.
func TestDeleteWhileNodeCannotDestroyIsReplayed(t *testing.T) {
	ctx := context.Background()
	for name, answer := range map[string]func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error){
		"offline": func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
			return nil, agentsrv.ErrNodeOffline
		},
		"refused": func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
			return &agentpb.CommandResult{Error: "volume is in use"}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, sbx := volumeFixture(t, core.SandboxIdleStop)
			if _, err := f.mgr.Stop(ctx, "org_a", "usr_1", sbx.ID); err != nil {
				t.Fatal(err)
			}
			f.agents.fail(answer)
			if err := f.mgr.Delete(ctx, "org_a", sbx.ID); err != nil {
				t.Fatal(err)
			}
			for i, want := range []int{1, 0} {
				f.agents.reset()
				f.mgr.ReconcileHello(ctx, core.Node{ID: "node_1"}, &agentpb.Hello{})
				if d, _ := f.agents.volumeCommands(sbx.ID); d != want {
					t.Fatalf("hello %d: destroys = %d, want %d", i+1, d, want)
				}
			}
		})
	}
}

// The panel database may be an older backup: a container it does not know keeps its volume.
func TestUnknownSandboxKeepsVolume(t *testing.T) {
	f, sbx := volumeFixture(t, core.SandboxIdleStop)
	delete(f.st.sandboxes, sbx.ID)
	f.hello(sbx.ID, "running")
	if d, kept := f.agents.volumeCommands(sbx.ID); d != 0 || kept != 1 {
		t.Fatalf("destroys = %d, stops keeping the volume = %d; want 0 and 1", d, kept)
	}
}

// A client that hangs up while the node is slow must not leave a sandbox that looks usable but is
// destroyed by the recorded removal later.
func TestRemovalOutlivesItsRequest(t *testing.T) {
	for name, remove := range map[string]func(context.Context, *testFixture, string) error{
		"kill": func(ctx context.Context, f *testFixture, id string) error {
			_, err := f.mgr.Kill(ctx, "org_a", id, "user killed")
			return err
		},
		"delete": func(ctx context.Context, f *testFixture, id string) error { return f.mgr.Delete(ctx, "org_a", id) },
	} {
		t.Run(name, func(t *testing.T) {
			f, sbx := volumeFixture(t, core.SandboxIdleStop)
			f.mgr.store = ctxStore{f.st}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.agents.fail(func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
				if got := f.st.sandboxes[sbx.ID].Status; got != core.SandboxStopped {
					t.Errorf("status while the node removes the sandbox = %s, want stopped", got)
				}
				cancel()
				return nil, context.DeadlineExceeded
			})
			if err := remove(ctx, f, sbx.ID); err != nil {
				t.Fatal(err)
			}
			got := f.st.sandboxes[sbx.ID]
			if name == "delete" && got != nil || name == "kill" && (got.Status != core.SandboxStopped || len(got.EnvCiphertext) != 0) {
				t.Fatalf("sandbox after %s = %+v", name, got)
			}
			if len(f.st.removals) != 1 {
				t.Fatalf("recorded removals = %d, want 1", len(f.st.removals))
			}
		})
	}
}

// ctxStore fails writes of a cancelled request, as a database does.
type ctxStore struct{ *memStore }

func (s ctxStore) Org(id string) store.OrgStore { return ctxOrgStore{s.memStore.Org(id)} }

type ctxOrgStore struct{ store.OrgStore }

func (s ctxOrgStore) UpdateSandboxState(ctx context.Context, id string, st core.SandboxStatus, ctr, msg string, at time.Time) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.OrgStore.UpdateSandboxState(ctx, id, st, ctr, msg, at)
}

func (s ctxOrgStore) ClearSandboxSecrets(ctx context.Context, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.OrgStore.ClearSandboxSecrets(ctx, id)
}

func (s ctxOrgStore) DeleteSandbox(ctx context.Context, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.OrgStore.DeleteSandbox(ctx, id)
}

// The node stays connected, so no Hello comes to repeat the removal.
func TestFailedRemovalIsRetriedWithoutReconnect(t *testing.T) {
	f, sbx := volumeFixture(t, core.SandboxIdleStop)
	ctx := context.Background()
	busy := func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		return &agentpb.CommandResult{Error: "volume is in use"}, nil
	}
	f.agents.fail(busy)
	if err := f.mgr.Delete(ctx, "org_a", sbx.ID); err != nil {
		t.Fatal(err)
	}
	for i, step := range []struct {
		wait time.Duration
		fail bool
		want int
	}{{time.Minute, true, 0}, {removalRetry, true, 1}, {time.Minute, false, 0}, {removalRetry, false, 1}, {removalRetry, false, 0}} {
		f.agents.reset()
		if step.fail {
			f.agents.fail(busy)
		}
		f.now = f.now.Add(step.wait)
		f.mgr.RetryRemovals(ctx)
		if d, _ := f.agents.volumeCommands(sbx.ID); d != step.want {
			t.Fatalf("step %d: destroys = %d, want %d", i, d, step.want)
		}
	}
}

// A start that finishes while Hello works through its lists must not be marked stopped from them.
func TestHelloDoesNotStopWhatChangedMeanwhile(t *testing.T) {
	f, sbx := volumeFixture(t, core.SandboxIdleStop)
	ref := core.SandboxRef{ID: sbx.ID, OrgID: "org_a", NodeID: "node_1", ContainerID: sbx.ContainerID, StorageMode: core.SandboxStorageVolume}
	for name, change := range map[string]func(*core.SandboxRef){
		"started":   func(r *core.SandboxRef) { r.Status = core.SandboxStarting },
		"restarted": func(r *core.SandboxRef) { r.Status, r.ContainerID = core.SandboxRunning, "ctr_old" },
	} {
		old := ref
		change(&old)
		f.mgr.stopReconciledSandbox(context.Background(), old, func() { t.Errorf("%s: container was cleaned up", name) }, "missing", f.now)
		if got := f.st.sandboxes[sbx.ID].Status; got != core.SandboxRunning {
			t.Fatalf("%s: status = %s, want running", name, got)
		}
	}
}

// A panel that shuts down while the node stops an expired sandbox leaves nothing for a later sweep.
func TestExpiryOutlivesShutdown(t *testing.T) {
	f := newFixture(t)
	sbx, err := f.mgr.Create(context.Background(), "org_a", "usr_1", CreateInput{
		Template: "debian", StorageMode: core.SandboxStorageVolume, LifecycleMode: core.SandboxLifecycleEphemeral,
		IdleAction: core.SandboxIdleKill, Env: map[string]string{"API_KEY": "secret-value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.mgr.store = ctxStore{f.st}
	ctx, cancel := context.WithCancel(context.Background())
	f.agents.fail(func(context.Context, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
		if got := f.st.sandboxes[sbx.ID]; got.Status != core.SandboxExpired || len(got.EnvCiphertext) != 0 {
			t.Errorf("while the node removes it: status %s, %d secret bytes", got.Status, len(got.EnvCiphertext))
		}
		cancel()
		return nil, context.Canceled
	})
	f.now = f.st.sandboxes[sbx.ID].ExpiresAt.Add(time.Second)
	f.mgr.ReapOnce(ctx)
	if got := f.st.sandboxes[sbx.ID]; got.Status != core.SandboxExpired || len(f.st.removals) != 1 {
		t.Fatalf("after shutdown: %+v, removals %d", got, len(f.st.removals))
	}
}
