package agentsrv

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type fakeRawIngester struct {
	presignCalls int
	commitCalls  int
	inlineCalls  int
	lastOrgSlug  string
	usePanel     bool
}

func (f *fakeRawIngester) PresignMicroBatch(_ context.Context, orgID, orgSlug, dataset, dayUTC string, sizeBytes int64, sha256Hex string) (RawParquetGrant, error) {
	f.presignCalls++
	f.lastOrgSlug = orgSlug
	if f.usePanel {
		return RawParquetGrant{UsePanelUpload: true}, nil
	}
	return RawParquetGrant{
		GrantID:   "pg_test_1",
		URL:       "https://r2.example.test/upload",
		ExpiresAt: time.Now().Add(5 * time.Minute),
	}, nil
}

func (f *fakeRawIngester) CommitPresignedBatch(_ context.Context, orgID, orgSlug, grantID string) (*core.ColdArchivePartition, error) {
	f.commitCalls++
	f.lastOrgSlug = orgSlug
	return &core.ColdArchivePartition{Part: "part-0001.parquet", RowCount: 150}, nil
}

func (f *fakeRawIngester) IngestInlineBatch(_ context.Context, orgID, orgSlug, dataset, dayUTC string, parquetRaw []byte) (*core.ColdArchivePartition, error) {
	f.inlineCalls++
	f.lastOrgSlug = orgSlug
	return &core.ColdArchivePartition{Part: "part-0002.parquet.berth", RowCount: 80}, nil
}

func TestProtoTrafficToCoreSupportsHighPrecisionHLL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lenHLL  int
		wantLen int
	}{
		{"p10", core.EdgeTrafficHLLRegisters, core.EdgeTrafficHLLRegisters},
		{"p12", core.EdgeTrafficHLLRegisters12, core.EdgeTrafficHLLRegisters12},
		{"p14", core.EdgeTrafficHLLRegisters14, core.EdgeTrafficHLLRegisters14},
		{"invalid_len_dropped", 512, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := make([]byte, tc.lenHLL)
			if len(raw) > 0 {
				raw[0] = 5
			}
			b := protoTrafficToCore("node_1", &agentpb.EdgeTrafficDelta{
				OrgId:         "org_1",
				ServiceId:     "svc_1",
				EnvironmentId: "env_1",
				HourUnix:      1700000000 - (1700000000 % 3600),
				VisitorHll:    raw,
			})
			if len(b.VisitorHLL) != tc.wantLen {
				t.Fatalf("VisitorHLL len = %d, want %d", len(b.VisitorHLL), tc.wantLen)
			}
		})
	}
}

func TestRawParquetUploadPermissionsAndOrgResolution(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, Config{})

	// Create an org in the test store so authoritative orgSlug lookup succeeds.
	if err := h.st.System().CreateOrg(ctx, &core.Org{ID: "org_acme", Slug: "acme", Name: "Acme"}, "u_owner", &core.OrgKey{OrgID: "org_acme", WrappedDEK: []byte("k")}); err != nil {
		t.Fatal(err)
	}
	ing := &fakeRawIngester{}
	h.srv.SetRawParquetIngester(ing)

	// 1) Non-ingress worker node MUST be denied.
	workerTok, _, _, err := h.srv.CreateJoinToken(ctx, false, "u_owner")
	if err != nil {
		t.Fatal(err)
	}
	workerNode, err := h.enroll(workerTok)
	if err != nil {
		t.Fatal(err)
	}
	workerClient, closeWorker := dialAgentClient(t, h, workerNode)
	defer closeWorker()

	if _, err := workerClient.RequestRawParquetUpload(ctx, &agentpb.RawParquetUploadRequest{
		OrgId: "org_acme", Dataset: core.ColdDatasetEdgeEvents, DayUtc: "2026-06-10", SizeBytes: 100,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-ingress worker, got %v", err)
	}

	// 2) Authenticated ingress node succeeds for valid org and fails NotFound for unknown org.
	ingressTok, _, _, err := h.srv.CreateJoinToken(ctx, true, "u_owner")
	if err != nil {
		t.Fatal(err)
	}
	ingressNode, err := h.enroll(ingressTok)
	if err != nil {
		t.Fatal(err)
	}
	ingressClient, closeIngress := dialAgentClient(t, h, ingressNode)
	defer closeIngress()

	if _, err := ingressClient.RequestRawParquetUpload(ctx, &agentpb.RawParquetUploadRequest{
		OrgId: "org_acme", Dataset: core.ColdDatasetWAFEvents, DayUtc: "2026-06-10", SizeBytes: 100,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-edge-events dataset from ingress node, got %v", err)
	}

	if _, err := ingressClient.RequestRawParquetUpload(ctx, &agentpb.RawParquetUploadRequest{
		OrgId: "org_unknown", Dataset: core.ColdDatasetEdgeEvents, DayUtc: "2026-06-10", SizeBytes: 100,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for unknown org, got %v", err)
	}

	grant, err := ingressClient.RequestRawParquetUpload(ctx, &agentpb.RawParquetUploadRequest{
		OrgId: "org_acme", Dataset: core.ColdDatasetEdgeEvents, DayUtc: "2026-06-10", SizeBytes: 2048,
	})
	if err != nil {
		t.Fatalf("RequestRawParquetUpload failed: %v", err)
	}
	if grant.GetGrantId() != "pg_test_1" || grant.GetUsePanelUpload() || ing.lastOrgSlug != "acme" {
		t.Fatalf("unexpected grant=%+v orgSlug=%q", grant, ing.lastOrgSlug)
	}

	ack, err := ingressClient.CommitRawParquetUpload(ctx, &agentpb.RawParquetBatch{
		OrgId: "org_acme", Dataset: core.ColdDatasetEdgeEvents, DayUtc: "2026-06-10", GrantId: grant.GetGrantId(),
	})
	if err != nil {
		t.Fatalf("CommitRawParquetUpload(presigned) failed: %v", err)
	}
	if ack.GetPart() != "part-0001.parquet" || ack.GetRowCount() != 150 || ing.commitCalls != 1 {
		t.Fatalf("unexpected presigned ack=%+v commitCalls=%d", ack, ing.commitCalls)
	}

	ack2, err := ingressClient.CommitRawParquetUpload(ctx, &agentpb.RawParquetBatch{
		OrgId: "org_acme", Dataset: core.ColdDatasetEdgeEvents, DayUtc: "2026-06-10", ParquetZstd: []byte("PAR1"),
	})
	if err != nil {
		t.Fatalf("CommitRawParquetUpload(inline) failed: %v", err)
	}
	if ack2.GetPart() != "part-0002.parquet.berth" || ack2.GetRowCount() != 80 || ing.inlineCalls != 1 {
		t.Fatalf("unexpected inline ack=%+v inlineCalls=%d", ack2, ing.inlineCalls)
	}
}
