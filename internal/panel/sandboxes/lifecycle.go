package sandboxes

import (
	"context"
	"errors"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
)

const (
	reaperBatchLimit       = 100
	reaperConcurrency      = 8
	reconcileCreatingGrace = 2 * time.Minute
	reconcileRunningGrace  = 15 * time.Second
)

// RunReaper periodically destroys expired sandboxes, resolves interrupted pause/resume
// transitions, and prunes old terminal records until ctx ends.
func (m *Manager) RunReaper(ctx context.Context) {
	tick := time.NewTicker(m.reaperInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.ReapOnce(ctx)
			// A node that does not answer must not hold up the next sweep.
			if m.retryingRemovals.CompareAndSwap(false, true) {
				go func() {
					defer m.retryingRemovals.Store(false)
					m.RetryRemovals(ctx)
				}()
			}
		case <-m.pendingWake:
			m.reconcilePendingTransitions(ctx)
		}
	}
}

// ReapOnce runs one pending-transition recovery, expiry, and retention sweep. Exported for tests
// and deterministic triggers.
func (m *Manager) ReapOnce(ctx context.Context) {
	m.reconcilePendingTransitions(ctx)
	now := m.now()
	refs, err := m.store.System().ExpiredSandboxes(ctx, now, reaperBatchLimit)
	if err != nil {
		m.log.Warn("reaper: list expired sandboxes", "err", err)
	} else {
		var refreshNeeded atomic.Bool
		switch len(refs) {
		case 0:
		case 1:
			if m.reapOne(ctx, refs[0], now) {
				refreshNeeded.Store(true)
			}
		default:
			workers := min(reaperConcurrency, len(refs))
			jobs := make(chan core.SandboxRef, len(refs))
			for _, ref := range refs {
				jobs <- ref
			}
			close(jobs)
			var wg sync.WaitGroup
			wg.Add(workers)
			for range workers {
				go func() {
					defer wg.Done()
					for ref := range jobs {
						if ctx.Err() != nil {
							return
						}
						if m.reapOne(ctx, ref, now) {
							refreshNeeded.Store(true)
						}
					}
				}()
			}
			wg.Wait()
		}
		if refreshNeeded.Load() {
			m.bestEffortRefreshRoutes(ctx)
		}
	}

	cutoff := now.Add(-time.Duration(core.SandboxRetentionDays) * 24 * time.Hour)
	if _, err := m.store.System().PruneOldSandboxes(ctx, cutoff); err != nil {
		m.log.Warn("reaper: prune old sandboxes", "err", err)
	}
	if _, err := m.store.System().PruneExpiredSandboxJTIs(ctx, now); err != nil {
		m.log.Warn("reaper: prune expired sandbox jtis", "err", err)
	}
}

