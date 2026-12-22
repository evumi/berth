package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// pullingRunner never gets past pulling its image, so there is no container a stop could find.
type pullingRunner struct {
	started atomic.Int32
	stops   atomic.Int32
}

func (r *pullingRunner) RunEphemeralRunner(ctx context.Context, _ *agentpb.RunEphemeralRunner, _ docker.RunnerRuntimeOpts) (*agentpb.EphemeralRunnerResult, error) {
	r.started.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (r *pullingRunner) StopEphemeralRunner(context.Context, string, string) error {
	r.stops.Add(1)
	return nil
}

func TestStopReachesARunnerBeforeItsContainer(t *testing.T) {
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	rt := &pullingRunner{}
	d.runnerRt, d.runnerSem = rt, make(chan struct{}, 1)
	ctx := t.Context()
	run := func(id, org, job string) {
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_RunEphemeralRunner{RunEphemeralRunner: &agentpb.RunEphemeralRunner{OrgId: org, JobId: job}}})
	}
	stop := func(id, org, job string) {
		t.Helper()
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_StopEphemeralRunner{StopEphemeralRunner: &agentpb.StopEphemeralRunner{OrgId: org, JobId: job}}})
		if r := s.nextResult(t, id); !r.GetOk() {
			t.Fatalf("stop: %+v", r)
		}
	}
	run("r1", "org_a", "mls_1")
	for deadline := time.Now().Add(5 * time.Second); rt.started.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the runner did not start")
		}
	}
	run("r2", "org_a", "mls_2") // waits for the only slot
	stop("s0", "org_b", "mls_1")
	stop("s2", "org_a", "mls_2")
	if r := s.nextResult(t, "r2"); r.GetOk() {
		t.Fatalf("the waiting runner: %+v", r)
	}
	if n := rt.started.Load(); n != 1 {
		t.Fatalf("%d runners started, want only the first", n)
	}
	stop("s1", "org_a", "mls_1")
	if r := s.nextResult(t, "r1"); r.GetOk() {
		t.Fatalf("the stopped runner: %+v", r)
	}
	// The panel repeats a request it saw no answer to. That must not start the runner after all.
	run("r1", "org_a", "mls_1")
	run("r2", "org_a", "mls_2")
	for _, id := range []string{"r1", "r2"} {
		if r := s.nextResult(t, id); r.GetOk() {
			t.Fatalf("repeated %s: %+v", id, r)
		}
	}
	if n := rt.started.Load(); n != 1 {
		t.Fatalf("a repeated request started the runner again (%d)", n)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		d.streamsMu.Lock()
		n := len(d.streams)
		d.streamsMu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d runners still registered", n)
		}
	}
}
