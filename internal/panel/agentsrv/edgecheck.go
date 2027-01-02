package agentsrv

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	// One bucket is an environment's hour as one node counted it.
	maxPendingEdgeCheckBuckets = 8192
	// Far above what a node sees in an hour: a node's numbers are bounded, not trusted.
	maxEdgeCheckCount = 1_000_000_000
)

type edgeCheckAggKey struct {
	nodeID   string
	orgID    string
	envID    string
	hourUnix int64
}

// addEdgeCheck folds the browser check counts of one node's heartbeat into the accumulator. The
// node's ingress role and the environment's owner are checked when they are written.
func (m *metricsAgg) addEdgeCheck(nodeID string, received time.Time, es *agentpb.EdgeStatus) {
	if len(es.GetCheckDeltas()) == 0 {
		return
	}
	now := received.UTC()
	minHour := now.Add(-maxEdgeTrafficPastSkew).Truncate(time.Hour).Unix()
	maxHour := now.Add(maxEdgeTrafficFutureSkew).Truncate(time.Hour).Unix()
	kinds := core.CheckKinds()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.edgeCheck == nil {
		m.edgeCheck = map[edgeCheckAggKey]map[string]int64{}
	}
	for _, d := range es.GetCheckDeltas() {
		h := d.GetHourUnix()
		if d.GetOrgId() == "" || d.GetEnvironmentId() == "" || h <= 0 || h%3600 != 0 || h < minHour || h > maxHour {
			continue
		}
		counts := map[string]int64{}
		for kind, n := range d.GetCounts() {
			if n > 0 && slices.Contains(kinds, kind) {
				counts[kind] = int64(min(n, maxEdgeCheckCount))
			}
		}
		m.mergeEdgeCheck(edgeCheckAggKey{nodeID, d.GetOrgId(), d.GetEnvironmentId(), h}, counts)
	}
}

// mergeEdgeCheck needs m.mu.
func (m *metricsAgg) mergeEdgeCheck(k edgeCheckAggKey, counts map[string]int64) {
	if len(counts) == 0 {
		return
	}
	cur := m.edgeCheck[k]
	if cur == nil {
		if len(m.edgeCheck) >= maxPendingEdgeCheckBuckets {
			return
		}
		cur = map[string]int64{}
		m.edgeCheck[k] = cur
	}
	for kind, n := range counts {
		cur[kind] = min(cur[kind]+n, maxEdgeCheckCount)
	}
}

// flushEdgeCheck writes what ingress nodes counted, one environment at a time so that a deleted
// one does not drop the others. What fails for another reason is kept for the next flush.
func (m *metricsAgg) flushEdgeCheck(ctx context.Context) error {
	m.mu.Lock()
	pending := m.edgeCheck
	m.edgeCheck = nil
	m.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	restore := func(keys []edgeCheckAggKey) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.edgeCheck == nil {
			m.edgeCheck = map[edgeCheckAggKey]map[string]int64{}
		}
		for _, k := range keys {
			m.mergeEdgeCheck(k, pending[k])
		}
	}
	nodes, err := m.st.System().ListNodes(ctx)
	if err != nil {
		all := make([]edgeCheckAggKey, 0, len(pending))
		for k := range pending {
			all = append(all, k)
		}
		restore(all)
		return err
	}
	ingress := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		ingress[n.ID] = n.Ingress
	}
	type target struct{ org, env string }
	byTarget := map[target][]edgeCheckAggKey{}
	for k := range pending {
		if ingress[k.nodeID] {
			t := target{k.orgID, k.envID}
			byTarget[t] = append(byTarget[t], k)
		}
	}
	var errs []error
	for t, keys := range byTarget {
		var counts []core.BrowserCheckCount
		for _, k := range keys {
			for kind, n := range pending[k] {
				counts = append(counts, core.BrowserCheckCount{OrgID: t.org, EnvironmentID: t.env, Hour: time.Unix(k.hourUnix, 0).UTC(), Kind: kind, Count: n})
			}
		}
		if err := m.st.Org(t.org).AddBrowserCheckCounts(ctx, counts); err != nil && !errors.Is(err, core.ErrNotFound) {
			errs = append(errs, err)
			restore(keys)
		}
	}
	return errors.Join(errs...)
}
