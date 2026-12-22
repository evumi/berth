package machines

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
	"github.com/evumi/berth/internal/panel/store"
)

// ReconcileReport summarizes one background reconciliation sweep.
type ReconcileReport struct {
	ExpiredLeases   int64
	TimedOutBoots   int
	ReclaimedIdle   int
	ExpiredLifetime int
	OrphansDeleted  int
	WarmedInstances int
}

// Start runs the periodic machine reconciler until ctx is cancelled.
func (m *Manager) Start(ctx context.Context) {
	ticker := time.NewTicker(m.reconcileIn)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := m.ReconcileOnce(ctx); err != nil {
				m.log.Warn("cloud machine reconcile error", "err", err)
			}
		}
	}
}

const holdsDataNote = "kept: a service stores data on this machine; move or delete the service first"

func (m *Manager) dataNodes(ctx context.Context) (map[string]bool, error) {
	orgs, err := m.st.System().ListOrgs(ctx)
	if err != nil {
		return nil, err
	}
	nodes := make(map[string]bool)
	for _, org := range orgs {
		ids, err := m.st.Org(org.ID).DataNodeIDs(ctx)
		if err != nil {
			return nil, fmt.Errorf("list data nodes for org %s: %w", org.ID, err)
		}
		for _, id := range ids {
			nodes[id] = true
		}
	}
	return nodes, nil
}

// holdsData reports whether a service's or sandbox's data would go with the machine. The scheduler
// places none there, but a machine can have some from before it did so. What cannot be told counts as data.
func (m *Manager) holdsData(
	ctx context.Context,
	inst core.MachineInstance,
	live []*core.Instance,
	dataSandboxNodes map[string]bool,
	dataErr error,
	pins func() (map[string]bool, error),
) bool {
	if inst.BootstrapMode != core.BootstrapBerthNode || inst.NodeID == "" {
		return false
	}
	held := dataSandboxNodes[inst.NodeID]
	err := dataErr
	if !held && err == nil {
		var nodes map[string]bool
		nodes, err = pins()
		if err == nil {
			held = nodes[inst.NodeID]
		}
	}
	for _, li := range live { // A running container can predate its durable placement record.
		if held || err != nil {
			break
		}
		var svc *core.Service
		if svc, err = m.st.Org(li.OrgID).Service(ctx, li.ServiceID); errors.Is(err, core.ErrNotFound) {
			err = nil
		} else if err == nil {
			held = svc.KeepsData()
		}
	}
	if err != nil {
		m.log.Warn("cannot tell whether an elastic machine holds data; keeping it", "machine", inst.ID, "node", inst.NodeID, "err", err)
		return true
	}
	if held && inst.LastError != holdsDataNote {
		m.log.Warn("keeping an elastic machine that holds a service's data", "machine", inst.ID, "node", inst.NodeID)
		note := holdsDataNote
		_ = m.st.System().TransitionMachineState(ctx, inst.ID, inst.State, inst.State, store.MachineUpdate{LastError: &note})
	}
	return held
}

// sandboxNodeState loads active/paused and persistent/volume sandbox occupancy across all nodes.
func (m *Manager) sandboxNodeState(ctx context.Context) (busyNodes, dataNodes map[string]bool, err error) {
	sandboxes, err := m.st.System().MeterableSandboxes(ctx)
	if err != nil {
		return nil, nil, err
	}
	busyNodes = make(map[string]bool)
	dataNodes = make(map[string]bool)
	for i := range sandboxes {
		sb := &sandboxes[i]
		if sb.NodeID == "" {
			continue
		}
		switch sb.Status {
		case core.SandboxCreating, core.SandboxRunning, core.SandboxStarting, core.SandboxResuming,
			core.SandboxPausing, core.SandboxPaused:
			busyNodes[sb.NodeID] = true
		}
		if sb.StorageMode == core.SandboxStorageVolume || sb.LifecycleMode == core.SandboxLifecyclePersistent {
			dataNodes[sb.NodeID] = true
		}
	}
	return busyNodes, dataNodes, nil
}

