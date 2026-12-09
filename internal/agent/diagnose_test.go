package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

type diagRuntime struct {
	*fakeRuntime
	res *agentpb.DiagnoseInstanceResult
	err error
	got *agentpb.DiagnoseInstance
}

func (d *diagRuntime) DiagnoseInstance(_ context.Context, req *agentpb.DiagnoseInstance) (*agentpb.DiagnoseInstanceResult, error) {
	d.got = req
	return d.res, d.err
}

func TestDiagnoseInstanceCommand(t *testing.T) {
	msg := func(id string) *agentpb.PanelMessage {
		return &agentpb.PanelMessage{RequestId: id, Cmd: &agentpb.PanelMessage_DiagnoseInstance{
			DiagnoseInstance: &agentpb.DiagnoseInstance{InstanceId: "ins_1", ContainerId: "c1"}}}
	}
	for _, tc := range []struct {
		name    string
		rt      func(*fakeRuntime) Runtime
		res     *agentpb.DiagnoseInstanceResult
		err     error
		ok      bool
		errPart string
	}{
		{"answer", nil, &agentpb.DiagnoseInstanceResult{State: "running"}, nil, true, ""},
		{"container not here", nil, nil, docker.ErrExecNotFound, false, "not on this node"},
		{"invalid", nil, nil, docker.ErrInvalid, false, "invalid"},
		{"engine failure hides its text", nil, nil, errors.New("dial unix /var/run/docker.sock: secret-path"), false, "could not read"},
		{"runtime without diagnostics", func(f *fakeRuntime) Runtime { return f }, nil, nil, false, "not available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSink()
			fr := &fakeRuntime{}
			dr := &diagRuntime{fakeRuntime: fr, res: tc.res, err: tc.err}
			d := newTestDispatcher(t, fr, s)
			if tc.rt != nil {
				d.rt = tc.rt(fr)
			} else {
				d.rt = dr
			}
			ctx := context.Background()
			d.handle(ctx, ctx, msg("diag-"+tc.name))
			res := s.nextResult(t, "diag-"+tc.name)
			if res.GetOk() != tc.ok {
				t.Fatalf("ok = %v, error %q", res.GetOk(), res.GetError())
			}
			if tc.ok && res.GetDiagnoseInstance().GetState() != "running" {
				t.Fatalf("result %+v", res)
			}
			if tc.errPart != "" && !strings.Contains(res.GetError(), tc.errPart) {
				t.Fatalf("error %q, want %q", res.GetError(), tc.errPart)
			}
			if tc.rt == nil && (dr.got.GetInstanceId() != "ins_1" || dr.got.GetContainerId() != "c1") {
				t.Fatalf("runtime asked %+v", dr.got)
			}
			// fresh data: the retry of a request id runs again, it is not replayed from the cache
			if _, owner := d.cache.begin("diag-" + tc.name); !owner {
				t.Fatal("diagnostics were cached")
			}
		})
	}
}
