package otel

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	ingestMetaCacheTTL      = 60 * time.Second
	ingestMetaMissCacheTTL  = 5 * time.Second
	maxSvcProjCacheEntries  = 4096
	maxDepMetaCacheEntries  = 8192
)

type orgSvcCacheKey struct {
	orgID     string
	serviceID string
}

type orgDepCacheKey struct {
	orgID        string
	deploymentID string
}

type cachedProjectID struct {
	projectID string
	expiresAt time.Time
}

type depMeta struct {
	sha         string
	createdAtNS int64
}

type cachedDepMeta struct {
	meta      depMeta
	expiresAt time.Time
}

func (m *Manager) resolveServiceProject(ctx context.Context, os store.OrgStore, orgID, svcID string, now time.Time) string {
	if svcID == "" {
		return ""
	}
	k := orgSvcCacheKey{orgID: orgID, serviceID: svcID}
	m.metaMu.RLock()
	if c, ok := m.svcProjCache[k]; ok && now.Before(c.expiresAt) {
		m.metaMu.RUnlock()
		return c.projectID
	}
	m.metaMu.RUnlock()

	svc, err := os.Service(ctx, svcID)
	var proj string
	ttl := time.Duration(0)
	if err == nil && svc != nil {
		proj = svc.ProjectID
		ttl = ingestMetaCacheTTL
	} else if errors.Is(err, core.ErrNotFound) {
		ttl = ingestMetaMissCacheTTL
	}
	if ttl > 0 {
		m.metaMu.Lock()
		if m.svcProjCache == nil {
			m.svcProjCache = map[orgSvcCacheKey]cachedProjectID{}
		}
		if len(m.svcProjCache) >= maxSvcProjCacheEntries {
			for ck, cv := range m.svcProjCache {
				if !now.Before(cv.expiresAt) {
					delete(m.svcProjCache, ck)
				}
			}
			if len(m.svcProjCache) >= maxSvcProjCacheEntries {
				clear(m.svcProjCache)
			}
		}
		m.svcProjCache[k] = cachedProjectID{projectID: proj, expiresAt: now.Add(ttl)}
		m.metaMu.Unlock()
	}
	return proj
}

func (m *Manager) resolveDeploymentMeta(ctx context.Context, os store.OrgStore, orgID, depID string, now time.Time) depMeta {
	if depID == "" {
		return depMeta{}
	}
	k := orgDepCacheKey{orgID: orgID, deploymentID: depID}
	m.metaMu.RLock()
	if c, ok := m.depMetaCache[k]; ok && now.Before(c.expiresAt) {
		m.metaMu.RUnlock()
		return c.meta
	}
	m.metaMu.RUnlock()

	var dm depMeta
	dep, err := os.Deployment(ctx, depID)
	ttl := time.Duration(0)
	if err == nil && dep != nil {
		dm.sha = dep.CommitSHA
		if !dep.CreatedAt.IsZero() {
			dm.createdAtNS = dep.CreatedAt.UTC().UnixNano()
		}
		ttl = ingestMetaCacheTTL
	} else if errors.Is(err, core.ErrNotFound) {
		ttl = ingestMetaMissCacheTTL
	}
	if ttl > 0 {
		m.metaMu.Lock()
		if m.depMetaCache == nil {
			m.depMetaCache = map[orgDepCacheKey]cachedDepMeta{}
		}
		if len(m.depMetaCache) >= maxDepMetaCacheEntries {
			for ck, cv := range m.depMetaCache {
				if !now.Before(cv.expiresAt) {
					delete(m.depMetaCache, ck)
				}
			}
			if len(m.depMetaCache) >= maxDepMetaCacheEntries {
				clear(m.depMetaCache)
			}
		}
		m.depMetaCache[k] = cachedDepMeta{meta: dm, expiresAt: now.Add(ttl)}
		m.metaMu.Unlock()
	}
	return dm
}

var safeSlugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var hexTraceRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

func validOrgSlug(slug string) bool {
	return safeSlugRE.MatchString(slug)
}

func validTraceID(id string) bool {
	return hexTraceRE.MatchString(id)
}

type orgPruneReq struct {
	orgID   string
	orgSlug string
}

type orgDiskUsageStore interface {
	DiskUsageBytes(orgID, orgSlug string) (int64, error)
}