func (m *Manager) reapOne(ctx context.Context, ref core.SandboxRef, now time.Time) bool {
	// Never expire a sandbox whose Create is still in flight on this panel.
	if m.isCreating(ref.ID) {
		return false
	}
	unlock := m.lockSandbox(ref.ID)
	defer unlock()
	if m.isCreating(ref.ID) {
		return false
	}

	os := m.store.Org(ref.OrgID)
	sbx, err := os.Sandbox(ctx, ref.ID)
	if err != nil {
		if !errors.Is(err, core.ErrNotFound) {
			m.log.Warn("reaper: load expired sandbox", "sandbox", ref.ID, "err", err)
		}
		return false
	}
	if !sbx.IsActive() || sbx.Status == core.SandboxResuming {
		// Unresolved resumes carry pre-pause expiry timestamps and must be reconciled (never
		// destroyed by the expiry reaper before their checkpoint/restore outcome is known).
		return false
	}
	// Re-check expiry under lock in case ExtendTimeout or activity refreshed expires_at.
	hardExpired := !sbx.HardExpiresAt.IsZero() && !sbx.HardExpiresAt.After(now)
	idleExpired := !sbx.ExpiresAt.IsZero() && !sbx.ExpiresAt.After(now)
	if !hardExpired && !idleExpired {
		return false
	}
	if sbx.Status == core.SandboxStarting && volumeRetained(sbx) {
		// A start interrupted by a panel restart is not an expiry: the workspace volume predates
		// it. Stop whatever the node started and let the caller start again.
		m.bestEffortStop(ref.NodeID, ref.OrgID, ref.ID, true)
		return m.stopReconciledSandboxLocked(ctx, ref, "sandbox start did not complete", now)
	}
	if !hardExpired && sbx.Status == core.SandboxRunning {
		switch sbx.IdleAction {
		case core.SandboxIdlePause:
			fb := ""
			if sbx.StorageMode == core.SandboxStorageVolume {
				fb = "stop"
			}
			_, perr := m.pauseLocked(ctx, ref.OrgID, "", ref.ID, PauseInput{Fallback: fb})
			if perr == nil {
				m.clearIdleRetry(ref.ID)
				return len(sbx.PreviewPorts) > 0
			}
			// If Pause left the sandbox in pausing (transport/timeout outcome unknown), do not
			// destroy the potentially checkpointed container; wait for reconciliation instead.
			if cur, err := os.Sandbox(ctx, ref.ID); err == nil && cur.Status == core.SandboxPausing {
				m.log.Warn("reaper: idle pause outcome unknown, deferring to reconciliation", "sandbox", ref.ID)
				return false
			} else if err != nil && keepOnIdleFailure(sbx) {
				m.log.Warn("reaper: reload sandbox after failed idle pause", "sandbox", ref.ID, "err", err)
				return false
			}
			if keepOnIdleFailure(sbx) {
				m.deferIdleAction(ctx, sbx, now, perr)
				return false
			}
			m.log.Warn("reaper: idle pause failed, falling back to expire", "sandbox", ref.ID)
		case core.SandboxIdleStop:
			if sbx.StorageMode == core.SandboxStorageVolume {
				_, serr := m.stopLocked(ctx, ref.OrgID, "", ref.ID, "idle stopped")
				if serr == nil {
					m.clearIdleRetry(ref.ID)
					return len(sbx.PreviewPorts) > 0
				}
				if keepOnIdleFailure(sbx) {
					m.deferIdleAction(ctx, sbx, now, serr)
					return false
				}
				m.log.Warn("reaper: idle stop failed, falling back to expire", "sandbox", ref.ID)
			}
		}
	}
	// Waiting for the node can outlast the panel's own shutdown grace, and no later sweep finishes it.
	ctx = context.WithoutCancel(ctx)
	m.settleBeforeTransition(ctx, sbx)
	m.forgetMeteringState(ref.ID)
	if err := m.releaseVolume(ctx, os, sbx, core.SandboxExpired, "expired"); err != nil {
		m.log.Warn("reaper: release sandbox volume", "sandbox", ref.ID, "err", err)
		return false
	}
	if ref.NodeID != "" {
		m.bestEffortDestroy(ref.NodeID, ref.OrgID, ref.ID)
	}
	if err := os.UpdateSandboxState(ctx, ref.ID, core.SandboxExpired, sbx.ContainerID, "expired", now); err != nil {
		m.log.Warn("reaper: mark sandbox expired", "sandbox", ref.ID, "err", err)
		return false
	}
	_ = os.ClearSandboxSecrets(ctx, ref.ID)
	if len(sbx.PreviewPorts) > 0 {
		_ = os.UpdateSandboxPreviewPorts(ctx, ref.ID, nil)
		return true
	}
	return false
}

