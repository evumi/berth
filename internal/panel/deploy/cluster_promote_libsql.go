package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// A replicated D2 database (libSQL) whose primary's node stays offline past OfflineGrace takes
// no writes: its replicas forward every write to the primary. sqld cannot change a running
// member's role, so promoteLibSQLPrimaries records the most advanced replica as the primary and
// queues a deployment, which restarts that member as the primary and the other replicas on it
// (libsqlRecover). As with Redis it promotes only when no reachable replica still reaches the
// primary: each replica forwards a rolled-back write transaction, signed with a token that
// expires in a minute, over its replication link (the agent's libSQL probe). Writes the old primary acknowledged but had not yet shipped are
// lost (replication is asynchronous). When the node returns, fenceLibSQLPrimaries blocks writes
// on the old primary and queues a deployment that copies the new primary to it.

func (o *Orchestrator) promoteLibSQLPrimaries(ctx context.Context, nodeID string, live []core.Instance) error {
	var errs []error
	pending := false
	for _, k := range replicatedClusters(ctx, o, live, "libsql", func(i core.Instance) bool { return i.NodeID == nodeID }) {
		err := o.promoteLibSQL(ctx, k, nodeID, live)
		switch {
		case errors.Is(err, errFailoverPending):
			pending = true
		case err != nil:
			errs = append(errs, fmt.Errorf("promote a replica of %s: %w", k.svc.ID, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if pending {
		return errFailoverPending
	}
	return nil
}

func (o *Orchestrator) promoteLibSQL(ctx context.Context, k redisTarget, offline string, live []core.Instance) error {
	ctx, release, _ := o.claimRecovery(ctx, k.any)
	if release == nil {
		return errFailoverPending
	}
	defer release()
	ms, inst, aliases, err := redisMembers(ctx, k, live)
	if err != nil {
		return err
	}
	primary := slices.IndexFunc(ms, func(m core.DBMember) bool { return m.Role == core.DBPrimary })
	if primary < 0 || ms[primary].NodeID != offline {
		return nil
	}
	token, err := o.libsqlProbeToken(ctx, k)
	if err != nil {
		return err
	}
	target, best, targetIn := -1, uint64(0), false
	probed := map[int]bool{}
	for _, m := range ms {
		i := inst[m.Ordinal]
		if m.Role == core.DBPrimary || i == nil || i.NodeID == offline || !o.connected(i.NodeID) {
			continue
		}
		if m.Role == core.DBSyncing {
			continue // waits to be copied again; its data is no candidate
		}
		probed[m.Ordinal] = true
		st, err := o.memberControl(ctx, "libsql", i, "status", "", aliases)
		if err != nil {
			o.log.Warn("libsql failover: replica status; not promoting", "service", k.svc.ID, "member", m.Ordinal, "err", err)
			return errFailoverPending
		}
		probe, err := o.memberControlAt(ctx, "libsql", i, "probe", "", token, aliases)
		if err != nil {
			o.log.Warn("libsql failover: replica probe; not promoting", "service", k.svc.ID, "member", m.Ordinal, "err", err)
			return errFailoverPending
		}
		if probe.GetReady() {
			// It still reaches the primary, so the primary is alive and only the panel lost it.
			o.log.Warn("libsql failover: a replica still reaches the primary; not promoting", "service", k.svc.ID, "member", m.Ordinal)
			return errFailoverPending
		}
		pos, _ := strconv.ParseUint(st.GetPosition(), 10, 64)
		if in := o.nodeInRegions(ctx, k.svc, i.NodeID); target < 0 || betterPromotion(in, pos, targetIn, best) {
			target, best, targetIn = m.Ordinal, pos, in
		}
	}
	if target < 0 {
		return errors.New("no replica on a connected node answers")
	}
	if o.connected(offline) {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	// Queued first: the claimed slot keeps it waiting until the primary is recorded, and a
	// failed record cancels it. The other way round a lost queue would leave the new primary
	// recorded but running as a replica until someone deploys.
	d, err := o.queueClusterDeploy(ctx, k.os, k.svc, k.env)
	if err != nil {
		return err
	}
	// The old primary may hold writes the new one never got, and a member nobody probed may be
	// ahead of it: both copy the new primary again (replace reads the stored role), whatever
	// state their containers come back in. Recorded with the primary, so neither is forgotten.
	rctx, cancel := context.WithTimeout(ctx, controlTimeout)
	err = o.store.Tx(rctx, func(tx store.Store) error {
		os := tx.Org(k.svc.OrgID)
		if err := os.SetDBPrimary(rctx, k.svc.ID, k.env, target); err != nil {
			return err
		}
		for _, m := range ms {
			if m.Ordinal == target || probed[m.Ordinal] || m.Role == core.DBSyncing {
				continue
			}
			m.Role = core.DBSyncing
			if err := os.PutDBMember(rctx, &m); err != nil {
				return err
			}
		}
		return nil
	})
	cancel()
	if err != nil {
		_ = k.os.UpdateDeploymentStatus(ctx, d.ID, core.DeployQueued, core.DeployCancelled, "the new primary could not be recorded", o.cfg.Now())
		return fmt.Errorf("record member %d as the primary: %w", target, err)
	}
	o.event(ctx, k.os, d.ID, core.DeployQueued, fmt.Sprintf("Queued to restart database member %d as the primary: the primary's node %s has been offline for more than %s.", target, offline, o.cfg.OfflineGrace))
	o.log.Warn("libsql failover: promoted a replica", "service", k.svc.ID, "environment", k.env, "member", target, "offline_node", offline)
	if !targetIn {
		o.event(ctx, k.os, d.ID, core.DeployQueued, fmt.Sprintf("No replica in the deployment regions %s could take over, so member %d, outside them, becomes the primary; a libSQL database cannot move its members by replication (data migration required).", strings.Join(k.svc.DeploymentRegions, ", "), target))
	}
	return nil
}

// libsqlProbeToken mints the read-only token a replica's probe authenticates with.
func (o *Orchestrator) libsqlProbeToken(ctx context.Context, k redisTarget) (string, error) {
	box, ok := o.secrets.(databases.KeyOpener)
	if !ok {
		return "", errors.New("database key decryption is unavailable")
	}
	priv, _, err := databases.OpenSigningKey(ctx, box, k.os, k.svc.ID, k.env)
	if err != nil {
		return "", fmt.Errorf("could not open the database signing key: %w", err)
	}
	defer clear(priv)
	return databases.MintToken(priv, "ro", o.cfg.Now(), time.Minute), nil
}

// queueClusterDeploy queues a redeploy of the live version.
func (o *Orchestrator) queueClusterDeploy(ctx context.Context, os store.OrgStore, svc *core.Service, env string) (*core.Deployment, error) {
	d := &core.Deployment{
		ID: newID("dep_"), OrgID: svc.OrgID, ProjectID: svc.ProjectID, ServiceID: svc.ID,
		EnvironmentID: env, Status: core.DeployQueued, Trigger: "config", CreatedAt: o.cfg.Now(),
	}
	o.keepImage(ctx, os, d)
	if err := os.CreateDeployment(ctx, d); err != nil {
		return nil, fmt.Errorf("queue a redeploy of %s: %w", svc.ID, err)
	}
	return d, nil
}

// fenceLibSQLPrimaries runs when a node reconnects: a member on it that is recorded as a replica
// but still runs as a primary (promoted away from while offline) stops taking writes at once,
// and a deployment copies the current primary to it.
func (o *Orchestrator) fenceLibSQLPrimaries(ctx context.Context, nodeID string) error {
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return fmt.Errorf("load instances: %w", err)
	}
	var errs []error
	for _, k := range replicatedClusters(ctx, o, live, "libsql", func(i core.Instance) bool { return i.NodeID == nodeID }) {
		if err := o.fenceLibSQL(ctx, k, nodeID, live); err != nil {
			errs = append(errs, fmt.Errorf("service %s: %w", k.svc.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (o *Orchestrator) fenceLibSQL(ctx context.Context, k redisTarget, nodeID string, live []core.Instance) error {
	ms, inst, aliases, err := redisMembers(ctx, k, live)
	if err != nil {
		return err
	}
	stale := false
	for _, m := range ms {
		i := inst[m.Ordinal]
		if m.Role == core.DBPrimary || i == nil || i.NodeID != nodeID {
			continue
		}
		st, err := o.memberControl(ctx, "libsql", i, "status", "", aliases)
		if err != nil {
			return err
		}
		if st.GetRole() != "primary" {
			continue
		}
		if _, err := o.memberControl(ctx, "libsql", i, "fence", "", aliases); err != nil {
			return err
		}
		o.log.Warn("libsql fence: blocked writes on a former primary", "service", k.svc.ID, "member", m.Ordinal)
		stale = true
	}
	if !stale {
		return nil
	}
	ds, err := k.os.Deployments(ctx, k.svc.ID, k.env, 5)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if !d.Status.Terminal() {
			return nil // that deployment replaces it
		}
	}
	d, err := o.queueClusterDeploy(ctx, k.os, k.svc, k.env)
	if err != nil {
		return err
	}
	o.event(ctx, k.os, d.ID, core.DeployQueued, fmt.Sprintf("Queued to copy the primary to the former primary on node %s, which returned after a failover.", nodeID))
	o.Kick()
	return nil
}

// fenceLibSQLUntilDone retries like fenceRedisUntilDone.
func (o *Orchestrator) fenceLibSQLUntilDone(nodeID string) {
	for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
		fctx, cancel := context.WithTimeout(o.runCtx, 2*controlTimeout)
		err := o.fenceLibSQLPrimaries(fctx, nodeID)
		cancel()
		if err == nil {
			return
		}
		o.log.Warn("libsql fence: retrying", "node", nodeID, "err", err)
		select {
		case <-o.runCtx.Done():
			return
		case <-time.After(wait):
		}
		if !o.connected(nodeID) {
			return
		}
	}
}