func (m *Manager) orgDiskUsageBytes(ctx context.Context, orgID, orgSlug string, maxBytes int64, retentionDays int) (int64, error) {
	if du, ok := m.cfg.Telemetry.(orgDiskUsageStore); ok {
		return du.DiskUsageBytes(orgID, orgSlug)
	}
	usage, err := m.cfg.Telemetry.OrgUsage(ctx, orgID, orgSlug, maxBytes, retentionDays)
	if err != nil {
		return 0, err
	}
	return usage.TotalBytes, nil
}

// HandleBatch ingests one compressed telemetry batch from a node agent and returns an ack.
// It enforces a 4 MiB decompressed payload cap, a clock-skew guard (+5m / -retention_days),
// canonical org-slug resolution from the store (never trusting batch-supplied slugs), and
// triggers async pruning or backpressure when an org approaches its storage ceiling.
func (m *Manager) HandleBatch(ctx context.Context, nodeID string, batch *agentpb.OtelTelemetryBatch) *agentpb.OtelBatchAck {
	if batch == nil {
		return &agentpb.OtelBatchAck{Accepted: true}
	}
	batchID := strings.TrimSpace(batch.GetBatchId())
	if batchID == "" {
		return &agentpb.OtelBatchAck{Accepted: true}
	}
	payload := batch.GetGzipPayload()
	if len(payload) == 0 {
		return &agentpb.OtelBatchAck{BatchId: batchID, Accepted: true}
	}

	raw, err := gunzipLimited(payload, maxDecompressedBatchBytes)
	if err != nil {
		m.cfg.Log.Warn("otel batch rejected: decompression failed or exceeded 4 MiB limit", "node", nodeID, "batch", batchID, "err", err)
		return &agentpb.OtelBatchAck{BatchId: batchID, Accepted: true}
	}

	var wire otelwire.UplinkBatch
	if err := json.Unmarshal(raw, &wire); err != nil {
		m.cfg.Log.Warn("otel batch rejected: invalid JSON payload", "node", nodeID, "batch", batchID, "err", err)
		return &agentpb.OtelBatchAck{BatchId: batchID, Accepted: true}
	}

	if m.cfg.Telemetry == nil || m.cfg.Store == nil {
		return &agentpb.OtelBatchAck{BatchId: batchID, Accepted: true}
	}

	settings, err := m.Settings(ctx)
	if err != nil {
		settings = core.DefaultOTelPlatform()
	}
	retentionDays := settings.RetentionDays
	if retentionDays <= 0 {
		retentionDays = core.OTelDefaultRetainDay
	}
	maxBytes := int64(settings.MaxStorageMBPerOrg) << 20
	if maxBytes <= 0 {
		maxBytes = int64(core.OTelDefaultMaxMB) << 20
	}

	now := m.now()
	maxFuture := now.Add(clockSkewFutureGrace)
	minPast := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)

	type orgData struct {
		buckets []otelwire.REDBucket
		traces  []otelwire.TraceBundle
	}
	byOrg := map[string]*orgData{}
	getOrg := func(orgID string) *orgData {
		d := byOrg[orgID]
		if d == nil {
			d = &orgData{}
			byOrg[orgID] = d
		}
		return d
	}

	var droppedSkew int
	for _, b := range wire.REDBuckets {
		if b.OrgID == "" || b.ServiceID == "" || b.EnvironmentID == "" || b.BucketUnix <= 0 {
			droppedSkew++
			continue
		}
		t := time.Unix(b.BucketUnix, 0).UTC()
		if t.After(maxFuture) || t.Before(minPast) {
			droppedSkew++
			continue
		}
		d := getOrg(b.OrgID)
		d.buckets = append(d.buckets, b)
	}
	for _, tr := range wire.Traces {
		tr.TraceID = strings.ToLower(strings.TrimSpace(tr.TraceID))
		if tr.OrgID == "" || tr.ServiceID == "" || tr.EnvironmentID == "" || !validTraceID(tr.TraceID) || tr.StartedAtNS <= 0 {
			droppedSkew++
			continue
		}
		t := time.Unix(0, tr.StartedAtNS).UTC()
		if t.After(maxFuture) || t.Before(minPast) {
			droppedSkew++
			continue
		}
		d := getOrg(tr.OrgID)
		d.traces = append(d.traces, tr)
	}
	if droppedSkew > 0 {
		m.cfg.Log.Debug("otel batch dropped skewed or invalid records", "node", nodeID, "batch", batchID, "dropped", droppedSkew)
	}

	var anyErr bool
	var throttleMS int32
	var capDropped uint64
	for orgID, data := range byOrg {
		org, err := m.cfg.Store.Org(orgID).Get(ctx)
		if err != nil {
			// Unknown or deleted org: drop silently rather than retrying forever.
			continue
		}
		if !validOrgSlug(org.Slug) {
			m.cfg.Log.Warn("otel batch skipped org with unsafe slug", "org", orgID)
			continue
		}
		if totalBytes, uerr := m.orgDiskUsageBytes(ctx, orgID, org.Slug, maxBytes, retentionDays); uerr == nil && totalBytes >= maxBytes {
			// Drop only the over-cap org's traces and trigger async FIFO prune so one noisy
			// org never pauses the shared node uplink for other organizations. RED buckets are
			// tiny and are what dashboards and alerts read, so they are always kept.
			m.schedulePrune(orgID, org.Slug)
			m.cfg.Log.Debug("otel batch dropped traces of org over storage cap", "node", nodeID, "org", orgID, "traces", len(data.traces), "bytes", totalBytes, "max_bytes", maxBytes)
			capDropped += uint64(len(data.traces))
			data.traces = nil
			if len(data.buckets) == 0 {
				continue
			}
		}
		// Never trust batch-supplied OrgSlug, ProjectID, CommitSHA, or DeploymentCreatedAtNS;
		// resolve authoritatively via org-scoped store with bounded org-scoped caching.
		os := m.cfg.Store.Org(orgID)
		svcProjects := map[string]string{}
		depCache := map[string]depMeta{}
		resolveProject := func(svcID string) string {
			if svcID == "" {
				return ""
			}
			if p, ok := svcProjects[svcID]; ok {
				return p
			}
			p := m.resolveServiceProject(ctx, os, orgID, svcID, now)
			svcProjects[svcID] = p
			return p
		}
		resolveDep := func(depID string) depMeta {
			if depID == "" {
				return depMeta{}
			}
			if dm, ok := depCache[depID]; ok {
				return dm
			}
			dm := m.resolveDeploymentMeta(ctx, os, orgID, depID, now)
			depCache[depID] = dm
			return dm
		}

		for i := range data.buckets {
			data.buckets[i].OrgSlug = org.Slug
		}
		for i := range data.traces {
			tr := &data.traces[i]
			tr.OrgSlug = org.Slug
			tr.ProjectID = resolveProject(tr.ServiceID)
			trDep := resolveDep(tr.DeploymentID)
			tr.CommitSHA = trDep.sha
			tr.DeploymentCreatedAtNS = trDep.createdAtNS
			for j := range tr.Spans {
				sp := &tr.Spans[j]
				svcID := sp.ServiceID
				if svcID == "" {
					svcID = tr.ServiceID
				}
				sp.ProjectID = resolveProject(svcID)
				depID := sp.DeploymentID
				if depID == "" && svcID == tr.ServiceID {
					depID = tr.DeploymentID
				}
				spDep := resolveDep(depID)
				sp.CommitSHA = spDep.sha
				sp.DeploymentCreatedAtNS = spDep.createdAtNS
			}
		}
		_, err = m.cfg.Telemetry.IngestBatch(ctx, orgID, org.Slug, batchID, data.buckets, data.traces, now)
		if err != nil {
			m.cfg.Log.Warn("otel batch persist failed", "node", nodeID, "org", orgID, "batch", batchID, "err", err)
			anyErr = true
			if throttleMS < 10000 {
				throttleMS = 10000
			}
			continue
		}
		if totalBytes, uerr := m.orgDiskUsageBytes(ctx, orgID, org.Slug, maxBytes, retentionDays); uerr == nil {
			if totalBytes >= maxBytes*9/10 {
				m.schedulePrune(orgID, org.Slug)
			}
		}
	}

	// A rejected batch comes again; count its dropped traces only once.
	if !anyErr && capDropped > 0 {
		m.mu.Lock()
		m.capDropped[nodeID] += capDropped
		m.mu.Unlock()
	}

	return &agentpb.OtelBatchAck{
		BatchId:    batchID,
		Accepted:   !anyErr,
		ThrottleMs: throttleMS,
	}
}

func gunzipLimited(compressed []byte, limit int64) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	data, err := io.ReadAll(io.LimitReader(zr, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, io.ErrShortBuffer
	}
	return data, nil
}