// ReconcileHello reconciles berth.sandbox containers reported in a node's Hello against the DB
// and triggers SandboxPoolSync when prepull/warm pool settings are configured.
func (m *Manager) ReconcileHello(ctx context.Context, node core.Node, hello *agentpb.Hello) {
	activeRefs, err := m.store.System().ActiveSandboxesByNode(ctx, node.ID)
	if err != nil {
		m.log.Warn("reconcile sandboxes: load active sandboxes", "node", node.ID, "err", err)
		return
	}
	pausedRefs, err := m.store.System().PausedSandboxesByNode(ctx, node.ID)
	if err != nil {
		m.log.Warn("reconcile sandboxes: load paused sandboxes", "node", node.ID, "err", err)
		return
	}

	activeByID := make(map[string]core.SandboxRef, len(activeRefs))
	for _, ref := range activeRefs {
		activeByID[ref.ID] = ref
	}
	pausedByID := make(map[string]core.SandboxRef, len(pausedRefs))
	for _, ref := range pausedRefs {
		pausedByID[ref.ID] = ref
	}
	removals, err := m.store.System().SandboxRemovalsByNode(ctx, node.ID)
	if err != nil {
		// Unconfirmed removals stay recorded; the loop below only ever keeps their volumes.
		m.log.Warn("reconcile sandboxes: load removals", "node", node.ID, "err", err)
	}
	// Last, because a removal can wait for a process to exit while the lists above grow stale.
	defer m.replayRemovals(removals)
	removing := make(map[string]bool, len(removals))
	for _, ref := range removals {
		removing[ref.ID] = true
	}
	reportedByID := make(map[string]*agentpb.RunningSandbox, len(hello.GetSandboxesRunning()))
	refreshNeeded := false
	now := m.now()

	for _, rs := range hello.GetSandboxesRunning() {
		sbxID := rs.GetSandboxId()
		reportedByID[sbxID] = rs
		if removing[sbxID] {
			continue
		}
		if m.isCreating(sbxID) {
			// In-flight Create/Start/Pause/Resume owns this container; never destroy or mark stopped mid-transition.
			continue
		}
		if m.hasPendingTransition(sbxID) {
			// A timed-out or cancelled Pause/Resume RequestId is still awaiting worker resolution.
			// Defer reconciliation for every pausing state (an archived pause reports paused during
			// S3 upload and may still roll back to running) and for non-running resuming containers.
			// Only an already-running resuming container has reached its terminal restored state.
			if ref, known := activeByID[sbxID]; known && ref.OrgID == rs.GetOrgId() && ref.Status == core.SandboxResuming && rs.GetState() == "running" {
				// Fall through to finalizeResumedSandboxOnHello below (also clears pending).
			} else {
				m.wakePendingTransitions()
				continue
			}
		}
		if pref, isPaused := pausedByID[sbxID]; isPaused && pref.OrgID == rs.GetOrgId() {
			// Checkpointed containers remain on disk in exited/paused state while paused; leave intact.
			if pref.Status == core.SandboxPausing && rs.GetState() == "running" {
				// Panel restarted mid-pause while container stayed running; restore running status.
				m.reconcileStalePausingSandbox(ctx, pref, true, false, now)
				if m.reconcileRunningPreviews(ctx, pref, rs.GetPreviews()) {
					refreshNeeded = true
				}
			}
			continue
		}
		ref, known := activeByID[sbxID]
		if !known || ref.OrgID != rs.GetOrgId() {
			m.reconcileUnlistedSandbox(ctx, node.ID, rs.GetOrgId(), sbxID)
			continue
		}
		if rs.GetState() != "running" {
			if ref.Status == core.SandboxResuming {
				// Preserve the retained checkpoint container when a resume was interrupted by a
				// panel restart; revert the row back to paused so the caller can retry Resume.
				if m.revertStaleResumingSandbox(ctx, ref, "sandbox resume did not complete before node reconnect", now) {
					refreshNeeded = true
				}
				continue
			}
			// Sandboxes never auto-restart after container exit or node reboot.
			// Preserve persistent named volumes instead of destroying them.
			cleanup := func() {
				if ref.StorageMode == core.SandboxStorageVolume {
					m.bestEffortStop(node.ID, ref.OrgID, ref.ID, true)
				} else {
					m.bestEffortDestroy(node.ID, ref.OrgID, ref.ID)
				}
			}
			if m.stopReconciledSandbox(ctx, ref, cleanup, "sandbox container exited on node", now) {
				refreshNeeded = true
			}
			continue
		}
		if ref.Status == core.SandboxResuming {
			// Panel restarted (or command timed out) after the worker restored the checkpoint
			// but before Resume committed running status. Finalize running state and release the
			// consumed checkpoint metadata so operations and quota accounting recover cleanly.
			m.finalizeResumedSandboxOnHello(ctx, node.ID, ref, rs, now)
		}
		// Prune any persisted preview ports whose agent TCP forwarders are no longer live
		// (e.g. after an agent restart) so Traefik/Edge drop stale routes immediately.
		if m.reconcileRunningPreviews(ctx, ref, rs.GetPreviews()) {
			refreshNeeded = true
		}
	}

	for _, ref := range activeRefs {
		if _, ok := reportedByID[ref.ID]; ok {
			continue
		}
		if m.isCreating(ref.ID) {
			continue
		}
		if m.hasPendingTransition(ref.ID) {
			m.wakePendingTransitions()
			continue
		}
		switch ref.Status {
		case core.SandboxCreating:
			if !ref.CreatedAt.IsZero() && now.Sub(ref.CreatedAt) < reconcileCreatingGrace {
				continue
			}
			if m.failStaleCreatingSandbox(ctx, ref, "sandbox creation did not complete before node reconnect", now) {
				refreshNeeded = true
			}
		case core.SandboxRunning, core.SandboxStarting:
			// Grace window protects a freshly started sandbox whose CreateSandbox reached the
			// agent just after the agent built its Hello snapshot.
			if ref.Status == core.SandboxRunning && !ref.CreatedAt.IsZero() && now.Sub(ref.CreatedAt) < reconcileRunningGrace {
				continue
			}
			reason := "sandbox container missing after node reconnect"
			if ref.Status == core.SandboxStarting {
				reason = "sandbox start did not complete before node reconnect"
			}
			if m.stopReconciledSandbox(ctx, ref, nil, reason, now) {
				refreshNeeded = true
			}
		case core.SandboxResuming:
			if m.revertStaleResumingSandbox(ctx, ref, "sandbox resume did not complete before node reconnect", now) {
				refreshNeeded = true
			}
		}
	}

	for _, pref := range pausedRefs {
		if pref.Status != core.SandboxPausing || m.isCreating(pref.ID) {
			continue
		}
		if m.hasPendingTransition(pref.ID) {
			m.wakePendingTransitions()
			continue
		}
		rs, seen := reportedByID[pref.ID]
		stillRunning := seen && rs.GetState() == "running"
		hasPausedContainer := seen && rs.GetState() != "running"
		if m.reconcileStalePausingSandbox(ctx, pref, stillRunning, hasPausedContainer, now) {
			refreshNeeded = true
		}
	}

	if refreshNeeded {
		m.bestEffortRefreshRoutes(ctx)
	}

	if hello.GetSandboxes() {
		m.SyncAuthToNode(ctx, node.ID)
		settings, err := m.PlatformSettings(ctx)
		if err != nil {
			m.log.Warn("reconcile sandboxes: load platform settings", "node", node.ID, "err", err)
			return
		}
		if len(settings.PrepullTemplates) > 0 || hasPositiveWarmPool(settings.WarmPool) {
			hasRunsc := node.Runsc || hello.GetRunsc()
			m.syncPoolNode(ctx, node.ID, settings, hasRunsc)
		}
	}
}

