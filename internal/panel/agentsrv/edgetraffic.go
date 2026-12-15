package agentsrv

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	maxPendingEdgeTrafficBuckets = 8192
	maxEdgeTrafficPastSkew       = 48 * time.Hour
	maxEdgeTrafficFutureSkew     = 2 * time.Hour
	maxEdgeTrafficKeyLen         = 256
	maxEdgeTrafficHostLen        = 128
	maxEdgeTrafficCodeLen        = 16
)

type edgeTrafficAggKey struct {
	nodeID   string
	orgID    string
	svcID    string
	envID    string
	hourUnix int64
}

// addEdgeTraffic folds privacy-preserving hourly edge traffic deltas from one node's
// heartbeat into the in-memory accumulator, isolated by reporting node so non-ingress nodes
// cannot pollute ingress traffic before flushEdgeTraffic verifies node ingress roles.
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
			nodeID:   nodeID,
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
	if raw := d.GetVisitorHll(); len(raw) > 0 {
		if _, ok := core.PrecisionFromHLLLen(len(raw)); ok {
			hll = append([]byte(nil), raw...)
		}
	}
	var nodes []string
	if nodeID != "" {
		nodes = []string{nodeID}
	}
	topPages, extraPages := protoCountsToCore(d.GetTopPages(), core.EdgeTrafficMaxPages, maxEdgeTrafficKeyLen)
	brokenLinks, extraBroken := protoCountsToCore(d.GetBrokenLinks(), core.EdgeTrafficMaxBroken, maxEdgeTrafficKeyLen)
	topRefs, extraRefs := protoCountsToCore(d.GetTopReferrers(), core.EdgeTrafficMaxReferrers, maxEdgeTrafficHostLen)
	statusCodes, extraCodes := protoCountsToCore(d.GetStatusCodes(), core.EdgeTrafficMaxCodes, maxEdgeTrafficCodeLen)
	topProbes, extraProbes := protoCountsToCore(d.GetTopProbes(), core.EdgeTrafficMaxProbes, maxEdgeTrafficKeyLen)
	topAssets, extraAssetReqs, extraAssetBytes := protoAssetsToCore(d.GetTopAssets(), core.EdgeTrafficMaxAssets, maxEdgeTrafficKeyLen)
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
		TopPages:               topPages,
		TopPagesOther:          core.SatAddInt64(clampUint64(d.GetTopPagesOther()), extraPages),
		BrokenLinks:            brokenLinks,
		BrokenLinksOther:       core.SatAddInt64(clampUint64(d.GetBrokenLinksOther()), extraBroken),
		TopReferrers:           topRefs,
		TopReferrersOther:      core.SatAddInt64(clampUint64(d.GetTopReferrersOther()), extraRefs),
		StatusCodes:            statusCodes,
		StatusCodesOther:       core.SatAddInt64(clampUint64(d.GetStatusCodesOther()), extraCodes),
		TopProbes:              topProbes,
		TopProbesOther:         core.SatAddInt64(clampUint64(d.GetTopProbesOther()), extraProbes),
		TopAssets:              topAssets,
		TopAssetsOtherRequests: core.SatAddInt64(clampUint64(d.GetTopAssetsOtherRequests()), extraAssetReqs),
		TopAssetsOtherBytes:    core.SatAddInt64(clampUint64(d.GetTopAssetsOtherBytes()), extraAssetBytes),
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

func sanitizeProtoKey(s string, maxBytes int) string {
	if s == "" {
		return ""
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
	}
	if maxBytes > 0 && len(s) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	return s
}

func protoCountsToCore(in []*agentpb.EdgeTrafficCount, limit, maxKeyLen int) ([]core.EdgeTrafficCount, int64) {
	if len(in) == 0 {
		return nil, 0
	}
	totals := make(map[string]int64, min(len(in), limit))
	for _, it := range in {
		if it == nil || it.GetCount() == 0 {
			continue
		}
		k := sanitizeProtoKey(it.GetKey(), maxKeyLen)
		if k == "" {
			continue
		}
		totals[k] = core.SatAddInt64(totals[k], clampUint64(it.GetCount()))
	}
	return core.TopEdgeTrafficCounts(totals, 0, limit)
}

func protoAssetsToCore(in []*agentpb.EdgeTrafficAsset, limit, maxKeyLen int) ([]core.EdgeTrafficAsset, int64, int64) {
	if len(in) == 0 {
		return nil, 0, 0
	}
	totals := make(map[string]core.EdgeTrafficAsset, min(len(in), limit))
	for _, it := range in {
		if it == nil || (it.GetRequests() == 0 && it.GetBytes() == 0) {
			continue
		}
		p := sanitizeProtoKey(it.GetPath(), maxKeyLen)
		if p == "" {
			continue
		}
		cur := totals[p]
		cur.Path = p
		cur.Requests = core.SatAddInt64(cur.Requests, clampUint64(it.GetRequests()))
		cur.Bytes = core.SatAddInt64(cur.Bytes, clampUint64(it.GetBytes()))
		totals[p] = cur
	}
	return core.TopEdgeTrafficAssets(totals, 0, 0, limit)
}

