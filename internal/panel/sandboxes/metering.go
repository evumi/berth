package sandboxes

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	defaultMeteringInterval = 60 * time.Second
	maxSliceDurationSeconds = 3600 // cap single settlement slice so clock jumps cannot fabricate giant bills
	meteringBatchSize       = 64   // bound per-org lock & tx batch size during SettleOnce
)

type pendingSandboxDelta struct {
	execCount   int64
	dataRxBytes int64
	dataTxBytes int64
}

type meteringState struct {
	mu           sync.Mutex
	deltas       map[string]pendingSandboxDelta
	prevNetRx    map[string]int64
	prevNetTx    map[string]int64
	lastPruneDay string
}

// RecordUsageDeltas ingests direct data-plane counters reported on agent Heartbeats and
// refreshes sandbox idle activity timestamps when direct traffic occurred.
func (m *Manager) RecordUsageDeltas(ctx context.Context, nodeID string, deltas []*agentpb.SandboxUsageDelta) {
	if m == nil || len(deltas) == 0 {
		return
	}
	now := m.now()
	m.meter.mu.Lock()
	if m.meter.deltas == nil {
		m.meter.deltas = map[string]pendingSandboxDelta{}
	}
	var activeAt map[string]time.Time
	for _, d := range deltas {
		id := d.GetSandboxId()
		if id == "" {
			continue
		}
		cur := m.meter.deltas[id]
		if d.GetExecCount() > 0 {
			cur.execCount += d.GetExecCount()
		}
		if d.GetDataRxBytes() > 0 {
			cur.dataRxBytes += d.GetDataRxBytes()
		}
		if d.GetDataTxBytes() > 0 {
			cur.dataTxBytes += d.GetDataTxBytes()
		}
		m.meter.deltas[id] = cur
		if d.GetLastActivityUnix() > 0 {
			at := time.Unix(d.GetLastActivityUnix(), 0).UTC()
			if at.After(now.Add(time.Minute)) {
				at = now
			}
			if activeAt == nil {
				activeAt = map[string]time.Time{}
			}
			if prev, ok := activeAt[id]; !ok || at.After(prev) {
				activeAt[id] = at
			}
		}
	}
	m.meter.mu.Unlock()

	if len(activeAt) == 0 || m.store == nil {
		return
	}
	refs, err := m.store.System().ActiveSandboxesByNode(ctx, nodeID)
	if err != nil {
		return
	}
	for _, ref := range refs {
		if at, ok := activeAt[ref.ID]; ok {
			_, _ = m.store.Org(ref.OrgID).TouchSandbox(ctx, ref.ID, at, time.Time{}, 0)
		}
	}
}

func (m *Manager) takePendingDelta(sandboxID string) pendingSandboxDelta {
	m.meter.mu.Lock()
	defer m.meter.mu.Unlock()
	d := m.meter.deltas[sandboxID]
	delete(m.meter.deltas, sandboxID)
	return d
}

func (m *Manager) requeuePendingDelta(sandboxID string, d pendingSandboxDelta) {
	if sandboxID == "" || (d.execCount == 0 && d.dataRxBytes == 0 && d.dataTxBytes == 0) {
		return
	}
	m.meter.mu.Lock()
	if m.meter.deltas == nil {
		m.meter.deltas = map[string]pendingSandboxDelta{}
	}
	cur := m.meter.deltas[sandboxID]
	cur.execCount += d.execCount
	cur.dataRxBytes += d.dataRxBytes
	cur.dataTxBytes += d.dataTxBytes
	m.meter.deltas[sandboxID] = cur
	m.meter.mu.Unlock()
}

func (m *Manager) forgetMeteringState(sandboxID string) {
	if m == nil || sandboxID == "" {
		return
	}
	prefix := sandboxID + ":"
	m.meter.mu.Lock()
	delete(m.meter.deltas, sandboxID)
	for k := range m.meter.prevNetRx {
		if k == sandboxID || len(k) > len(prefix) && k[:len(prefix)] == prefix {
			delete(m.meter.prevNetRx, k)
		}
	}
	for k := range m.meter.prevNetTx {
		if k == sandboxID || len(k) > len(prefix) && k[:len(prefix)] == prefix {
			delete(m.meter.prevNetTx, k)
		}
	}
	m.meter.mu.Unlock()
}

// RecordPanelExecDelta counts an exec run through the Panel control-plane fallback path.
func (m *Manager) RecordPanelExecDelta(sandboxID string) {
	if m == nil || sandboxID == "" {
		return
	}
	m.meter.mu.Lock()
	if m.meter.deltas == nil {
		m.meter.deltas = map[string]pendingSandboxDelta{}
	}
	cur := m.meter.deltas[sandboxID]
	cur.execCount++
	m.meter.deltas[sandboxID] = cur
	m.meter.mu.Unlock()
}

