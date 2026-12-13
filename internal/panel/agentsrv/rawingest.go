package agentsrv

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// RawParquetGrant mirrors coldarchive.PresignUploadGrant as a small consumer-owned contract.
type RawParquetGrant struct {
	GrantID        string
	URL            string
	ExpiresAt      time.Time
	UsePanelUpload bool
}

// RawParquetIngester is the consumer-defined interface satisfied by coldarchive.Manager via an
// adapter in cmd/berth-panel (or directly in tests).
type RawParquetIngester interface {
	PresignMicroBatch(ctx context.Context, orgID, orgSlug, dataset, dayUTC string, sizeBytes int64, sha256Hex string) (RawParquetGrant, error)
	CommitPresignedBatch(ctx context.Context, orgID, orgSlug, grantID string) (*core.ColdArchivePartition, error)
	IngestInlineBatch(ctx context.Context, orgID, orgSlug, dataset, dayUTC string, parquetRaw []byte) (*core.ColdArchivePartition, error)
}

// SetRawParquetIngester installs the cold archive raw Parquet micro-batch ingester.
func (s *Server) SetRawParquetIngester(ing RawParquetIngester) {
	s.rawIngestMu.Lock()
	defer s.rawIngestMu.Unlock()
	s.rawIngester = ing
}

// SetEdgeIngestConfigProvider registers a provider consulted on ingress node Hello to push the
// current HLL precision and raw Parquet micro-batch ingest settings.
func (s *Server) SetEdgeIngestConfigProvider(fn func(context.Context) *agentpb.SetEdgeIngestConfig) {
	s.rawIngestMu.Lock()
	defer s.rawIngestMu.Unlock()
	s.edgeIngestCfgFn = fn
}

// EdgeIngestProtoFromTelemetry builds the wire SetEdgeIngestConfig from TelemetryPlatform.
func EdgeIngestProtoFromTelemetry(cfg core.TelemetryPlatform) *agentpb.SetEdgeIngestConfig {
	rawEnabled := cfg.RawIngest.Enabled &&
		cfg.ColdArchive.Mode != core.ColdArchiveModeOff &&
		slices.Contains(cfg.ColdArchive.Datasets, core.ColdDatasetEdgeEvents)
	return &agentpb.SetEdgeIngestConfig{
		HllPrecision:         int32(cfg.EdgeHLLPrecision),
		RawIngestEnabled:     rawEnabled,
		FlushIntervalSeconds: int32(cfg.RawIngest.FlushIntervalSeconds),
		FlushMaxRows:         int32(cfg.RawIngest.FlushMaxRows),
		MaxBufferMb:          int32(cfg.RawIngest.MaxBufferMBPerNode),
	}
}

func (s *Server) pushEdgeIngestConfig(c *conn) {
	s.rawIngestMu.Lock()
	fn := s.edgeIngestCfgFn
	s.rawIngestMu.Unlock()
	if fn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg := fn(ctx)
	if cfg == nil {
		return
	}
	s.sendEdgeIngestConfigToNode(ctx, c.nodeID, cfg)
}

// PushEdgeIngestConfigToAll broadcasts updated HLL precision and raw ingest settings to all
// currently connected ingress nodes (e.g. after PUT /platform/telemetry).
func (s *Server) PushEdgeIngestConfigToAll(ctx context.Context, cfg *agentpb.SetEdgeIngestConfig) {
	if cfg == nil {
		return
	}
	nodes, err := s.st.System().ListNodes(ctx)
	if err != nil {
		s.log.Warn("list nodes for edge ingest config push", "err", err)
		return
	}
	ingressIDs := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if n.Ingress {
			ingressIDs[n.ID] = true
		}
	}
	for _, c := range s.reg.allConns() {
		if !ingressIDs[c.nodeID] {
			continue
		}
		nodeID := c.nodeID
		go func() {
			pctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			s.sendEdgeIngestConfigToNode(pctx, nodeID, cfg)
		}()
	}
}

func (s *Server) sendEdgeIngestConfigToNode(ctx context.Context, nodeID string, cfg *agentpb.SetEdgeIngestConfig) {
	res, err := s.reg.Send(ctx, nodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_EdgeIngestConfig{EdgeIngestConfig: cfg},
	})
	if err == nil && res.GetError() != "" {
		// Older agents that predate SetEdgeIngestConfig reply "unknown command"; log quietly at debug.
		if strings.Contains(res.GetError(), "unknown command") {
			s.log.Debug("node predates edge ingest config command", "node", nodeID)
			return
		}
		err = errors.New(res.GetError())
	}
	if err != nil {
		s.log.Warn("push edge ingest config", "node", nodeID, "err", err)
	}
}