// checkNodeSandboxes inspects per-node active and paused sandboxes (catching creating/starting/resuming
// states omitted from MeterableSandboxes). Errors fail closed (busy=true, err!=nil).
func (m *Manager) checkNodeSandboxes(ctx context.Context, nodeID string) (busy, hasVolume bool, err error) {
	if nodeID == "" {
		return false, false, nil
	}
	activeRefs, err := m.st.System().ActiveSandboxesByNode(ctx, nodeID)
	if err != nil {
		return true, false, fmt.Errorf("list active sandboxes on node %s: %w", nodeID, err)
	}
	for _, r := range activeRefs {
		busy = true
		if r.StorageMode == core.SandboxStorageVolume {
			hasVolume = true
		}
	}
	pausedRefs, err := m.st.System().PausedSandboxesByNode(ctx, nodeID)
	if err != nil {
		return true, hasVolume, fmt.Errorf("list paused sandboxes on node %s: %w", nodeID, err)
	}
	for _, r := range pausedRefs {
		busy = true
		if r.StorageMode == core.SandboxStorageVolume {
			hasVolume = true
		}
	}
	return busy, hasVolume, nil
}

// ReconcileOnce executes a full sweep: lease expiration, stuck-boot teardown,
// billing-aware idle reclamation, max-lifetime enforcement, and cloud orphan cleanup.
func (m *Manager) ReconcileOnce(ctx context.Context) (ReconcileReport, error) {
	var rep ReconcileReport
	now := m.now()

	poolsSlice, err := m.st.System().ListMachinePools(ctx)
	if err != nil {
		return rep, err
	}
	pools := make(map[string]core.MachinePool, len(poolsSlice))
	for _, p := range poolsSlice {
		pools[p.ID] = p
	}

	active, err := m.st.System().ListMachines(ctx, "", false)
	if err != nil {
		return rep, err
	}

	// Fail-closed standalone runner VM reuse: if any standalone runner VM has a lease expiring
	// without clean completion, force it single-use before releasing stale leases so it can
	// never re-enter the same_org_hourly warm pool after an unverified/timed-out job.
	expiredStandalone := map[string]bool{}
	for i := range active {
		inst := &active[i]
		if inst.BootstrapMode != core.BootstrapStandaloneRunner || inst.State.IsTerminal() {
			continue
		}
		unreleased, lerr := m.st.System().ActiveLeasesByMachine(ctx, inst.ID, time.Time{})
		if lerr != nil {
			continue
		}
		for _, l := range unreleased {
			if !l.ExpiresAt.After(now) {
				expiredStandalone[inst.ID] = true
				if inst.ReusePolicy != core.ReuseEphemeralVM || inst.BoundOrgID != "" {
					policy, unbound := core.ReuseEphemeralVM, ""
					if err := m.st.System().TransitionMachineState(ctx, inst.ID, inst.State, inst.State, store.MachineUpdate{
						ReusePolicy: &policy,
						BoundOrgID:  &unbound,
					}); err == nil {
						inst.ReusePolicy = policy
						inst.BoundOrgID = unbound
					}
				}
				break
			}
		}
	}

	if n, err := m.st.System().ExpireStaleLeases(ctx, now); err == nil {
		rep.ExpiredLeases = n
	}

	// Count active machines per pool so idle reclamation respects pool.MinInstances.
	poolCount := map[string]int{}
	for _, inst := range active {
		poolCount[inst.PoolID]++
	}

	// Track nodes running live Berth application instances and sandboxes so elastic worker VMs are
	// never treated as idle while serving containers or sandboxes. Fail closed on store errors.
	liveByNode := make(map[string][]*core.Instance)
	live, lerr := m.st.System().AllLiveInstances(ctx)
	if lerr != nil {
		return rep, fmt.Errorf("reconcile: list live instances: %w", lerr)
	}
	for i := range live {
		li := &live[i]
		if li.NodeID != "" {
			liveByNode[li.NodeID] = append(liveByNode[li.NodeID], li)
		}
	}
	sandboxBusyByNode, dataSandboxByNode, serr := m.sandboxNodeState(ctx)
	if serr != nil {
		return rep, fmt.Errorf("reconcile: list sandboxes: %w", serr)
	}
	// Read the org-scoped placements at most once per sweep, only if a node faces deletion.
	pins := sync.OnceValues(func() (map[string]bool, error) { return m.dataNodes(ctx) })
	holdsData := func(inst core.MachineInstance, extraErr error) bool {
		return m.holdsData(ctx, inst, liveByNode[inst.NodeID], dataSandboxByNode, extraErr, pins)
	}

	for _, inst := range active {
		pool, hasPool := pools[inst.PoolID]

		// 0. Retry any machine left in deleting state from a previous transient cloud API failure.
		if inst.State == core.MachineDeleting {
			if holdsData(inst, nil) {
				continue
			}
			if err := m.DeleteMachine(ctx, inst.ID); err == nil {
				rep.ReclaimedIdle++
				poolCount[inst.PoolID]--
			}
			continue
		}

		// 1. Stuck booting/creating beyond boot_timeout -> delete immediately.
		if inst.State == core.MachineCreating || inst.State == core.MachineBooting || inst.State == core.MachineIntent {
			timeout := defaultBootTimeout
			if hasPool && pool.BootTimeoutSeconds > 0 {
				timeout = time.Duration(pool.BootTimeoutSeconds) * time.Second
			}
			if now.Sub(inst.CreatedAt) >= timeout && !holdsData(inst, nil) {
				if err := m.DeleteMachine(ctx, inst.ID); err == nil {
					rep.TimedOutBoots++
					poolCount[inst.PoolID]--
				}
			}
			continue
		}

		nodeBusy := inst.BootstrapMode == core.BootstrapBerthNode && (len(liveByNode[inst.NodeID]) > 0 || sandboxBusyByNode[inst.NodeID])
		var nodeSbxErr error
		if inst.BootstrapMode == core.BootstrapBerthNode && inst.NodeID != "" {
			sbxBusy, sbxVol, err := m.checkNodeSandboxes(ctx, inst.NodeID)
			if err != nil {
				nodeSbxErr = err
				nodeBusy = true
			} else {
				if sbxBusy {
					nodeBusy = true
				}
				if sbxVol {
					dataSandboxByNode[inst.NodeID] = true
				}
			}
		}

		// 2. Hard max_lifetime exceeded -> preserve data-holding nodes (without draining them);
		// otherwise drain busy stateless Berth nodes with a 5-minute grace window before force delete.
		if !inst.ExpiresAt.IsZero() && !now.Before(inst.ExpiresAt) {
			if holdsData(inst, nodeSbxErr) {
				continue
			}
			if nodeBusy {
				if inst.State == core.MachineReady {
					_ = m.DrainMachine(ctx, inst.ID)
					continue
				}
				if inst.State == core.MachineDraining && now.Sub(inst.ExpiresAt) < 5*time.Minute {
					continue
				}
			}
			if err := m.DeleteMachine(ctx, inst.ID); err == nil {
				rep.ExpiredLifetime++
				poolCount[inst.PoolID]--
			}
			continue
		}

		leases, err := m.st.System().ActiveLeasesByMachine(ctx, inst.ID, now)
		if err != nil {
			continue
		}
		if len(leases) > 0 {
			continue
		}

		// A standalone runner VM whose lease expired without clean verification is destroyed immediately.
		if expiredStandalone[inst.ID] {
			if err := m.DeleteMachine(ctx, inst.ID); err == nil {
				rep.ReclaimedIdle++
				poolCount[inst.PoolID]--
			}
			continue
		}

		// 3. Draining machine with zero leases and zero live instances -> complete teardown.
		if inst.State == core.MachineDraining {
			if nodeBusy || holdsData(inst, nodeSbxErr) {
				continue
			}
			if err := m.DeleteMachine(ctx, inst.ID); err == nil {
				rep.ReclaimedIdle++
				poolCount[inst.PoolID]--
			}
			continue
		}

		// 4. Ready machine with zero leases -> skip if serving live containers/sandboxes, else apply billing-aware idle policy.
		if inst.State == core.MachineReady && hasPool {
			if nodeBusy {
				_ = m.st.System().TransitionMachineState(ctx, inst.ID, core.MachineReady, core.MachineReady, store.MachineUpdate{LastActiveAt: &now})
				continue
			}
			if poolCount[inst.PoolID] <= pool.MinInstances {
				continue
			}
			if ShouldReclaimIdle(inst, pool, now) && !holdsData(inst, nodeSbxErr) {
				if err := m.DeleteMachine(ctx, inst.ID); err == nil {
					rep.ReclaimedIdle++
					poolCount[inst.PoolID]--
				}
			}
		}
	}

	// 5. Orphan cloud VM sweep across all enabled providers.
	panelID, err := m.PanelID(ctx)
	if err != nil {
		return rep, err
	}
	providers, err := m.st.System().ListCloudProviders(ctx)
	if err != nil {
		return rep, err
	}
	// Collect regions per provider so region-scoped drivers (AWS, OCI) scan every configured pool region.
	providerRegions := map[string]map[string]bool{}
	for _, pool := range poolsSlice {
		if pool.Region == "" {
			continue
		}
		if providerRegions[pool.ProviderID] == nil {
			providerRegions[pool.ProviderID] = map[string]bool{}
		}
		providerRegions[pool.ProviderID][pool.Region] = true
	}

	for _, prov := range providers {
		if !prov.Enabled {
			continue
		}
		drv, err := m.buildDriver(&prov)
		if err != nil {
			m.log.Warn("orphan sweep build provider failed", "provider", prov.ID, "err", err)
			continue
		}
		labels := map[string]string{"berth-panel": panelID}
		var cloudList []cloudprov.Instance
		if rl, ok := drv.(cloudprov.RegionalLister); ok && len(providerRegions[prov.ID]) > 0 {
			seen := map[string]bool{}
			regions := []string{""} // empty string scans provider's default region
			for r := range providerRegions[prov.ID] {
				regions = append(regions, r)
			}
			for _, reg := range regions {
				part, rerr := rl.ListInstancesInRegion(ctx, reg, labels)
				if rerr != nil {
					m.log.Warn("orphan sweep list instances in region failed", "provider", prov.ID, "region", reg, "err", rerr)
					continue
				}
				for _, ci := range part {
					if !seen[ci.ID] {
						seen[ci.ID] = true
						cloudList = append(cloudList, ci)
					}
				}
			}
		} else {
			cloudList, err = drv.ListInstances(ctx, labels)
			if err != nil {
				m.log.Warn("orphan sweep list instances failed", "provider", prov.ID, "err", err)
				continue
			}
		}
		for _, ci := range cloudList {
			if ci.State == "terminated" || ci.State == "stopping" {
				continue
			}
			rec, err := m.st.System().MachineByProviderID(ctx, prov.ID, ci.ID)
			if err != nil && !errors.Is(err, core.ErrNotFound) {
				m.log.Warn("cannot verify orphaned cloud VM; keeping it", "provider", prov.ID, "cloud_instance", ci.ID, "err", err)
				continue
			}
			if err == nil && !rec.State.IsTerminal() {
				// Clouds like Vultr assign main_ip asynchronously after CreateInstance returns 0.0.0.0.
				if rec.PublicIP == "" && ci.PublicIP != "" && ci.PublicIP != "0.0.0.0" {
					pubIP := ci.PublicIP
					_ = m.st.System().TransitionMachineState(ctx, rec.ID, rec.State, rec.State, store.MachineUpdate{PublicIP: &pubIP})
				}
				continue
			}
			// Grace window for a VM being created concurrently right now.
			if !ci.CreatedAt.IsZero() && now.Sub(ci.CreatedAt) < orphanCreationGrace {
				continue
			}
			if err == nil && holdsData(*rec, nil) {
				continue
			}
			// Only a confirmed missing or terminal record is eligible for orphan cleanup.
			m.log.Warn("deleting orphaned cloud VM", "provider", prov.ID, "cloud_instance", ci.ID, "name", ci.Name)
			if err := drv.DeleteInstance(ctx, ci.ID); err == nil {
				rep.OrphansDeleted++
				m.emitAlert(ctx, "cloud.orphan_deleted",
					fmt.Sprintf("Deleted orphaned cloud VM %s (%s) on provider %s (%s)", ci.Name, ci.ID, prov.Name, prov.Kind),
					map[string]any{"provider_id": prov.ID, "provider_kind": prov.Kind, "cloud_instance_id": ci.ID, "name": ci.Name})
			}
		}
	}

	// 6. Warm pool maintenance: top up enabled berth_node pools with min_instances > active count when kill switch is off.
	ks, ksErr := m.KillSwitch(ctx)
	if ksErr == nil && !ks.Paused {
		for _, pool := range poolsSlice {
			if !pool.Enabled || pool.MinInstances <= 0 || pool.BootstrapMode == core.BootstrapStandaloneRunner {
				continue
			}
			target := pool.MinInstances
			if pool.MaxInstances > 0 && target > pool.MaxInstances {
				target = pool.MaxInstances
			}
			deficit := target - poolCount[pool.ID]
			if deficit <= 0 {
				continue
			}
			if deficit > maxWarmProvisionPerSweep {
				deficit = maxWarmProvisionPerSweep
			}
			for i := 0; i < deficit; i++ {
				if _, err := m.ProvisionMachine(ctx, ProvisionRequest{PoolID: pool.ID}); err != nil {
					m.log.Warn("warm pool min_instances provision failed", "pool", pool.ID, "err", err)
					break
				}
				poolCount[pool.ID]++
				rep.WarmedInstances++
			}
		}
	}
	return rep, nil
}

