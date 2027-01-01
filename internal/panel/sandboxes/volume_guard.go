package sandboxes

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	idleRetryBase = 30 * time.Second
	idleRetryMax  = 10 * time.Minute

	removalRetry = 10 * time.Minute
	removalBatch = 50
)

// volumeRetained reports whether sbx still owns a workspace volume that only an explicit kill or
// delete may destroy. Kill clears VolumeName, so a container that outlives a kill on an offline
// node is still removed together with its volume when the node reconnects.
func volumeRetained(sbx *core.Sandbox) bool {
	if sbx.StorageMode != core.SandboxStorageVolume || sbx.VolumeName == "" {
		return false
	}
	switch sbx.Status {
	case core.SandboxFailed:
		// Only a failed first create ends here; its volume never held user data.
		return false
	case core.SandboxExpired:
		return sbx.LifecycleMode == core.SandboxLifecyclePersistent
	}
	return true
}

// keepOnIdleFailure reports whether a failed idle stop or pause must leave the sandbox as it is.
func keepOnIdleFailure(sbx *core.Sandbox) bool {
	return sbx.LifecycleMode == core.SandboxLifecyclePersistent && volumeRetained(sbx)
}

// releaseVolume gives sbx its final status and records that its container, and its workspace volume if any,
// may be destroyed. It runs before the destroy command so the decision survives an offline node or
// a panel restart, and nobody keeps working in a sandbox whose removal is pending.
func (m *Manager) releaseVolume(ctx context.Context, os store.OrgStore, sbx *core.Sandbox, final core.SandboxStatus, reason string) error {
	if err := os.ReleaseSandboxVolume(ctx, sbx.ID, final, reason, m.now(), m.now().Add(removalRetry)); err != nil {
		return err
	}
	sbx.VolumeName = ""
	return nil
}

// deferIdleAction pushes expires_at forward so a failed idle stop or pause is retried with
// backoff. Moving expires_at, rather than skipping the row in memory, keeps sandboxes on an
// offline node from filling the reaper's batch.
func (m *Manager) deferIdleAction(ctx context.Context, sbx *core.Sandbox, now time.Time, cause error) {
	m.idleRetryMu.Lock()
	n := m.idleRetry[sbx.ID]
	m.idleRetry[sbx.ID] = n + 1
	m.idleRetryMu.Unlock()
	delay := idleRetryMax
	if n < 5 {
		delay = min(idleRetryBase<<n, idleRetryMax)
	}
	m.log.Warn("reaper: idle action failed, keeping the sandbox and its volume",
		"sandbox", sbx.ID, "idle_action", string(sbx.IdleAction), "attempt", n+1, "retry_in", delay, "err", cause)
	if _, err := m.store.Org(sbx.OrgID).TouchSandbox(ctx, sbx.ID, sbx.LastActivityAt, now.Add(delay), 0); err != nil {
		m.log.Warn("reaper: defer idle action", "sandbox", sbx.ID, "err", err)
	}
}

func (m *Manager) clearIdleRetry(sandboxID string) {
	m.idleRetryMu.Lock()
	delete(m.idleRetry, sandboxID)
	m.idleRetryMu.Unlock()
}

// RetryRemovals repeats due kills and deletes that a node has not confirmed although it may have
// stayed connected, for example because the volume was still in use.
func (m *Manager) RetryRemovals(ctx context.Context) {
	now := m.now()
	refs, err := m.store.System().ClaimSandboxRemovals(ctx, now, now.Add(removalRetry), removalBatch)
	if err != nil {
		m.log.Warn("reaper: load sandbox removals", "err", err)
		return
	}
	m.replayRemovals(refs)
}

// replayRemovals sends recorded removals again. The agent treats a repeat as done, and a sandbox
// with a recorded removal never starts again, so a repeat can only reach what was given up.
func (m *Manager) replayRemovals(refs []core.SandboxRef) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, reaperConcurrency)
	for _, ref := range refs {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			// A reconnect during a slow replay must not queue the same removal again.
			if _, busy := m.removing.LoadOrStore(ref.ID, true); busy {
				return
			}
			defer m.removing.Delete(ref.ID)
			unlock := m.lockSandbox(ref.ID)
			defer unlock()
			m.bestEffortDestroy(ref.NodeID, ref.OrgID, ref.ID)
		})
	}
	wg.Wait()
}

// reconcileUnlistedSandbox removes a container the node reports but the panel does not list as
// active or paused. The workspace volume goes with it only when the sandbox was killed or never
// owned one. A missing record proves nothing (the panel database may be an older backup), so that
// container is stopped and its volume kept; explicit deletes are repeated from their own records.
func (m *Manager) reconcileUnlistedSandbox(ctx context.Context, nodeID, orgID, sandboxID string) {
	unlock := m.lockSandbox(sandboxID)
	defer unlock()
	if m.isCreating(sandboxID) {
		return
	}
	sbx, err := m.store.Org(orgID).Sandbox(ctx, sandboxID)
	if err != nil {
		if !errors.Is(err, core.ErrNotFound) {
			m.log.Warn("reconcile sandboxes: load unlisted sandbox", "sandbox", sandboxID, "err", err)
			return
		}
		m.log.Warn("reconcile sandboxes: stopping a sandbox without a record, keeping its volume", "node", nodeID, "sandbox", sandboxID)
		m.bestEffortStop(nodeID, orgID, sandboxID, true)
		return
	}
	if sbx.IsActive() || sbx.Status == core.SandboxPaused || sbx.Status == core.SandboxPausing {
		// Either it changed state after the lists were read, or it now lives on another node, whose
		// container this is not: the volume here may still be the only copy, so keep it.
		if sbx.NodeID != nodeID && volumeRetained(sbx) {
			m.bestEffortStop(nodeID, orgID, sandboxID, true)
		} else if sbx.NodeID != nodeID {
			m.bestEffortDestroy(nodeID, orgID, sandboxID)
		}
		return
	}
	if volumeRetained(sbx) {
		m.bestEffortStop(nodeID, orgID, sandboxID, true)
		return
	}
	m.bestEffortDestroy(nodeID, orgID, sandboxID)
}