func (m *Manager) reconcileRunningPreviews(ctx context.Context, ref core.SandboxRef, live []*agentpb.RunningSandboxPreview) bool {
	unlock := m.lockSandbox(ref.ID)
	defer unlock()

	os := m.store.Org(ref.OrgID)
	sbx, err := os.Sandbox(ctx, ref.ID)
	if err != nil || sbx.Status != core.SandboxRunning || len(sbx.PreviewPorts) == 0 {
		return false
	}
	hasLive := func(p core.SandboxPreviewPort) bool {
		for _, lp := range live {
			if int(lp.GetContainerPort()) == p.ContainerPort &&
				int(lp.GetHostPort()) == p.HostPort &&
				lp.GetBackendAddr() == p.BackendAddr {
				return true
			}
		}
		return false
	}
	kept := make([]core.SandboxPreviewPort, 0, len(sbx.PreviewPorts))
	for _, p := range sbx.PreviewPorts {
		if hasLive(p) {
			kept = append(kept, p)
		}
	}
	if len(kept) == len(sbx.PreviewPorts) {
		return false
	}
	if len(kept) == 0 {
		kept = nil
	}
	if err := os.UpdateSandboxPreviewPorts(ctx, ref.ID, kept); err != nil {
		m.log.Warn("reconcile sandboxes: prune stale preview ports", "sandbox", ref.ID, "err", err)
		return false
	}
	return true
}

