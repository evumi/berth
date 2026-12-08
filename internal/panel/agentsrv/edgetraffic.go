package agentsrv

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	maxPendingEdgeTrafficBuckets = 8192
	maxEdgeTrafficPastSkew       = 48 * time.Hour
	maxEdgeTrafficFutureSkew     = 2 * time.Hour
)

type edgeTrafficAggKey struct {
	orgID    string
	svcID    string
	envID    string
	hourUnix int64
}

// addEdgeTraffic folds privacy-preserving hourly edge traffic deltas from one ingress node's
// heartbeat into the in-memory accumulator, flushed to durable storage every metrics tick.
func (m *metricsAgg) addEdgeTraffic(nodeID string, received time.Time, es *agentpb.EdgeStatus) {
	if es == nil || len(es.GetTrafficDeltas()) == 0 {
		return
	}
	now := received.UTC()
	minHour := now.Add(-maxEdgeTrafficPastSkew).Truncate(time.Hour).Unix()
	maxHour := now.Add(maxEdgeTrafficFutureSkew).Truncate(time.Hour).Unix()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.edgeTraffic == nil {
		m.edgeTraffic = map[edgeTrafficAggKey]core.EdgeTrafficBucket{}
	}
	for _, d := range es.GetTrafficDeltas() {
		if d == nil || d.GetOrgId() == "" || d.GetServiceId() == "" || d.GetEnvironmentId() == "" {
			continue
		}
		h := d.GetHourUnix()
		if h <= 0 || h%3600 != 0 || h < minHour || h > maxHour {
			continue
		}
		k := edgeTrafficAggKey{
			orgID:    d.GetOrgId(),
			svcID:    d.GetServiceId(),
			envID:    d.GetEnvironmentId(),
			hourUnix: h,
		}
		cur, exists := m.edgeTraffic[k]
		if !exists {
			if len(m.edgeTraffic) >= maxPendingEdgeTrafficBuckets {
				continue
			}
			cur = core.EdgeTrafficBucket{
				OrgID:         k.orgID,
				ServiceID:     k.svcID,
				EnvironmentID: k.envID,
				Hour:          time.Unix(h, 0).UTC(),
			}
		}
		delta := protoTrafficToCore(nodeID, d)
		m.edgeTraffic[k] = core.MergeEdgeTrafficBucket(cur, delta)
	}
}

func protoTrafficToCore(nodeID string, d *agentpb.EdgeTrafficDelta) core.EdgeTrafficBucket {
	var hll []byte
	if raw := d.GetVisitorHll(); len(raw) == core.EdgeTrafficHLLRegisters {
		hll = append([]byte(nil), raw...)
	}
	var nodes []string
	if nodeID != "" {
		nodes = []string{nodeID}
	}
	return core.EdgeTrafficBucket{
		OrgID:                  d.GetOrgId(),
		ServiceID:              d.GetServiceId(),
		EnvironmentID:          d.GetEnvironmentId(),
		Hour:                   time.Unix(d.GetHourUnix(), 0).UTC(),
		Requests:               clampUint64(d.GetRequests()),
		Pages:                  clampUint64(d.GetPages()),
		Errors:                 clampUint64(d.GetErrors()),
		Bytes:                  clampUint64(d.GetBytes()),
		Status2xx:              clampUint64(d.GetStatus_2Xx()),
		Status3xx:              clampUint64(d.GetStatus_3Xx()),
		Status4xx:              clampUint64(d.GetStatus_4Xx()),
		Status5xx:              clampUint64(d.GetStatus_5Xx()),
		APIRequests:            clampUint64(d.GetApiRequests()),
		BotRequests:            clampUint64(d.GetBotRequests()),
		MonitorRequests:        clampUint64(d.GetMonitorRequests()),
		PrefetchRequests:       clampUint64(d.GetPrefetchRequests()),
		AssetRequests:          clampUint64(d.GetAssetRequests()),
		AssetBytes:             clampUint64(d.GetAssetBytes()),
		ProbeRequests:          clampUint64(d.GetProbeRequests()),
		VisitorHLL:             hll,
		TopPages:               protoCountsToCore(d.GetTopPages(), core.EdgeTrafficMaxPages),
		TopPagesOther:          clampUint64(d.GetTopPagesOther()),
		BrokenLinks:            protoCountsToCore(d.GetBrokenLinks(), core.EdgeTrafficMaxBroken),
		BrokenLinksOther:       clampUint64(d.GetBrokenLinksOther()),
		TopReferrers:           protoCountsToCore(d.GetTopReferrers(), core.EdgeTrafficMaxReferrers),
		TopReferrersOther:      clampUint64(d.GetTopReferrersOther()),
		StatusCodes:            protoCountsToCore(d.GetStatusCodes(), core.EdgeTrafficMaxCodes),
		StatusCodesOther:       clampUint64(d.GetStatusCodesOther()),
		TopProbes:              protoCountsToCore(d.GetTopProbes(), core.EdgeTrafficMaxProbes),
		TopProbesOther:         clampUint64(d.GetTopProbesOther()),
		TopAssets:              protoAssetsToCore(d.GetTopAssets(), core.EdgeTrafficMaxAssets),
		TopAssetsOtherRequests: clampUint64(d.GetTopAssetsOtherRequests()),
		TopAssetsOtherBytes:    clampUint64(d.GetTopAssetsOtherBytes()),
		IngressNodes:           nodes,
	}
}