// RunMetering settles immutable sandbox usage slices every 60 seconds until ctx ends.
func (m *Manager) RunMetering(ctx context.Context) {
	tick := time.NewTicker(defaultMeteringInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.SettleOnce(ctx)
		}
	}
}

// SettleOnce runs one metering settlement sweep across all running, paused, and volume-backed sandboxes.
func (m *Manager) SettleOnce(ctx context.Context) {
	if m == nil || m.store == nil {
		return
	}
	now := m.now().UTC().Truncate(time.Second)
	list, err := m.store.System().MeterableSandboxes(ctx)
	if err != nil {
		m.log.Warn("metering: list meterable sandboxes", "err", err)
		return
	}
	// Group by org so each org settles in its own isolated transaction(s) and one failing
	// org/sandbox cannot roll back billing slices for any other org.
	var orgOrder []string
	byOrg := make(map[string][]string)
	for i := range list {
		orgID, id := list[i].OrgID, list[i].ID
		if orgID == "" || id == "" {
			continue
		}
		if _, seen := byOrg[orgID]; !seen {
			orgOrder = append(orgOrder, orgID)
		}
		byOrg[orgID] = append(byOrg[orgID], id)
	}
	for _, orgID := range orgOrder {
		ids := byOrg[orgID]
		slices.Sort(ids)
		ids = slices.Compact(ids)
		for start := 0; start < len(ids); start += meteringBatchSize {
			end := min(start+meteringBatchSize, len(ids))
			m.settleOrgBatch(ctx, orgID, ids[start:end], now)
		}
	}
	today := now.Format("2006-01-02")
	m.meter.mu.Lock()
	shouldPrune := m.meter.lastPruneDay != today
	if shouldPrune {
		m.meter.lastPruneDay = today
	}
	m.meter.mu.Unlock()
	if shouldPrune {
		cutoff := now.Add(-time.Duration(core.SandboxUsageSliceRetentionDays) * 24 * time.Hour)
		if _, err := m.store.System().PruneOldSandboxUsageSlices(ctx, cutoff); err != nil {
			m.log.Warn("metering: prune old usage slices", "err", err)
		}
	}
}

func isMeterable(sbx *core.Sandbox) bool {
	if sbx == nil {
		return false
	}
	switch sbx.Status {
	case core.SandboxRunning, core.SandboxPaused, core.SandboxPausing:
		return true
	case core.SandboxStopped:
		return sbx.StorageMode == core.SandboxStorageVolume
	default:
		return false
	}
}