// DrainNode removes all active sandboxes from nodeID and marks them stopped ("node drained")
// so ephemeral sandboxes never block node drain. Workspace volumes are kept.
func (m *Manager) DrainNode(ctx context.Context, nodeID string) error {
	refs, err := m.store.System().ActiveSandboxesByNode(ctx, nodeID)
	if err != nil {
		return err
	}
	now := m.now()
	// A stop waits for the startup process to exit, so drain several sandboxes at once.
	var refreshNeeded atomic.Bool
	var wg sync.WaitGroup
	slots := make(chan struct{}, reaperConcurrency)
	for _, ref := range refs {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if m.drainOne(ctx, nodeID, ref, now) {
				refreshNeeded.Store(true)
			}
		})
	}
	wg.Wait()
	if refreshNeeded.Load() {
		m.bestEffortRefreshRoutes(ctx)
	}
	return nil
}

func (m *Manager) drainOne(ctx context.Context, nodeID string, ref core.SandboxRef, now time.Time) bool {
	unlock := m.lockSandbox(ref.ID)
	defer unlock()
	os := m.store.Org(ref.OrgID)
	sbx, err := os.Sandbox(ctx, ref.ID)
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		m.log.Warn("drain: load sandbox", "sandbox", ref.ID, "err", err)
		return false
	}
	if err == nil && sbx.StorageMode == core.SandboxStorageVolume {
		// Preserve named workspace volume & secrets across node drain. When the node is offline the
		// container survives; ReconcileHello stops it, still keeping the volume, on reconnect.
		m.bestEffortStop(nodeID, ref.OrgID, ref.ID, true)
		return m.stopReconciledSandboxLocked(ctx, ref, "node drained", now)
	}
	m.bestEffortDestroy(nodeID, ref.OrgID, ref.ID)
	return m.stopReconciledSandboxLocked(ctx, ref, "node drained", now)
}

func (m *Manager) bestEffortStop(nodeID, orgID, sandboxID string, keepVolume bool) {
	if m.agents == nil || nodeID == "" {
		return
	}
	sctx, cancel := context.WithTimeout(context.Background(), defaultStopTimeout)
	defer cancel()
	res, err := m.agents.Send(sctx, nodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_StopSandbox{
			StopSandbox: &agentpb.StopSandbox{SandboxId: sandboxID, OrgId: orgID, KeepVolume: keepVolume},
		},
	})
	switch {
	case errors.Is(err, agentsrv.ErrNodeOffline):
	case err != nil:
		m.log.Warn("stop sandbox on agent", "node", nodeID, "sandbox", sandboxID, "err", err)
	case !res.GetOk():
		m.log.Warn("stop sandbox on agent", "node", nodeID, "sandbox", sandboxID, "err", res.GetError())
	}
}

// stopReconciledSandbox runs cleanup and marks the sandbox stopped, unless it was started or
// changed in another way after ref was listed.
func (m *Manager) stopReconciledSandbox(ctx context.Context, ref core.SandboxRef, cleanup func(), reason string, now time.Time) bool {
	unlock := m.lockSandbox(ref.ID)
	defer unlock()
	if m.isCreating(ref.ID) {
		return false
	}
	if cur, err := m.store.Org(ref.OrgID).Sandbox(ctx, ref.ID); err == nil && (cur.Status != ref.Status || cur.ContainerID != ref.ContainerID) {
		return false
	}
	if cleanup != nil {
		cleanup()
	}
	return m.stopReconciledSandboxLocked(ctx, ref, reason, now)
}