func clampUint64(v uint64) int64 {
	const maxI64 = 1<<63 - 1
	if v > maxI64 {
		return maxI64
	}
	return int64(v)
}

func protoCountsToCore(in []*agentpb.EdgeTrafficCount, limit int) []core.EdgeTrafficCount {
	if len(in) == 0 {
		return nil
	}
	n := min(len(in), limit)
	out := make([]core.EdgeTrafficCount, 0, n)
	for _, it := range in[:n] {
		if it == nil || it.GetKey() == "" || it.GetCount() == 0 {
			continue
		}
		out = append(out, core.EdgeTrafficCount{Key: it.GetKey(), Count: clampUint64(it.GetCount())})
	}
	return out
}

func protoAssetsToCore(in []*agentpb.EdgeTrafficAsset, limit int) []core.EdgeTrafficAsset {
	if len(in) == 0 {
		return nil
	}
	n := min(len(in), limit)
	out := make([]core.EdgeTrafficAsset, 0, n)
	for _, it := range in[:n] {
		if it == nil || it.GetPath() == "" || (it.GetRequests() == 0 && it.GetBytes() == 0) {
			continue
		}
		out = append(out, core.EdgeTrafficAsset{
			Path:     it.GetPath(),
			Requests: clampUint64(it.GetRequests()),
			Bytes:    clampUint64(it.GetBytes()),
		})
	}
	return out
}

// flushEdgeTraffic persists all accumulated edge traffic deltas atomically per org.
func (m *metricsAgg) flushEdgeTraffic(ctx context.Context) error {
	m.mu.Lock()
	if len(m.edgeTraffic) == 0 {
		m.mu.Unlock()
		return nil
	}
	pending := m.edgeTraffic
	m.edgeTraffic = map[edgeTrafficAggKey]core.EdgeTrafficBucket{}
	m.mu.Unlock()

	byOrg := map[string][]core.EdgeTrafficBucket{}
	for _, b := range pending {
		byOrg[b.OrgID] = append(byOrg[b.OrgID], b)
	}
	var errs []error
	for orgID, buckets := range byOrg {
		if err := m.st.Org(orgID).MergeEdgeTraffic(ctx, buckets); err != nil && !errors.Is(err, core.ErrNotFound) {
			errs = append(errs, err)
			// Restore failed org's buckets so transient store errors do not drop traffic.
			m.mu.Lock()
			if m.edgeTraffic == nil {
				m.edgeTraffic = map[edgeTrafficAggKey]core.EdgeTrafficBucket{}
			}
			for _, b := range buckets {
				k := edgeTrafficAggKey{orgID: b.OrgID, svcID: b.ServiceID, envID: b.EnvironmentID, hourUnix: b.Hour.UTC().Unix()}
				if cur, ok := m.edgeTraffic[k]; ok {
					m.edgeTraffic[k] = core.MergeEdgeTrafficBucket(cur, b)
				} else if len(m.edgeTraffic) < maxPendingEdgeTrafficBuckets {
					m.edgeTraffic[k] = b
				}
			}
			m.mu.Unlock()
		}
	}
	return errors.Join(errs...)
}

// PendingEdgeTraffic returns a copy of any unflushed hourly traffic buckets for a service
// in [from, to) so live API queries reflect traffic from the most recent heartbeat.
func (r *Registry) PendingEdgeTraffic(orgID, serviceID, environmentID string, from, to time.Time) []core.EdgeTrafficBucket {
	if r == nil || r.metrics == nil {
		return nil
	}
	fromU := from.UTC().Unix()
	toU := to.UTC().Unix()
	m := r.metrics
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []core.EdgeTrafficBucket
	for k, b := range m.edgeTraffic {
		if k.orgID == orgID && k.svcID == serviceID && k.envID == environmentID && k.hourUnix >= fromU && k.hourUnix < toU {
			cp := b
			cp.VisitorHLL = append([]byte(nil), b.VisitorHLL...)
			cp.TopPages = append([]core.EdgeTrafficCount(nil), b.TopPages...)
			cp.BrokenLinks = append([]core.EdgeTrafficCount(nil), b.BrokenLinks...)
			cp.TopReferrers = append([]core.EdgeTrafficCount(nil), b.TopReferrers...)
			cp.StatusCodes = append([]core.EdgeTrafficCount(nil), b.StatusCodes...)
			cp.TopProbes = append([]core.EdgeTrafficCount(nil), b.TopProbes...)
			cp.TopAssets = append([]core.EdgeTrafficAsset(nil), b.TopAssets...)
			cp.IngressNodes = append([]string(nil), b.IngressNodes...)
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hour.Before(out[j].Hour) })
	return out
}