func (m *metricsAgg) restoreEdgeTraffic(items map[edgeTrafficAggKey]core.EdgeTrafficBucket) {
	if len(items) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.edgeTraffic == nil {
		m.edgeTraffic = map[edgeTrafficAggKey]core.EdgeTrafficBucket{}
	}
	for k, b := range items {
		if cur, ok := m.edgeTraffic[k]; ok {
			m.edgeTraffic[k] = core.MergeEdgeTrafficBucket(cur, b)
		} else if len(m.edgeTraffic) < maxPendingEdgeTrafficBuckets {
			m.edgeTraffic[k] = b
		}
	}
}

// flushEdgeTraffic persists all accumulated ingress edge traffic deltas atomically per
// (org, service, environment), mirroring flushHTTP so one deleted preview environment or
// service never rolls back another service's traffic in the same organization.
func (m *metricsAgg) flushEdgeTraffic(ctx context.Context) error {
	m.mu.Lock()
	if len(m.edgeTraffic) == 0 {
		m.mu.Unlock()
		return nil
	}
	pending := m.edgeTraffic
	m.edgeTraffic = map[edgeTrafficAggKey]core.EdgeTrafficBucket{}
	m.mu.Unlock()

	nodes, err := m.st.System().ListNodes(ctx)
	if err != nil {
		m.restoreEdgeTraffic(pending)
		return err
	}
	ingress := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		ingress[n.ID] = n.Ingress
	}

	type target struct{ org, svc, env string }
	byTarget := map[target]map[int64]core.EdgeTrafficBucket{}
	keysByTarget := map[target]map[edgeTrafficAggKey]core.EdgeTrafficBucket{}
	for k, b := range pending {
		if !ingress[k.nodeID] {
			continue
		}
		t := target{org: b.OrgID, svc: b.ServiceID, env: b.EnvironmentID}
		if byTarget[t] == nil {
			byTarget[t] = map[int64]core.EdgeTrafficBucket{}
			keysByTarget[t] = map[edgeTrafficAggKey]core.EdgeTrafficBucket{}
		}
		if cur, ok := byTarget[t][k.hourUnix]; ok {
			byTarget[t][k.hourUnix] = core.MergeEdgeTrafficBucket(cur, b)
		} else {
			byTarget[t][k.hourUnix] = b
		}
		keysByTarget[t][k] = b
	}

	ts := m.telemetryStore()
	var errs []error
	if ts != nil {
		// Batch all validated (service, environment) targets within the same org into a single
		// SQLite transaction while caching org/service/env lookups across targets and isolating
		// deleted services/environments so they never drop healthy siblings.
		type orgBatch struct {
			targets []target
		}
		byOrg := map[string]*orgBatch{}
		for t := range byTarget {
			ob := byOrg[t.org]
			if ob == nil {
				ob = &orgBatch{}
				byOrg[t.org] = ob
			}
			ob.targets = append(ob.targets, t)
		}
		type svcLookup struct {
			svc *core.Service
			err error
		}
		type envLookup struct {
			env *core.Environment
			err error
		}
		for orgID, ob := range byOrg {
			slug, oerr := m.orgSlug(ctx, orgID)
			if oerr != nil {
				if !errors.Is(oerr, core.ErrNotFound) {
					errs = append(errs, oerr)
					for _, t := range ob.targets {
						m.restoreEdgeTraffic(keysByTarget[t])
					}
				}
				continue
			}
			os := m.st.Org(orgID)
			svcCache := make(map[string]svcLookup, len(ob.targets))
			envCache := make(map[string]envLookup, len(ob.targets))
			var orgBuckets []core.EdgeTrafficBucket
			orgKeys := map[edgeTrafficAggKey]core.EdgeTrafficBucket{}

			for _, t := range ob.targets {
				sl, ok := svcCache[t.svc]
				if !ok {
					svc, serr := os.Service(ctx, t.svc)
					sl = svcLookup{svc: svc, err: serr}
					svcCache[t.svc] = sl
				}
				el, ok := envCache[t.env]
				if !ok {
					env, eerr := os.Environment(ctx, t.env)
					el = envLookup{env: env, err: eerr}
					envCache[t.env] = el
				}
				var verr error
				switch {
				case sl.err != nil:
					verr = sl.err
				case el.err != nil:
					verr = el.err
				case sl.svc.ProjectID != el.env.ProjectID:
					verr = core.ErrNotFound
				}
				if verr != nil {
					if !errors.Is(verr, core.ErrNotFound) {
						errs = append(errs, verr)
						m.restoreEdgeTraffic(keysByTarget[t])
					}
					continue
				}
				for _, b := range byTarget[t] {
					orgBuckets = append(orgBuckets, b)
				}
				for k, b := range keysByTarget[t] {
					orgKeys[k] = b
				}
			}
			if len(orgBuckets) == 0 {
				continue
			}
			sort.Slice(orgBuckets, func(i, j int) bool {
				if orgBuckets[i].ServiceID != orgBuckets[j].ServiceID {
					return orgBuckets[i].ServiceID < orgBuckets[j].ServiceID
				}
				if orgBuckets[i].EnvironmentID != orgBuckets[j].EnvironmentID {
					return orgBuckets[i].EnvironmentID < orgBuckets[j].EnvironmentID
				}
				return orgBuckets[i].Hour.Before(orgBuckets[j].Hour)
			})
			if err := ts.MergeEdgeTraffic(ctx, orgID, slug, orgBuckets); err != nil && !errors.Is(err, core.ErrNotFound) {
				errs = append(errs, err)
				m.restoreEdgeTraffic(orgKeys)
			}
		}
		return errors.Join(errs...)
	}

	for t, byHour := range byTarget {
		buckets := make([]core.EdgeTrafficBucket, 0, len(byHour))
		for _, b := range byHour {
			buckets = append(buckets, b)
		}
		sort.Slice(buckets, func(i, j int) bool { return buckets[i].Hour.Before(buckets[j].Hour) })
		if err := m.st.Org(t.org).MergeEdgeTraffic(ctx, buckets); err != nil && !errors.Is(err, core.ErrNotFound) {
			errs = append(errs, err)
			m.restoreEdgeTraffic(keysByTarget[t])
		}
	}
	return errors.Join(errs...)
}