// ShouldReclaimIdle decides if an idle ready machine should be terminated at now,
// accounting for per-second vs per-hour cloud billing boundaries and standalone reuse policies.
func ShouldReclaimIdle(inst core.MachineInstance, pool core.MachinePool, now time.Time) bool {
	// Ephemeral standalone runners that already finished a job are always reclaimed immediately.
	if inst.BootstrapMode == core.BootstrapStandaloneRunner && inst.ReusePolicy == core.ReuseEphemeralVM && inst.JobsCompleted > 0 {
		return true
	}
	idleTTL := time.Duration(pool.IdleTTLSeconds) * time.Second
	if idleTTL <= 0 {
		idleTTL = defaultIdleTTL
	}
	lastAct := inst.LastActiveAt
	if lastAct.IsZero() {
		lastAct = inst.ReadyAt
	}
	if lastAct.IsZero() {
		lastAct = inst.CreatedAt
	}
	idleFor := now.Sub(lastAct)

	switch pool.BillingUnit {
	case core.BillingHour:
		// Align teardown to 5 minutes before the next billable hour boundary so paid
		// hourly capacity (e.g. Vultr) stays warm to absorb more jobs at $0 marginal cost.
		elapsed := now.Sub(inst.CreatedAt)
		if elapsed < 0 {
			elapsed = 0
		}
		remInHour := time.Hour - (elapsed % time.Hour)
		if remInHour > hourlyReclaimBuffer {
			return false
		}
		// Near the hourly boundary: reclaim if idle at all (or >= idleTTL / completed at least 1 job).
		return idleFor >= idleTTL || inst.JobsCompleted > 0 || elapsed >= time.Hour-hourlyReclaimBuffer
	default:
		// Per-second billing (e.g. GCP Spot): reclaim once idle_ttl has elapsed.
		return idleFor >= idleTTL
	}
}

// ShouldKeepHourlyWarm reports whether a same_org_hourly standalone runner VM should wait for
// more jobs from its bound org instead of shutting down right now.
func ShouldKeepHourlyWarm(inst core.MachineInstance, now time.Time) bool {
	if inst.BootstrapMode != core.BootstrapStandaloneRunner || inst.ReusePolicy != core.ReuseSameOrgHourly {
		return false
	}
	if inst.State != core.MachineReady {
		return false
	}
	if !inst.ExpiresAt.IsZero() && now.Add(hourlyReclaimBuffer).After(inst.ExpiresAt) {
		return false
	}
	elapsed := now.Sub(inst.CreatedAt)
	if elapsed < 0 {
		elapsed = 0
	}
	remInHour := time.Hour - (elapsed % time.Hour)
	return remInHour > hourlyReclaimBuffer
}
