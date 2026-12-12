package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

type artifactRuntime struct {
	*fakeSandboxRuntime
	data          []byte
	archive, fail bool
}

func (rt *artifactRuntime) SandboxPublishStatic(_ context.Context, sandboxID, orgID, name string, dst io.Writer) (bool, error) {
	if sandboxID != "sbx_1" || orgID != "org_a" || name != "/home/user/dist" {
		return false, errors.New("unexpected export parameters")
	}
	_, err := dst.Write(rt.data)
	if rt.fail {
		return false, errors.New("sensitive runtime text")
	}
	return rt.archive, err
}

type artifactUploads struct {
	agentpb.AgentServiceClient
	*artifactUploadStream
}

func (a *artifactUploads) UploadStaticBundle(ctx context.Context, _ ...grpc.CallOption) (agentpb.AgentService_UploadStaticBundleClient, error) {
	a.ctx = ctx
	return a.artifactUploadStream, nil
}

type artifactUploadStream struct {
	grpc.ClientStream
	ctx           context.Context
	chunks        []*agentpb.StaticBundleChunk
	failAt        int
	invalidateAck bool
}

func (a *artifactUploadStream) Send(c *agentpb.StaticBundleChunk) error {
	a.chunks = append(a.chunks, proto.Clone(c).(*agentpb.StaticBundleChunk))
	if a.failAt == len(a.chunks) {
		return errors.New("sensitive transport text")
	}
	return nil
}
func (a *artifactUploadStream) CloseAndRecv() (*agentpb.StaticBundleAck, error) {
	ack := &agentpb.StaticBundleAck{Sha256: a.chunks[len(a.chunks)-1].Sha256}
	if a.invalidateAck {
		ack.Sha256 = "wrong"
	}
	return ack, nil
}

func TestSandboxPublishStaticTransport(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		archive, failRuntime, failSender, failAck bool
	}{
		{name: "single file"},
		{name: "archive", archive: true},
		{name: "runtime fails after sending bytes", failRuntime: true},
		{name: "transport fails during upload", failSender: true},
		{name: "mismatched acknowledgement", failAck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &artifactRuntime{fakeSandboxRuntime: newFakeSandboxRuntime(), data: bytes.Repeat([]byte("a"), 2*staticChunkSize+17), archive: tc.archive, fail: tc.failRuntime}
			stream := &artifactUploadStream{invalidateAck: tc.failAck}
			if tc.failSender {
				stream.failAt = 1
			}
			log := slog.New(slog.DiscardHandler)
			d := &dispatcher{log: log, sandboxes: newSandboxManager(log, rt, nil, nil, nil, netguard.Policy{}, nil), staticClient: func() (agentpb.AgentServiceClient, error) { return &artifactUploads{artifactUploadStream: stream}, nil }}
			defer d.sandboxes.Close()
			req := &agentpb.SandboxFileOp{Op: "publish-static", SandboxId: "sbx_1", OrgId: "org_a", Path: "/home/user/dist", Token: "one-time-secret", TransferId: "transfer-1"}
			res := d.execute(context.Background(), "id", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_SandboxFileOp{SandboxFileOp: req}})
			if stream.ctx == nil || stream.ctx.Err() == nil || len(stream.chunks) == 0 {
				t.Fatal("upload stream did not run or did not close")
			}
			last := stream.chunks[len(stream.chunks)-1]
			if tc.failRuntime || tc.failAck || tc.failSender {
				if res.Ok || res.Error == "" || strings.Contains(res.Error, "sensitive") || strings.Contains(res.Error, req.Token) || !tc.failAck && last.Eof {
					t.Fatal("failed upload committed or leaked details")
				}
				return
			}
			if !res.Ok || res.GetSandboxFile() == nil || res.GetSandboxFile().GetArchive() != tc.archive {
				t.Fatalf("publish failed: %q", res.Error)
			}
			var data bytes.Buffer
			for i, chunk := range stream.chunks {
				if i == 0 && (chunk.Token != req.Token || chunk.TransferId != req.TransferId) || i > 0 && (chunk.Token != "" || chunk.TransferId != "") {
					t.Fatalf("unexpected credentials on chunk %d", i)
				}
				if len(chunk.Data) > staticChunkSize || chunk.Eof != (i == len(stream.chunks)-1) {
					t.Errorf("bad chunk %d", i)
				}
				data.Write(chunk.Data)
			}
			if !bytes.Equal(data.Bytes(), rt.data) || last.Sha256 != fmt.Sprintf("%x", sha256.Sum256(rt.data)) {
				t.Fatal("stream content or digest mismatch")
			}
		})
	}
}