// PendingEdgeTraffic returns a merged copy of any unflushed hourly traffic buckets from
// verified ingress nodes for a service in [from, to) so live API queries reflect the latest heartbeat.
func (r *Registry) PendingEdgeTraffic(orgID, serviceID, environmentID string, from, to time.Time) []core.EdgeTrafficBucket {
	return r.pendingEdgeTraffic(context.Background(), orgID, map[string]string{serviceID: environmentID}, from, to, true)
}

// PendingEdgeTrafficBatch checks ingress roles once, then snapshots all
// requested service/environment pairs in a single pass over the accumulator.
func (r *Registry) PendingEdgeTrafficBatch(ctx context.Context, orgID string, targets map[string]string, from, to time.Time) []core.EdgeTrafficBucket {
	return r.pendingEdgeTraffic(ctx, orgID, targets, from, to, false)
}

func (r *Registry) pendingEdgeTraffic(ctx context.Context, orgID string, targets map[string]string, from, to time.Time, details bool) []core.EdgeTrafficBucket {
	if r == nil || r.metrics == nil || orgID == "" || len(targets) == 0 || !from.Before(to) {
		return nil
	}
	var ingress map[string]bool
	if r.metrics.st != nil {
		nodes, err := r.metrics.st.System().ListNodes(ctx)
		if err != nil {
			return nil
		}
		ingress = make(map[string]bool, len(nodes))
		for _, n := range nodes {
			ingress[n.ID] = n.Ingress
		}
	}
	fromU := from.UTC().Unix()
	toU := to.UTC().Unix()
	m := r.metrics
	type serviceHour struct {
		service string
		hour    int64
	}
	byHour := map[serviceHour]core.EdgeTrafficBucket{}
	m.mu.Lock()
	for k, b := range m.edgeTraffic {
		if ingress != nil && !ingress[k.nodeID] {
			continue
		}
		if k.orgID == orgID && k.envID != "" && targets[k.svcID] == k.envID && k.hourUnix >= fromU && k.hourUnix < toU {
			key := serviceHour{k.svcID, k.hourUnix}
			if !details {
				// Gallery reads never need paths, hosts or ingress node lists.
				b.TopPages, b.BrokenLinks, b.TopReferrers = nil, nil, nil
				b.StatusCodes, b.TopProbes, b.TopAssets, b.IngressNodes = nil, nil, nil, nil
			}
			if cur, ok := byHour[key]; ok {
				byHour[key] = core.MergeEdgeTrafficBucket(cur, b)
			} else {
				cp := b
				cp.VisitorHLL = append([]byte(nil), b.VisitorHLL...)
				cp.TopPages = append([]core.EdgeTrafficCount(nil), b.TopPages...)
				cp.BrokenLinks = append([]core.EdgeTrafficCount(nil), b.BrokenLinks...)
				cp.TopReferrers = append([]core.EdgeTrafficCount(nil), b.TopReferrers...)
				cp.StatusCodes = append([]core.EdgeTrafficCount(nil), b.StatusCodes...)
				cp.TopProbes = append([]core.EdgeTrafficCount(nil), b.TopProbes...)
				cp.TopAssets = append([]core.EdgeTrafficAsset(nil), b.TopAssets...)
				cp.IngressNodes = append([]string(nil), b.IngressNodes...)
				byHour[key] = cp
			}
		}
	}
	m.mu.Unlock()
	if len(byHour) == 0 {
		return nil
	}
	out := make([]core.EdgeTrafficBucket, 0, len(byHour))
	for _, b := range byHour {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServiceID != out[j].ServiceID {
			return out[i].ServiceID < out[j].ServiceID
		}
		return out[i].Hour.Before(out[j].Hour)
	})
	return out
}
