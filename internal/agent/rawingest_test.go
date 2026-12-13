package agent

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"

	"google.golang.org/grpc"

	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type fakeRawParquetClient struct {
	agentpb.AgentServiceClient
	grant        *agentpb.RawParquetUploadGrant
	lastCommit   *agentpb.RawParquetBatch
	commitCalled int
}

func (c *fakeRawParquetClient) RequestRawParquetUpload(_ context.Context, _ *agentpb.RawParquetUploadRequest, _ ...grpc.CallOption) (*agentpb.RawParquetUploadGrant, error) {
	return c.grant, nil
}

func (c *fakeRawParquetClient) CommitRawParquetUpload(_ context.Context, in *agentpb.RawParquetBatch, _ ...grpc.CallOption) (*agentpb.RawParquetBatchAck, error) {
	c.commitCalled++
	c.lastCommit = in
	return &agentpb.RawParquetBatchAck{Part: "part-0001.parquet", RowCount: 10}, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPanelRawParquetSinkPresignedAndInlinePaths(t *testing.T) {
	ctx := context.Background()
	batch := edge.RawParquetBatch{
		OrgID:      "org_1",
		Dataset:    core.ColdDatasetEdgeEvents,
		DayUTC:     "2026-06-10",
		RowCount:   10,
		SizeBytes:  8,
		SHA256:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ParquetRaw: []byte("PAR1DATA"),
	}

	// 1) Presigned PUT path: uploads directly via HTTP PUT and commits grant_id without sending ParquetZstd over gRPC.
	var putBody []byte
	fc := &fakeRawParquetClient{
		grant: &agentpb.RawParquetUploadGrant{
			GrantId:   "pg_1",
			UploadUrl: "https://r2.example.test/bucket/part-0001.parquet?X-Amz-Signature=sig",
		},
	}
	httpClient := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodPut {
				t.Fatalf("expected PUT, got %s", r.Method)
			}
			putBody, _ = io.ReadAll(r.Body)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(nil))}, nil
		}),
	}
	sink := newPanelRawParquetSink(func() (agentpb.AgentServiceClient, error) { return fc, nil }, nil, httpClient)
	if err := sink.DeliverRawParquetBatch(ctx, batch); err != nil {
		t.Fatalf("presigned delivery failed: %v", err)
	}
	if !bytes.Equal(putBody, batch.ParquetRaw) {
		t.Fatalf("PUT body mismatch: got %q", putBody)
	}
	if fc.commitCalled != 1 || fc.lastCommit.GetGrantId() != "pg_1" || len(fc.lastCommit.GetParquetZstd()) != 0 {
		t.Fatalf("unexpected presigned commit: %+v", fc.lastCommit)
	}

	// 2) Redirect response on presigned PUT MUST fail instead of following redirects.
	redirClient := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTemporaryRedirect,
				Header:     http.Header{"Location": {"https://evil.example.test/steal"}},
				Body:       io.NopCloser(bytes.NewReader(nil)),
			}, nil
		}),
	}
	sinkRedir := newPanelRawParquetSink(func() (agentpb.AgentServiceClient, error) { return fc, nil }, nil, redirClient)
	if err := sinkRedir.DeliverRawParquetBatch(ctx, batch); err == nil {
		t.Fatalf("expected 307 redirect on presigned PUT to fail")
	}

	// Plaintext http:// presigned URL MUST fail when AllowPrivate is false.
	fcHTTP := &fakeRawParquetClient{
		grant: &agentpb.RawParquetUploadGrant{
			GrantId:   "pg_http",
			UploadUrl: "http://insecure.example.test/bucket/part-0001.parquet",
		},
	}
	sinkHTTP := newPanelRawParquetSink(func() (agentpb.AgentServiceClient, error) { return fcHTTP, nil }, nil, httpClient)
	if err := sinkHTTP.DeliverRawParquetBatch(ctx, batch); err == nil {
		t.Fatalf("expected plaintext http presigned PUT to be rejected")
	}

	// 3) Inline panel relay path (local or encrypted mode).
	fc2 := &fakeRawParquetClient{
		grant: &agentpb.RawParquetUploadGrant{UsePanelUpload: true},
	}
	sinkInline := newPanelRawParquetSink(func() (agentpb.AgentServiceClient, error) { return fc2, nil }, nil, httpClient)
	if err := sinkInline.DeliverRawParquetBatch(ctx, batch); err != nil {
		t.Fatalf("inline delivery failed: %v", err)
	}
	if fc2.commitCalled != 1 || fc2.lastCommit.GetGrantId() != "" || !bytes.Equal(fc2.lastCommit.GetParquetZstd(), batch.ParquetRaw) {
		t.Fatalf("unexpected inline commit: %+v", fc2.lastCommit)
	}
}

func TestDispatcherReplaysEdgeIngestConfigOnLateEdgeStart(t *testing.T) {
	d := &dispatcher{}
	res := d.run(context.Background(), "req_cfg", &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_EdgeIngestConfig{
			EdgeIngestConfig: &agentpb.SetEdgeIngestConfig{
				RawIngestEnabled:     true,
				HllPrecision:         14,
				FlushIntervalSeconds: 15,
				FlushMaxRows:         8000,
				MaxBufferMb:          128,
			},
		},
	})
	if !res.GetOk() {
		t.Fatalf("SetEdgeIngestConfig before edge start failed: %+v", res)
	}
	srv := edge.New(edge.Config{Addr: "127.0.0.1:0", NodeID: "node_late"})
	defer srv.StopRawIngest()
	d.edgeStarted(srv)
	if !srv.RawIngestEnabled() {
		t.Fatal("expected late-bound edge server to receive cached SetEdgeIngestConfig")
	}
}
