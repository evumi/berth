package deploy

import (
	"context"
	"maps"
	"slices"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

const platformResolverMigrationNote = "Queued to migrate this platform-managed service to the agent resolver, reusing its live image and persistent volumes so the environment can retire HAProxy."

// Hidden platform services cannot be redeployed through service CRUD. Leaving their old
// containers untouched would keep an environment on HAProxy indefinitely after an upgrade.
func (o *Orchestrator) migratePlatformResolvers(ctx context.Context, live []core.Instance) {
	f := o.forwarders()
	if f == nil {
		return
	}
	groups := map[string][]core.Instance{}
	for _, i := range live {
		if i.State == core.InstanceHealthy {
			key := i.OrgID + "|" + i.ServiceID + "|" + i.EnvironmentID
			groups[key] = append(groups[key], i)
		}
	}
	queuedEnvs := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		instances := groups[key]
		first := instances[0]
		if ctx.Err() != nil {
			return
		}
		if queuedEnvs[first.EnvironmentID] {
			continue
		}
		os := o.store.Org(first.OrgID)
		svc, err := os.Service(ctx, first.ServiceID)
		if err != nil || svc.Deleting || (svc.Platform != core.PlatformStorage && svc.Platform != core.PlatformValkey) {
			continue
		}
		ready, legacy := true, false
		for _, i := range instances {
			if !o.connected(i.NodeID) || !f.SupportsDBForwarder(i.NodeID) {
				ready = false
				break
			}
			if dp, ok := f.(dataplaneHealthSource); ok && dp.DataplaneDown(i.NodeID) {
				ready = false
				break
			}
			reports, known := f.LegacyResolvers(i.NodeID)
			if !known {
				ready = false
				break
			}
			for _, report := range reports {
				if report.GetEnvId() == i.EnvironmentID && slices.Contains(report.GetInstanceIds(), i.ID) {
					legacy = true
				}
			}
		}
		if !ready || !legacy {
			continue
		}
		if o.queuePlatformResolverMigration(ctx, first) {
			queuedEnvs[first.EnvironmentID] = true
		}
	}
}

func (o *Orchestrator) queuePlatformResolverMigration(ctx context.Context, instance core.Instance) bool {
	ctx, release, _ := o.claimRecovery(ctx, instance)
	if release == nil {
		return false
	}
	defer release()
	queued := false
	err := o.store.Tx(ctx, func(st store.Store) error {
		os := st.Org(instance.OrgID)
		fresh, err := os.Instance(ctx, instance.ID)
		if err != nil {
			return err
		}
		if fresh.State != core.InstanceHealthy || fresh.ContainerID != instance.ContainerID || fresh.ServiceID != instance.ServiceID || fresh.EnvironmentID != instance.EnvironmentID {
			return nil
		}
		svc, err := os.Service(ctx, instance.ServiceID)
		if err != nil {
			return err
		}
		if svc.Deleting || (svc.Platform != core.PlatformStorage && svc.Platform != core.PlatformValkey) {
			return nil
		}
		env, err := os.Environment(ctx, instance.EnvironmentID)
		if err != nil {
			return err
		}
		if env.ProjectID != svc.ProjectID || env.Status == core.EnvDeleted || env.Status == core.EnvArchiving || env.Status == core.EnvArchived || env.Status == core.EnvPending {
			return nil
		}
		current, err := os.LiveDeployment(ctx, svc.ID, env.ID)
		if err != nil {
			return err
		}
		latest, err := os.Deployments(ctx, svc.ID, env.ID, 1)
		if err != nil {
			return err
		}
		// A queued, running, failed or cancelled attempt needs no second automatic restart.
		// The persisted comparison also prevents retries after a panel restart.
		if len(latest) != 1 || latest[0].ID != current.ID || current.Status != core.DeployLive || current.Image == "" {
			return nil
		}
		// Live deployment events are retained. If container creation still could not install
		// the resolver, a successful restart must not cause another restart every 30 seconds.
		events, err := os.DeployEvents(ctx, current.ID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(events, func(e core.DeployEvent) bool { return e.Message == platformResolverMigrationNote }) {
			return nil
		}
		d := &core.Deployment{
			ID: newID("dep_"), OrgID: svc.OrgID, ProjectID: svc.ProjectID,
			ServiceID: svc.ID, EnvironmentID: env.ID, Status: core.DeployQueued,
			Trigger: "config", CreatedAt: o.cfg.Now(), Image: current.Image,
			ImageArch: current.ImageArch, CommitSHA: current.CommitSHA, CommitMessage: current.CommitMessage,
		}
		if err := os.CreateDeployment(ctx, d); err != nil {
			return err
		}
		if err := os.AddDeployEvent(ctx, &core.DeployEvent{
			DeploymentID: d.ID, At: d.CreatedAt, Status: core.DeployQueued,
			Message: platformResolverMigrationNote,
		}); err != nil {
			return err
		}
		queued = true
		return nil
	})
	if err != nil {
		o.log.Warn("platform resolver migration: could not queue deployment", "service", instance.ServiceID, "environment", instance.EnvironmentID, "err", err)
		return false
	}
	if queued {
		o.Kick()
	}
	return queued
}