// RequestRawParquetUpload issues a short-lived presigned S3/R2 PUT URL for an authenticated
// ingress node, or instructs it to relay over mTLS when local or encrypted mode is active.
func (s *Server) RequestRawParquetUpload(ctx context.Context, req *agentpb.RawParquetUploadRequest) (*agentpb.RawParquetUploadGrant, error) {
	n, _, err := s.authNode(ctx)
	if err != nil {
		return nil, err
	}
	if !n.Ingress {
		return nil, status.Error(codes.PermissionDenied, "raw parquet upload requires an ingress node")
	}
	s.rawIngestMu.Lock()
	ing := s.rawIngester
	s.rawIngestMu.Unlock()
	if ing == nil {
		return nil, status.Error(codes.Unavailable, "raw parquet ingester unavailable")
	}
	orgID := strings.TrimSpace(req.GetOrgId())
	if orgID == "" {
		return nil, status.Error(codes.InvalidArgument, "org_id is required")
	}
	// Ingress nodes only produce edge-events; never allow them to inject otel-traces or waf-events partitions.
	if req.GetDataset() != core.ColdDatasetEdgeEvents {
		return nil, status.Error(codes.PermissionDenied, "ingress raw parquet upload only accepts edge-events")
	}
	org, err := s.st.Org(orgID).Get(ctx)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, status.Error(codes.NotFound, "organization not found")
		}
		return nil, status.Error(codes.Internal, "load organization failed")
	}

	grant, err := ing.PresignMicroBatch(ctx, org.ID, org.Slug, req.GetDataset(), req.GetDayUtc(), req.GetSizeBytes(), req.GetSha256())
	if err != nil {
		return nil, mapRawIngestErr(err)
	}
	resp := &agentpb.RawParquetUploadGrant{
		GrantId:        grant.GrantID,
		UploadUrl:      grant.URL,
		UsePanelUpload: grant.UsePanelUpload,
	}
	if !grant.ExpiresAt.IsZero() {
		resp.ExpiresUnix = grant.ExpiresAt.Unix()
	}
	return resp, nil
}

// CommitRawParquetUpload verifies and commits a raw Parquet micro-batch uploaded either directly
// to S3/R2 via presigned PUT (grant_id set) or inline over mTLS (parquet_zstd set).
func (s *Server) CommitRawParquetUpload(ctx context.Context, req *agentpb.RawParquetBatch) (*agentpb.RawParquetBatchAck, error) {
	n, _, err := s.authNode(ctx)
	if err != nil {
		return nil, err
	}
	if !n.Ingress {
		return nil, status.Error(codes.PermissionDenied, "raw parquet upload requires an ingress node")
	}
	s.rawIngestMu.Lock()
	ing := s.rawIngester
	s.rawIngestMu.Unlock()
	if ing == nil {
		return nil, status.Error(codes.Unavailable, "raw parquet ingester unavailable")
	}
	orgID := strings.TrimSpace(req.GetOrgId())
	if orgID == "" {
		return nil, status.Error(codes.InvalidArgument, "org_id is required")
	}
	if req.GetDataset() != core.ColdDatasetEdgeEvents {
		return nil, status.Error(codes.PermissionDenied, "ingress raw parquet upload only accepts edge-events")
	}
	org, err := s.st.Org(orgID).Get(ctx)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return nil, status.Error(codes.NotFound, "organization not found")
		}
		return nil, status.Error(codes.Internal, "load organization failed")
	}

	var part *core.ColdArchivePartition
	if gid := strings.TrimSpace(req.GetGrantId()); gid != "" {
		part, err = ing.CommitPresignedBatch(ctx, org.ID, org.Slug, gid)
	} else {
		part, err = ing.IngestInlineBatch(ctx, org.ID, org.Slug, req.GetDataset(), req.GetDayUtc(), req.GetParquetZstd())
	}
	if err != nil {
		return nil, mapRawIngestErr(err)
	}
	return &agentpb.RawParquetBatchAck{
		Part:     part.Part,
		RowCount: part.RowCount,
	}, nil
}

func mapRawIngestErr(err error) error {
	switch {
	case errors.Is(err, core.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, core.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, core.ErrConflict):
		return status.Error(codes.FailedPrecondition, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}
