package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

type fakeBackup struct {
	fail bool
	got  *agentpb.RunBackup
}

func (f *fakeBackup) Run(_ context.Context, req *agentpb.RunBackup) (*agentpb.BackupResult, error) {
	f.got = req
	if f.fail {
		// a lower layer echoing a credential back must be scrubbed
		return nil, errors.New("pg_dump: auth failed for password " + req.GetDbEnv()["PGPASSWORD"] + " key " + req.GetTarget().GetSecretKey())
	}
	return &agentpb.BackupResult{ObjectKey: req.GetObjectKey(), SizeBytes: 123}, nil
}

func TestDispatchBackup(t *testing.T) {
	for _, fail := range []bool{false, true} {
		s := newSink()
		d := newTestDispatcher(t, &fakeRuntime{}, s)
		fb := &fakeBackup{fail: fail}
		d.backup = fb
		ctx := context.Background()
		d.handle(ctx, ctx, &agentpb.PanelMessage{RequestId: "b1", Cmd: &agentpb.PanelMessage_Backup{Backup: &agentpb.RunBackup{
			ContainerId: "c1", Kind: "postgres", ObjectKey: "org/svc/x.sql.gz",
			DbEnv:  map[string]string{"PGPASSWORD": "hunter2-very-secret"},
			Target: &agentpb.S3Target{Endpoint: "https://s3", Bucket: "b", AccessKey: "AK", SecretKey: "s3-secret-key-value"},
		}}})
		res := s.nextResult(t, "b1")
		if fail {
			if res.GetOk() || strings.Contains(res.GetError(), "hunter2") || strings.Contains(res.GetError(), "s3-secret") || !strings.Contains(res.GetError(), "***") {
				t.Fatalf("error not scrubbed: %q", res.GetError())
			}
			continue
		}
		if !res.GetOk() || res.GetBackup().GetSizeBytes() != 123 || fb.got.GetContainerId() != "c1" {
			t.Fatalf("result = %v", res)
		}
	}
}