func (m *Manager) stopReconciledSandboxLocked(ctx context.Context, ref core.SandboxRef, reason string, now time.Time) bool {
	os := m.store.Org(ref.OrgID)
	sbx, err := os.Sandbox(ctx, ref.ID)
	hadPreview := false
	containerID := ref.ContainerID
	keepSecrets := ref.StorageMode == core.SandboxStorageVolume
	if err == nil {
		if !sbx.IsActive() {
			return false
		}
		hadPreview = len(sbx.PreviewPorts) > 0
		keepSecrets = sbx.StorageMode == core.SandboxStorageVolume
		if containerID == "" {
			containerID = sbx.ContainerID
		}
	}
	if err := os.UpdateSandboxState(ctx, ref.ID, core.SandboxStopped, containerID, reason, now); err != nil {
		m.log.Warn("mark reconciled sandbox stopped", "sandbox", ref.ID, "err", err)
		return false
	}
	if !keepSecrets {
		_ = os.ClearSandboxSecrets(ctx, ref.ID)
	}
	if hadPreview {
		_ = os.UpdateSandboxPreviewPorts(ctx, ref.ID, nil)
	}
	return hadPreview
}

func (m *Manager) failStaleCreatingSandbox(ctx context.Context, ref core.SandboxRef, reason string, now time.Time) bool {
	unlock := m.lockSandbox(ref.ID)
	defer unlock()

	os := m.store.Org(ref.OrgID)
	sbx, err := os.Sandbox(ctx, ref.ID)
	if err != nil {
		return false
	}
	if sbx.Status != core.SandboxCreating {
		return false
	}
	hadPreview := len(sbx.PreviewPorts) > 0
	if err := os.UpdateSandboxState(ctx, ref.ID, core.SandboxFailed, sbx.ContainerID, reason, now); err != nil {
		m.log.Warn("mark stale creating sandbox failed", "sandbox", ref.ID, "err", err)
		return false
	}
	_ = os.ClearSandboxSecrets(ctx, ref.ID)
	if hadPreview {
		_ = os.UpdateSandboxPreviewPorts(ctx, ref.ID, nil)
	}
	return hadPreview
}

func (m *Manager) revertStaleResumingSandbox(ctx context.Context, ref core.SandboxRef, reason string, now time.Time) bool {
	unlock := m.lockSandbox(ref.ID)
	defer unlock()

	os := m.store.Org(ref.OrgID)
	sbx, err := os.Sandbox(ctx, ref.ID)
	if err != nil || sbx.Status != core.SandboxResuming {
		return false
	}
	hadPreview := len(sbx.PreviewPorts) > 0
	if err := os.UpdateSandboxState(ctx, ref.ID, core.SandboxPaused, sbx.ContainerID, reason, now); err != nil {
		m.log.Warn("revert stale resuming sandbox to paused", "sandbox", ref.ID, "err", err)
		return false
	}
	if hadPreview {
		_ = os.UpdateSandboxPreviewPorts(ctx, ref.ID, nil)
	}
	m.clearPendingTransition(ref.ID, "")
	return hadPreview
}