// settleOrgBatch serializes against lifecycle transitions (Stop/Pause/Delete) by acquiring
// per-sandbox locks in ascending ID order, re-reading fresh sandbox state before taking any
// pending deltas, and committing the org's batch with per-sandbox fallback on tx failure.
func (m *Manager) settleOrgBatch(ctx context.Context, orgID string, sortedIDs []string, now time.Time) {
	unlocks := make([]func(), 0, len(sortedIDs))
	for _, id := range sortedIDs {
		unlocks = append(unlocks, m.lockSandbox(id))
	}
	defer func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}()

	os := m.store.Org(orgID)
	pending := make([]preparedSettlement, 0, len(sortedIDs))
	for _, id := range sortedIDs {
		fresh, err := os.Sandbox(ctx, id)
		if err != nil {
			if !errors.Is(err, core.ErrNotFound) {
				m.log.Warn("metering: reload sandbox", "org", orgID, "sandbox", id, "err", err)
			}
			continue
		}
		if !isMeterable(fresh) {
			continue
		}
		if ps, ok := m.prepareSettlement(fresh, now); ok {
			pending = append(pending, ps)
		}
	}
	if len(pending) == 0 {
		return
	}
	if len(pending) == 1 {
		m.commitSingleSettlement(ctx, &pending[0], now)
		return
	}
	inserted := make([]bool, len(pending))
	err := m.store.Tx(ctx, func(tx store.Store) error {
		txOrg := tx.Org(orgID)
		for i := range pending {
			ps := &pending[i]
			ok, err := txOrg.InsertSandboxUsageSlice(ctx, ps.slice)
			if err != nil {
				return err
			}
			inserted[i] = ok
			if ok {
				if err := txOrg.UpdateSandboxMeteredAt(ctx, ps.sandboxID, now); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		m.log.Warn("metering: org batch settle failed, retrying per sandbox", "org", orgID, "count", len(pending), "err", err)
		for i := range pending {
			m.commitSingleSettlement(ctx, &pending[i], now)
		}
		return
	}
	for i := range pending {
		ps := &pending[i]
		if !inserted[i] {
			m.requeuePendingDelta(ps.sandboxID, ps.delta)
			continue
		}
		if ps.commitNet {
			m.commitNetBaseline(ps.netKey, ps.nextNetRx, ps.nextNetTx)
		}
	}
}

type preparedSettlement struct {
	orgID     string
	sandboxID string
	slice     *core.SandboxUsageSlice
	delta     pendingSandboxDelta
	commitNet bool
	netKey    string
	nextNetRx int64
	nextNetTx int64
}

func (m *Manager) commitNetBaseline(netKey string, rx, tx int64) {
	m.meter.mu.Lock()
	if m.meter.prevNetRx == nil {
		m.meter.prevNetRx = map[string]int64{}
		m.meter.prevNetTx = map[string]int64{}
	}
	m.meter.prevNetRx[netKey] = rx
	m.meter.prevNetTx[netKey] = tx
	m.meter.mu.Unlock()
}

func (m *Manager) prepareSettlement(sbx *core.Sandbox, now time.Time) (preparedSettlement, bool) {
	if m == nil || m.store == nil || sbx == nil || sbx.ID == "" || sbx.OrgID == "" {
		return preparedSettlement{}, false
	}
	now = now.UTC().Truncate(time.Second)
	winStart := sbx.LastMeteredAt
	if winStart.IsZero() {
		winStart = sbx.CreatedAt
	}
	winStart = winStart.UTC().Truncate(time.Second)
	if winStart.IsZero() || !now.After(winStart) {
		return preparedSettlement{}, false
	}
	durSec := int64(now.Sub(winStart).Seconds())
	if durSec <= 0 {
		return preparedSettlement{}, false
	}
	if durSec > maxSliceDurationSeconds {
		durSec = maxSliceDurationSeconds
		winStart = now.Add(-time.Duration(durSec) * time.Second)
	}

	var vcpuSec, cpuCoreSec, memGiBSec, storageGiBSec float64
	var netRxDelta, netTxDelta int64
	var netKey string
	var commitNet bool
	var nextNetRx, nextNetTx int64

	switch sbx.Status {
	case core.SandboxRunning, core.SandboxCreating, core.SandboxStarting, core.SandboxResuming:
		vcpuSec = (float64(sbx.CPUMilli) / 1000.0) * float64(durSec)
		memGiBSec = (float64(sbx.MemoryMB) / 1024.0) * float64(durSec)
		if sbx.StorageMode == core.SandboxStorageVolume {
			storageGiBSec = (float64(sbx.DiskMB) / 1024.0) * float64(durSec)
		}
		if src, ok := m.agents.(sandboxUsageSource); ok && sbx.NodeID != "" {
			if u, found := src.SandboxUsage(sbx.NodeID, sbx.ID); found {
				cpuCoreSec = (float64(u.CPUMilli) / 1000.0) * float64(durSec)
				netKey = sbx.ID + ":" + sbx.ContainerID
				m.meter.mu.Lock()
				if prevRx, ok := m.meter.prevNetRx[netKey]; ok {
					if u.NetRxBytes >= prevRx {
						netRxDelta = u.NetRxBytes - prevRx
					} else if u.NetRxBytes > 0 {
						netRxDelta = u.NetRxBytes
					}
				} else if sbx.LastMeteredAt.IsZero() && u.NetRxBytes > 0 {
					// First slice for a newly created container: count initial traffic from zero.
					// If LastMeteredAt is already set, panel restarted while the container survived;
					// seed the baseline without re-billing previously accounted cumulative bytes.
					netRxDelta = u.NetRxBytes
				}
				if prevTx, ok := m.meter.prevNetTx[netKey]; ok {
					if u.NetTxBytes >= prevTx {
						netTxDelta = u.NetTxBytes - prevTx
					} else if u.NetTxBytes > 0 {
						netTxDelta = u.NetTxBytes
					}
				} else if sbx.LastMeteredAt.IsZero() && u.NetTxBytes > 0 {
					netTxDelta = u.NetTxBytes
				}
				m.meter.mu.Unlock()
				commitNet = true
				nextNetRx = u.NetRxBytes
				nextNetTx = u.NetTxBytes
			}
		}
	case core.SandboxPaused, core.SandboxPausing:
		// Zero active vCPU/RAM billing while paused; bill only retained volume + checkpoint storage.
		var storageMB float64
		if sbx.StorageMode == core.SandboxStorageVolume {
			storageMB += float64(sbx.DiskMB)
		}
		if sbx.CheckpointSizeBytes > 0 {
			storageMB += float64(sbx.CheckpointSizeBytes) / (1024.0 * 1024.0)
		}
		storageGiBSec = (storageMB / 1024.0) * float64(durSec)
	case core.SandboxStopped:
		if sbx.StorageMode != core.SandboxStorageVolume {
			return preparedSettlement{}, false
		}
		storageGiBSec = (float64(sbx.DiskMB) / 1024.0) * float64(durSec)
	default:
		return preparedSettlement{}, false
	}

	delta := m.takePendingDelta(sbx.ID)
	slice := &core.SandboxUsageSlice{
		OrgID:             sbx.OrgID,
		ProjectID:         sbx.ProjectID,
		SandboxID:         sbx.ID,
		ExternalUserID:    sbx.ExternalUserID,
		Template:          sbx.Template,
		NodeID:            sbx.NodeID,
		State:             sbx.Status,
		StorageMode:       sbx.StorageMode,
		CPUMilli:          sbx.CPUMilli,
		MemoryMB:          sbx.MemoryMB,
		DiskMB:            sbx.DiskMB,
		WindowStart:       winStart,
		DurationSeconds:   durSec,
		VCPUSeconds:       vcpuSec,
		CPUCoreSeconds:    cpuCoreSec,
		MemoryGiBSeconds:  memGiBSec,
		StorageGiBSeconds: storageGiBSec,
		NetRxBytes:        netRxDelta,
		NetTxBytes:        netTxDelta,
		DataRxBytes:       delta.dataRxBytes,
		DataTxBytes:       delta.dataTxBytes,
		ExecCount:         delta.execCount,
	}
	return preparedSettlement{
		orgID:     sbx.OrgID,
		sandboxID: sbx.ID,
		slice:     slice,
		delta:     delta,
		commitNet: commitNet,
		netKey:    netKey,
		nextNetRx: nextNetRx,
		nextNetTx: nextNetTx,
	}, true
}

func (m *Manager) settleSandboxNow(ctx context.Context, sbx *core.Sandbox, now time.Time) {
	now = now.UTC().Truncate(time.Second)
	ps, ok := m.prepareSettlement(sbx, now)
	if !ok {
		return
	}
	m.commitSingleSettlement(ctx, &ps, now)
}

func (m *Manager) commitSingleSettlement(ctx context.Context, ps *preparedSettlement, now time.Time) {
	var inserted bool
	err := m.store.Tx(ctx, func(tx store.Store) error {
		os := tx.Org(ps.orgID)
		var err error
		inserted, err = os.InsertSandboxUsageSlice(ctx, ps.slice)
		if err != nil || !inserted {
			return err
		}
		return os.UpdateSandboxMeteredAt(ctx, ps.sandboxID, now)
	})
	if err != nil {
		m.requeuePendingDelta(ps.sandboxID, ps.delta)
		m.log.Warn("metering: insert sandbox usage slice", "sandbox", ps.sandboxID, "err", err)
		return
	}
	if !inserted {
		m.requeuePendingDelta(ps.sandboxID, ps.delta)
		return
	}
	if ps.commitNet {
		m.commitNetBaseline(ps.netKey, ps.nextNetRx, ps.nextNetTx)
	}
}

// initNetBaselineZero initializes the in-memory network counter baseline to zero for a newly
// started container so its first usage slice counts initial bytes even when LastMeteredAt is set.
func (m *Manager) initNetBaselineZero(sandboxID, containerID string) {
	if sandboxID == "" || containerID == "" {
		return
	}
	netKey := sandboxID + ":" + containerID
	m.meter.mu.Lock()
	if m.meter.prevNetRx == nil {
		m.meter.prevNetRx = map[string]int64{}
		m.meter.prevNetTx = map[string]int64{}
	}
	m.meter.prevNetRx[netKey] = 0
	m.meter.prevNetTx[netKey] = 0
	m.meter.mu.Unlock()
}

// QueryUsage returns aggregated sandbox usage buckets for orgID from the immutable ledger.
func (m *Manager) QueryUsage(ctx context.Context, orgID string, q store.SandboxUsageQuery) ([]core.SandboxUsageBucket, error) {
	if q.Granularity != "" && q.Granularity != "hour" && q.Granularity != "day" {
		return nil, invalid("granularity", "granularity must be hour or day")
	}
	if q.GroupBy != "" {
		switch q.GroupBy {
		case "org", "project", "external_user", "template", "sandbox":
		default:
			return nil, invalid("group_by", "group_by must be org, project, external_user, template, or sandbox")
		}
	}
	return m.store.Org(orgID).QuerySandboxUsage(ctx, q)
}

// ListUsageSlices returns raw high-resolution sandbox usage slices for streaming CSV/NDJSON export.
func (m *Manager) ListUsageSlices(ctx context.Context, orgID string, q store.SandboxUsageQuery) ([]core.SandboxUsageSlice, error) {
	return m.store.Org(orgID).ListSandboxUsageSlices(ctx, q)
}
