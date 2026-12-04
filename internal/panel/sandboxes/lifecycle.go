package sandboxes

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const (
	reaperBatchLimit       = 100
	reconcileCreatingGrace = 2 * time.Minute
	reconcileRunningGrace  = 15 * time.Second
)

// RunReaper periodically destroys expired sandboxes and prunes old terminal records until ctx ends.
func (m *Manager) RunReaper(ctx context.Context) {
	tick := time.NewTicker(m.reaperInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.ReapOnce(ctx)
		}
	}
}

// ReapOnce runs one expiry and retention sweep. Exported for tests and deterministic triggers.
func (m *Manager) ReapOnce(ctx context.Context) {
	now := m.now()
	refs, err := m.store.System().ExpiredSandboxes(ctx, now, reaperBatchLimit)
	if err != nil {
		m.log.Warn("reaper: list expired sandboxes", "err", err)
	} else {
		refreshNeeded := false
		for _, ref := range refs {
			if m.reapOne(ctx, ref, now) {
				refreshNeeded = true
			}
		}
		if refreshNeeded {
			m.bestEffortRefreshRoutes(ctx)
		}
	}

	cutoff := now.Add(-time.Duration(core.SandboxRetentionDays) * 24 * time.Hour)
	if _, err := m.store.System().PruneOldSandboxes(ctx, cutoff); err != nil {
		m.log.Warn("reaper: prune old sandboxes", "err", err)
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
	if !sbx.IsActive() {
		return false
	}
	// Re-check expiry under lock in case ExtendTimeout or activity refreshed expires_at.
	expired := (!sbx.ExpiresAt.IsZero() && !sbx.ExpiresAt.After(now)) ||
		(!sbx.HardExpiresAt.IsZero() && !sbx.HardExpiresAt.After(now))
	if !expired {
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

	activeByID := make(map[string]core.SandboxRef, len(activeRefs))
	for _, ref := range activeRefs {
		activeByID[ref.ID] = ref
	}
	reportedByID := make(map[string]*agentpb.RunningSandbox, len(hello.GetSandboxesRunning()))
	refreshNeeded := false
	now := m.now()

	for _, rs := range hello.GetSandboxesRunning() {
		sbxID := rs.GetSandboxId()
		reportedByID[sbxID] = rs
		if m.isCreating(sbxID) {
			// In-flight Create owns this container; never destroy or mark stopped mid-create.
			continue
		}
		ref, known := activeByID[sbxID]
		if !known || ref.OrgID != rs.GetOrgId() {
			// Unknown, terminal, or org-mismatched orphan container: remove immediately.
			m.bestEffortDestroy(node.ID, rs.GetOrgId(), sbxID)
			continue
		}
		if rs.GetState() != "running" {
			// Sandboxes never auto-restart after container exit or node reboot.
			m.bestEffortDestroy(node.ID, ref.OrgID, ref.ID)
			if m.stopReconciledSandbox(ctx, ref, "sandbox container exited on node", now) {
				refreshNeeded = true
			}
			continue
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
		switch ref.Status {
		case core.SandboxCreating:
			if !ref.CreatedAt.IsZero() && now.Sub(ref.CreatedAt) < reconcileCreatingGrace {
				continue
			}
			if m.failStaleCreatingSandbox(ctx, ref, "sandbox creation did not complete before node reconnect", now) {
				refreshNeeded = true
			}
		case core.SandboxRunning:
			// Grace window protects a freshly started sandbox whose CreateSandbox reached the
			// agent just after the agent built its Hello snapshot.
			if !ref.CreatedAt.IsZero() && now.Sub(ref.CreatedAt) < reconcileRunningGrace {
				continue
			}
			if m.stopReconciledSandbox(ctx, ref, "sandbox container missing after node reconnect", now) {
				refreshNeeded = true
			}
		}
	}

	if refreshNeeded {
		m.bestEffortRefreshRoutes(ctx)
	}

	if hello.GetSandboxes() {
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

// DrainNode destroys all active sandboxes on nodeID and marks them stopped ("node drained")
// so ephemeral sandboxes never block node drain.
func (m *Manager) DrainNode(ctx context.Context, nodeID string) error {
	refs, err := m.store.System().ActiveSandboxesByNode(ctx, nodeID)
	if err != nil {
		return err
	}
	now := m.now()
	refreshNeeded := false
	for _, ref := range refs {
		if m.drainOne(ctx, nodeID, ref, now) {
			refreshNeeded = true
		}
	}
	if refreshNeeded {
		m.bestEffortRefreshRoutes(ctx)
	}
	return nil
}

func (m *Manager) drainOne(ctx context.Context, nodeID string, ref core.SandboxRef, now time.Time) bool {
	unlock := m.lockSandbox(ref.ID)
	defer unlock()
	m.bestEffortDestroy(nodeID, ref.OrgID, ref.ID)
	return m.stopReconciledSandboxLocked(ctx, ref, "node drained", now)
}

func (m *Manager) stopReconciledSandbox(ctx context.Context, ref core.SandboxRef, reason string, now time.Time) bool {
	unlock := m.lockSandbox(ref.ID)
	defer unlock()
	return m.stopReconciledSandboxLocked(ctx, ref, reason, now)
}

func (m *Manager) stopReconciledSandboxLocked(ctx context.Context, ref core.SandboxRef, reason string, now time.Time) bool {
	os := m.store.Org(ref.OrgID)
	sbx, err := os.Sandbox(ctx, ref.ID)
	hadPreview := false
	containerID := ref.ContainerID
	if err == nil {
		if !sbx.IsActive() {
			return false
		}
		hadPreview = len(sbx.PreviewPorts) > 0
		if containerID == "" {
			containerID = sbx.ContainerID
		}
	}
	if err := os.UpdateSandboxState(ctx, ref.ID, core.SandboxStopped, containerID, reason, now); err != nil {
		m.log.Warn("mark reconciled sandbox stopped", "sandbox", ref.ID, "err", err)
		return false
	}
	_ = os.ClearSandboxSecrets(ctx, ref.ID)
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
				if !slices.Contains(images, tpl.Image) {
					images = append(images, tpl.Image)
				}
			}
		}
	}
	sort.Strings(images)
	// Always prefer runsc on runsc-capable nodes; use standard runtime on non-runsc nodes ONLY
	// when explicitly allowed by platform settings (fail closed otherwise).
	useRunsc := hasRunsc || !settings.AllowStandardRuntime
	return &agentpb.SandboxPoolSync{
		PrepullImages: images,
		WarmPool:      warm,
		UseRunsc:      useRunsc,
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