func (m *Manager) finalizeResumedSandboxOnHello(ctx context.Context, nodeID string, ref core.SandboxRef, rs *agentpb.RunningSandbox, now time.Time) {
	unlock := m.lockSandbox(ref.ID)
	defer unlock()

	os := m.store.Org(ref.OrgID)
	sbx, err := os.Sandbox(ctx, ref.ID)
	if err != nil || sbx.Status != core.SandboxResuming {
		return
	}
	idleSec := sbx.IdleTimeoutSeconds
	if idleSec <= 0 {
		idleSec = core.DefaultSandboxIdleTimeoutSeconds
	}
	idleDur := time.Duration(idleSec) * time.Second
	var hardExp time.Time
	if sbx.LifecycleMode != core.SandboxLifecyclePersistent {
		if du := rs.GetDeadlineUnix(); du > 0 {
			hardExp = time.Unix(du, 0).UTC()
		} else {
			hardExp = now.Add(core.MaxSandboxHardLifetime)
		}
	}
	expiresAt := clampExpiry(now.Add(idleDur), hardExp)
	if !hardExp.IsZero() {
		if err := os.SetSandboxHardExpiresAt(ctx, sbx.ID, hardExp); err != nil {
			m.log.Warn("reconcile sandboxes: set resumed hard expiry", "sandbox", ref.ID, "err", err)
		}
	}
	containerID := rs.GetContainerId()
	if containerID == "" {
		containerID = sbx.ContainerID
	}
	if err := os.UpdateSandboxRunning(ctx, sbx.ID, nodeID, containerID, expiresAt); err != nil {
		m.log.Warn("reconcile sandboxes: finalize resumed sandbox running", "sandbox", ref.ID, "err", err)
		return
	}
	if sbx.CheckpointState == core.SandboxCheckpointLocal || sbx.CheckpointState == core.SandboxCheckpointArchived {
		_ = os.UpdateSandboxCheckpoint(ctx, sbx.ID, core.SandboxCheckpointNone, "", "", 0, "")
		if sbx.CheckpointKey != "" {
			m.deleteCheckpointArchiveBestEffort(ctx, ref.OrgID, sbx.CheckpointKey)
		}
	}
	_ = os.UpdateSandboxMeteredAt(ctx, sbx.ID, now)
	m.clearPendingTransition(ref.ID, "")
}

func (m *Manager) reconcileStalePausingSandbox(ctx context.Context, ref core.SandboxRef, stillRunning, hasPausedContainer bool, now time.Time) bool {
	unlock := m.lockSandbox(ref.ID)
	defer unlock()

	os := m.store.Org(ref.OrgID)
	sbx, err := os.Sandbox(ctx, ref.ID)
	if err != nil || sbx.Status != core.SandboxPausing {
		return false
	}
	if stillRunning {
		if sbx.CheckpointState == core.SandboxCheckpointLocal && sbx.CheckpointCPUSig == "" && sbx.CheckpointKey == "" {
			_ = os.UpdateSandboxCheckpoint(ctx, ref.ID, core.SandboxCheckpointNone, "", "", 0, "")
		}
		_ = os.UpdateSandboxState(ctx, ref.ID, core.SandboxRunning, sbx.ContainerID, "", time.Time{})
		m.clearPendingTransition(ref.ID, "")
		return false
	}
	hadPreview := len(sbx.PreviewPorts) > 0
	if sbx.CheckpointID != "" && hasPausedContainer {
		_ = os.UpdateSandboxState(ctx, ref.ID, core.SandboxPaused, sbx.ContainerID, "", now)
		if hadPreview {
			_ = os.UpdateSandboxPreviewPorts(ctx, ref.ID, nil)
		}
		m.clearPendingTransition(ref.ID, "")
		return hadPreview
	}
	if sbx.CheckpointState == core.SandboxCheckpointLocal && sbx.CheckpointCPUSig == "" && sbx.CheckpointKey == "" {
		_ = os.UpdateSandboxCheckpoint(ctx, ref.ID, core.SandboxCheckpointNone, "", "", 0, "")
	}
	_ = os.UpdateSandboxState(ctx, ref.ID, core.SandboxStopped, sbx.ContainerID, "sandbox pause did not complete before node reconnect", now)
	if hadPreview {
		_ = os.UpdateSandboxPreviewPorts(ctx, ref.ID, nil)
	}
	m.clearPendingTransition(ref.ID, "")
	return hadPreview
}

func hasPositiveWarmPool(m map[string]int) bool {
	for _, n := range m {
		if n > 0 {
			return true
		}
	}
	return false
}

