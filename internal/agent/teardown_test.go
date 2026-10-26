package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// blockingBuilder blocks until its context ends, like a long BuildKit solve.
type blockingBuilder struct{ started chan struct{} }

func (b blockingBuilder) Build(ctx context.Context, _ *agentpb.Build, log func([]byte)) (*agentpb.BuildResult, error) {
	log([]byte("step 1\n"))
	close(b.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestBuildCancelledByStopStream(t *testing.T) {
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	b := blockingBuilder{started: make(chan struct{})}
	d.builder = b
	ctx := context.Background()
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "b1", Cmd: &agentpb.PanelMessage_Build{Build: &agentpb.Build{Image: "berth/s:d"}}})
	select {
	case <-b.started:
	case <-time.After(5 * time.Second):
		t.Fatal("build did not start")
	}
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "s1", Cmd: &agentpb.PanelMessage_StopStream{StopStream: &agentpb.StopStream{StreamId: "b1"}}})
	r := s.nextResult(t, "b1")
	if r.GetOk() || !strings.Contains(r.GetError(), "cancelled") {
		t.Fatalf("result %+v, want a cancelled build", r)
	}
	if _, eof := s.logs("b1"); !eof {
		t.Fatal("no eof chunk after the cancel")
	}
	// Stopping an unknown or finished stream is a no-op.
	d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "s2", Cmd: &agentpb.PanelMessage_StopStream{StopStream: &agentpb.StopStream{StreamId: "b1"}}})
	if r := s.nextResult(t, "s2"); !r.GetOk() {
		t.Fatalf("stop of a finished stream: %+v", r)
	}
}

// teardownRuntime adds the optional teardown methods to the fake runtime.
type teardownRuntime struct {
	*fakeRuntime
	mu        sync.Mutex
	instances []string
	volumes   []*agentpb.RemoveVolumes
	networks  []*agentpb.RemoveNetwork
	volErr    error
}

func (r *teardownRuntime) RemoveInstance(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.instances = append(r.instances, id)
	return nil
}

func (r *teardownRuntime) RemoveVolumes(_ context.Context, req *agentpb.RemoveVolumes) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.volumes = append(r.volumes, req)
	return []string{"berth-" + req.GetOrgId() + "-" + req.GetServiceId() + "-env_1-data"}, r.volErr
}

func (r *teardownRuntime) RemoveNetwork(_ context.Context, req *agentpb.RemoveNetwork) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.networks = append(r.networks, req)
	return nil
}

func TestTeardownCommands(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		rt     Runtime
		msg    *agentpb.PanelMessage
		wantOK bool
		check  func(t *testing.T, rt Runtime, r *agentpb.CommandResult)
	}{
		{
			name: "remove by instance id", rt: &teardownRuntime{fakeRuntime: &fakeRuntime{}}, wantOK: true,
			msg: &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{InstanceId: "ins_1"}}},
			check: func(t *testing.T, rt Runtime, _ *agentpb.CommandResult) {
				if got := rt.(*teardownRuntime).instances; len(got) != 1 || got[0] != "ins_1" {
					t.Fatalf("RemoveInstance calls %v", got)
				}
			},
		},
		{
			name: "remove by instance id without support", rt: &fakeRuntime{}, wantOK: false,
			msg: &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{InstanceId: "ins_1"}}},
		},
		{
			name: "remove volumes", rt: &teardownRuntime{fakeRuntime: &fakeRuntime{}}, wantOK: true,
			msg: &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveVolumes{RemoveVolumes: &agentpb.RemoveVolumes{OrgId: "org_a", ServiceId: "svc_b"}}},
			check: func(t *testing.T, rt Runtime, r *agentpb.CommandResult) {
				if got := r.GetRemoveVolumes().GetRemoved(); len(got) != 1 || got[0] != "berth-org_a-svc_b-env_1-data" {
					t.Fatalf("removed %v", got)
				}
			},
		},
		{
			name: "volume still in use", rt: &teardownRuntime{fakeRuntime: &fakeRuntime{}, volErr: errors.New("volume x is still in use by a container")}, wantOK: false,
			msg: &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveVolumes{RemoveVolumes: &agentpb.RemoveVolumes{OrgId: "org_a", ServiceId: "svc_b"}}},
			check: func(t *testing.T, _ Runtime, r *agentpb.CommandResult) {
				if !strings.Contains(r.GetError(), "in use") || len(r.GetRemoveVolumes().GetRemoved()) != 1 {
					t.Fatalf("result %+v", r)
				}
			},
		},
		{
			name: "remove volumes without support", rt: &fakeRuntime{}, wantOK: false,
			msg: &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveVolumes{RemoveVolumes: &agentpb.RemoveVolumes{OrgId: "org_a", ServiceId: "svc_b"}}},
		},
		{
			name: "remove network", rt: &teardownRuntime{fakeRuntime: &fakeRuntime{}}, wantOK: true,
			msg: &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RemoveNetwork{RemoveNetwork: &agentpb.RemoveNetwork{OrgId: "org_a", EnvironmentId: "env_c"}}},
			check: func(t *testing.T, rt Runtime, _ *agentpb.CommandResult) {
				if got := rt.(*teardownRuntime).networks; len(got) != 1 || got[0].GetEnvironmentId() != "env_c" {
					t.Fatalf("RemoveNetwork calls %v", got)
				}
			},
		},
	}
	for n, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSink()
			d := newTestDispatcher(t, &fakeRuntime{}, s)
			d.rt = tc.rt
			id := "r" + string(rune('a'+n))
			tc.msg.RequestId = id
			d.handle(ctx, ctx, tc.msg)
			r := s.nextResult(t, id)
			if r.GetOk() != tc.wantOK {
				t.Fatalf("ok = %v, want %v (%s)", r.GetOk(), tc.wantOK, r.GetError())
			}
			if tc.check != nil {
				tc.check(t, tc.rt, r)
			}
		})
	}
}