func buildPoolSync(settings core.SandboxPlatformSettings, hasRunsc bool) *agentpb.SandboxPoolSync {
	var images []string
	warm := map[string]int32{}
	targetsByImage := map[string]*agentpb.SandboxPoolTarget{}
	for _, key := range settings.PrepullTemplates {
		if tpl, ok := LookupTemplate(key); ok && !slices.Contains(images, tpl.Image) {
			images = append(images, tpl.Image)
		}
	}
	allowWarm := hasRunsc || settings.AllowStandardRuntime
	if allowWarm {
		for key, count := range settings.WarmPool {
			if count <= 0 {
				continue
			}
			if tpl, ok := LookupTemplate(key); ok {
				warm[tpl.Image] = int32(count)
				cpu := tpl.DefaultCPUMilli
				if cpu <= 0 {
					cpu = core.DefaultSandboxCPUMilli
				}
				mem := tpl.DefaultMemoryMB
				if mem <= 0 {
					mem = core.DefaultSandboxMemoryMB
				}
				disk := tpl.DefaultDiskMB
				if disk <= 0 {
					disk = core.DefaultSandboxDiskMB
				}
				targetsByImage[tpl.Image] = &agentpb.SandboxPoolTarget{
					Image:     tpl.Image,
					Count:     int32(count),
					CpuMilli:  int32(cpu),
					MemoryMb:  int32(mem),
					DiskMb:    int32(disk),
					PidsLimit: int32(core.DefaultSandboxPids),
				}
				if !slices.Contains(images, tpl.Image) {
					images = append(images, tpl.Image)
				}
			}
		}
	}
	sort.Strings(images)
	var warmTargets []*agentpb.SandboxPoolTarget
	if len(targetsByImage) > 0 {
		warmTargets = make([]*agentpb.SandboxPoolTarget, 0, len(targetsByImage))
		for _, t := range targetsByImage {
			warmTargets = append(warmTargets, t)
		}
		sort.Slice(warmTargets, func(i, j int) bool {
			return warmTargets[i].GetImage() < warmTargets[j].GetImage()
		})
	}
	// Always prefer runsc on runsc-capable nodes; use standard runtime on non-runsc nodes ONLY
	// when explicitly allowed by platform settings (fail closed otherwise).
	useRunsc := hasRunsc || !settings.AllowStandardRuntime
	return &agentpb.SandboxPoolSync{
		PrepullImages: images,
		WarmPool:      warm,
		UseRunsc:      useRunsc,
		WarmTargets:   warmTargets,
	}
}

func (m *Manager) nodeHasRunsc(ctx context.Context, nodeID string) bool {
	if rc, ok := m.agents.(interface{ HasRunsc(string) bool }); ok {
		return rc.HasRunsc(nodeID)
	}
	if m.store != nil {
		if n, err := m.store.System().Node(ctx, nodeID); err == nil {
			return n.Runsc
		}
	}
	return false
}

func (m *Manager) syncPoolAllNodes(ctx context.Context, settings core.SandboxPlatformSettings) {
	if m.agents == nil {
		return
	}
	for _, nodeID := range m.agents.ConnectedNodes() {
		if !m.agents.Sandboxes(nodeID) {
			continue
		}
		m.syncPoolNode(ctx, nodeID, settings, m.nodeHasRunsc(ctx, nodeID))
	}
}

func (m *Manager) syncPoolNode(ctx context.Context, nodeID string, settings core.SandboxPlatformSettings, hasRunsc bool) {
	if m.agents == nil {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, defaultPoolSyncTimeout)
	defer cancel()
	if _, err := m.agents.Send(sctx, nodeID, &agentpb.PanelMessage{
		Cmd: &agentpb.PanelMessage_SandboxPoolSync{SandboxPoolSync: buildPoolSync(settings, hasRunsc)},
	}); err != nil {
		m.log.Warn("sync sandbox pool to node", "node", nodeID, "err", err)
	}
}
