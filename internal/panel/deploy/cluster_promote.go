package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// A replicated Redis whose primary's node stays offline past OfflineGrace has no writable
// member: HAProxy, and in forwarder mode the agents' forwarders (cluster_forwarder.go), only
// route to role:master, so they follow a promoted replica by its ROLE reply. promoteRedisPrimaries makes the most advanced
// replica the primary. It promotes only when every reachable replica has lost its link to the
// primary too, so a panel that merely lost contact with a node never creates a second primary.
// Writes the old primary acknowledged but had not yet streamed are lost (Redis replicates
// asynchronously). fenceRedisPrimaries demotes the old primary when its node returns.

// promoteRedisPrimaries promotes a replica of every replicated Redis whose recorded primary is
// on the offline node. errFailoverPending means a promotion must wait (a deployment runs, or a
// replica still reaches the primary) and the failover retries.
func (o *Orchestrator) promoteRedisPrimaries(ctx context.Context, nodeID string, live []core.Instance) error {
	var errs []error
	pending := false
	for _, k := range redisClusters(ctx, o, live, func(i core.Instance) bool { return i.NodeID == nodeID }) {
		err := o.promoteRedis(ctx, k, nodeID, live)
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

type redisTarget struct {
	os  store.OrgStore
	svc *core.Service
	env string
	any core.Instance // an instance of the cluster, to claim its deployment slot
}

// redisClusters lists the replicated Redis services with a member instance matching pick.
func redisClusters(ctx context.Context, o *Orchestrator, live []core.Instance, pick func(core.Instance) bool) []redisTarget {
	return replicatedClusters(ctx, o, live, "redis", pick)
}

// replicatedClusters lists the replicated databases of kind with a member instance matching pick.
func replicatedClusters(ctx context.Context, o *Orchestrator, live []core.Instance, kind string, pick func(core.Instance) bool) []redisTarget {
	seen := map[string]bool{}
	var out []redisTarget
	for _, i := range live {
		k := i.OrgID + "|" + i.ServiceID + "|" + i.EnvironmentID
		if i.Member == databases.ProxyMember || !pick(i) || seen[k] {
			continue
		}
		seen[k] = true
		os := o.store.Org(i.OrgID)
		svc, err := os.Service(ctx, i.ServiceID)
		if err != nil {
			if !errors.Is(err, core.ErrNotFound) {
				o.log.Warn("database failover: load service", "service", i.ServiceID, "err", err)
			}
			continue
		}
		// A paused cluster is stopped on purpose: no member is promoted in the primary's place.
		if svc.Deleting || svc.Paused || !databases.Replicated(svc) || svc.Source.DatabaseKind != kind {
			continue
		}
		out = append(out, redisTarget{os: os, svc: svc, env: i.EnvironmentID, any: i})
	}
	return out
}

// redisMembers loads the members and, for each, its running instance from live.
func redisMembers(ctx context.Context, k redisTarget, live []core.Instance) ([]core.DBMember, map[int]*core.Instance, []string, error) {
	ms, err := k.os.DBMembers(ctx, k.svc.ID, k.env)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("load the database members: %w", err)
	}
	inst := map[int]*core.Instance{}
	var aliases []string
	for _, m := range ms {
		aliases = append(aliases, databases.MemberAlias(k.svc.Slug, m.Ordinal))
		for j := range live {
			i := &live[j]
			if i.OrgID == k.svc.OrgID && i.ServiceID == k.svc.ID && i.EnvironmentID == k.env && i.Member == m.Ordinal && i.NodeID == m.NodeID {
				inst[m.Ordinal] = i
			}
		}
	}
	return ms, inst, aliases, nil
}

func (o *Orchestrator) redisControl(ctx context.Context, inst *core.Instance, op, target string, members []string) (*agentpb.DatabaseControlResult, error) {
	return o.memberControl(ctx, "redis", inst, op, target, members)
}

func (o *Orchestrator) memberControl(ctx context.Context, kind string, inst *core.Instance, op, target string, members []string) (*agentpb.DatabaseControlResult, error) {
	return o.memberControlAt(ctx, kind, inst, op, target, "", members)
}

func (o *Orchestrator) memberControlAt(ctx context.Context, kind string, inst *core.Instance, op, target, position string, members []string) (*agentpb.DatabaseControlResult, error) {
	cctx, cancel := context.WithTimeout(ctx, databaseControlTimeout(op))
	defer cancel()
	res, err := o.call(cctx, inst.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_DatabaseControl{DatabaseControl: &agentpb.DatabaseControl{
		ContainerId: inst.ContainerID, InstanceId: inst.ID, OrgId: inst.OrgID, ServiceId: inst.ServiceID, EnvironmentId: inst.EnvironmentID,
		Kind: kind, Op: op, Target: target, Members: members, Position: position,
	}}})
	if err != nil {
		return nil, fmt.Errorf("%s on instance %s: %w", op, inst.ID, err)
	}
	if res.GetDatabaseControl() == nil {
		return &agentpb.DatabaseControlResult{}, nil
	}
	return res.GetDatabaseControl(), nil
}

func (o *Orchestrator) promoteRedis(ctx context.Context, k redisTarget, offline string, live []core.Instance) error {
	// The deployment slot keeps a deployment from switching the primary at the same time.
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
	target, best, promoted, streaming := -1, uint64(0), -1, false
	targetRank := 0
	for _, m := range ms {
		i := inst[m.Ordinal]
		if m.Role == core.DBPrimary || i == nil || i.NodeID == offline || !o.connected(i.NodeID) {
			continue
		}
		st, err := o.redisControl(ctx, i, "status", "", aliases)
		if err != nil {
			// It may still stream from the primary: promoting another could make a second one.
			o.log.Warn("redis failover: replica status; not promoting", "service", k.svc.ID, "member", m.Ordinal, "err", err)
			return errFailoverPending
		}
		if st.GetRole() == "primary" {
			// A previous attempt promoted it but could not record it. Every other replica is still
			// read: one that streams from the old primary means that primary is alive after all.
			promoted = m.Ordinal
			continue
		}
		if st.GetReady() {
			// It still streams from the primary, so the primary is alive and only the panel lost it.
			o.log.Warn("redis failover: a replica still reaches the primary; not promoting", "service", k.svc.ID, "member", m.Ordinal)
			streaming = true
			continue
		}
		pos, _ := strconv.ParseUint(st.GetPosition(), 10, 64)
		if rank := o.promotionRank(ctx, k.svc, i.NodeID); target < 0 || betterPromotion(rank, pos, targetRank, best) {
			target, best, targetRank = m.Ordinal, pos, rank
		}
	}
	if streaming {
		if promoted >= 0 {
			// An earlier attempt promoted too soon: hand the member back to the live primary.
			old := databases.MemberAlias(k.svc.Slug, ms[primary].Ordinal)
			if _, err := o.redisControl(context.WithoutCancel(ctx), inst[promoted], "follow", old, aliases); err != nil {
				return fmt.Errorf("return member %d to the live primary: %w", promoted, err)
			}
			o.log.Warn("redis failover: returned an unrecorded promotion to the live primary", "service", k.svc.ID, "member", promoted)
		}
		return errFailoverPending
	}
	if promoted >= 0 {
		target, targetRank = promoted, o.promotionRank(ctx, k.svc, inst[promoted].NodeID)
	}
	if target < 0 {
		return errors.New("no replica on a connected node answers")
	}
	if o.connected(offline) {
		return nil // back while the replicas were read: fenceRedisPrimaries has nothing to undo
	}
	to := databases.MemberAlias(k.svc.Slug, target)
	// From here the promotion completes even if the node returns and cancels the failover: a
	// promoted member that is not recorded would leave two primaries nobody fences.
	ctx = context.WithoutCancel(ctx)
	st, err := o.redisControl(ctx, inst[target], "promote", "", aliases)
	if err != nil {
		return err
	}
	if st.GetRole() != "primary" {
		return fmt.Errorf("member %d reports %s after promotion", target, st.GetRole())
	}
	rctx, cancel := context.WithTimeout(ctx, controlTimeout)
	err = k.os.SetDBPrimary(rctx, k.svc.ID, k.env, target)
	cancel()
	if err != nil {
		return fmt.Errorf("record member %d as the primary: %w", target, err)
	}
	if o.connected(offline) {
		// It returned during the promotion; its own fence may have read the old record.
		fctx, cancel := context.WithTimeout(ctx, 2*controlTimeout)
		if err := o.fenceRedisPrimaries(fctx, offline); err != nil {
			// Its own hello keeps retrying the fence.
			o.log.Warn("redis fence", "node", offline, "err", err)
		}
		cancel()
	}
	o.log.Warn("redis failover: promoted a replica", "service", k.svc.ID, "environment", k.env, "member", target, "offline_node", offline)
	if targetRank == 0 {
		o.log.Warn("redis failover: the most advanced replica is outside the deployment regions, so the primary is too; the next deployment switches it over into them",
			"service", k.svc.ID, "environment", k.env, "member", target, "regions", k.svc.DeploymentRegions)
	}
	var errs []error
	for _, m := range ms {
		if i := inst[m.Ordinal]; m.Ordinal != target && m.NodeID != offline && i != nil && o.connected(i.NodeID) {
			if _, err := o.redisControl(ctx, i, "follow", to, aliases); err != nil {
				errs = append(errs, err)
			}
		}
	}
	// The promotion holds; a replica that could not be re-pointed is fixed by its next deployment.
	if err := errors.Join(errs...); err != nil {
		o.log.Warn("redis failover: re-point replicas", "service", k.svc.ID, "err", err)
	}
	// Gateways, KV and queue entries name the recorded primary: re-push them now instead of at
	// the next periodic resync.
	o.backendsChanged(ctx, k.os, k.svc, k.env)
	return nil
}

// fenceRedisPrimaries runs when a node reconnects: a member on it that is recorded as a replica
// but still runs as a primary (it was promoted away from while offline) follows the recorded
// primary, so HAProxy and the agents' forwarders stop seeing two masters.
func (o *Orchestrator) fenceRedisPrimaries(ctx context.Context, nodeID string) error {
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		return fmt.Errorf("load instances: %w", err)
	}
	var errs []error
	for _, k := range redisClusters(ctx, o, live, func(i core.Instance) bool { return i.NodeID == nodeID }) {
		if err := o.fenceRedis(ctx, k, nodeID, live); err != nil {
			errs = append(errs, fmt.Errorf("service %s: %w", k.svc.ID, err))
		}
	}
	return errors.Join(errs...)
}

// fenceRedisUntilDone retries the fence of a reconnected node until it succeeds, the node leaves
// again or the panel stops: a container that is not ready at hello must not stay a second primary.
func (o *Orchestrator) fenceRedisUntilDone(nodeID string) {
	for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
		fctx, cancel := context.WithTimeout(o.runCtx, 2*controlTimeout)
		err := o.fenceRedisPrimaries(fctx, nodeID)
		cancel()
		if err == nil {
			return
		}
		o.log.Warn("redis fence: retrying", "node", nodeID, "err", err)
		select {
		case <-o.runCtx.Done():
			return
		case <-time.After(wait):
		}
		if !o.connected(nodeID) {
			return // the next hello fences again
		}
	}
}

func (o *Orchestrator) fenceRedis(ctx context.Context, k redisTarget, nodeID string, live []core.Instance) error {
	ms, inst, aliases, err := redisMembers(ctx, k, live)
	if err != nil {
		return err
	}
	primary := slices.IndexFunc(ms, func(m core.DBMember) bool { return m.Role == core.DBPrimary })
	if primary < 0 {
		return nil
	}
	if ms[primary].NodeID == nodeID {
		// The record still names the returning member, but a promotion may have run without being
		// recorded. A member elsewhere that answers as primary took writes since: it stays primary.
		for _, m := range ms {
			i := inst[m.Ordinal]
			if m.NodeID == nodeID || i == nil || !o.connected(i.NodeID) {
				continue
			}
			if st, err := o.redisControl(ctx, i, "status", "", aliases); err == nil && st.GetRole() == "primary" {
				if err := k.os.SetDBPrimary(ctx, k.svc.ID, k.env, m.Ordinal); err != nil {
					return fmt.Errorf("record member %d as the primary: %w", m.Ordinal, err)
				}
				o.log.Warn("redis fence: recorded a promoted member", "service", k.svc.ID, "member", m.Ordinal)
				if ms, inst, aliases, err = redisMembers(ctx, k, live); err != nil {
					return err
				}
				primary = slices.IndexFunc(ms, func(m core.DBMember) bool { return m.Role == core.DBPrimary })
				break
			}
		}
	}
	to := databases.MemberAlias(k.svc.Slug, ms[primary].Ordinal)
	var errs []error
	for _, m := range ms {
		i := inst[m.Ordinal]
		if m.Role == core.DBPrimary || i == nil || i.NodeID != nodeID {
			continue
		}
		st, err := o.redisControl(ctx, i, "status", "", aliases)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if st.GetRole() != "primary" {
			continue
		}
		if _, err := o.redisControl(ctx, i, "follow", to, aliases); err != nil {
			errs = append(errs, err)
			continue
		}
		o.log.Warn("redis fence: demoted a former primary", "service", k.svc.ID, "member", m.Ordinal, "primary", ms[primary].Ordinal)
	}
	return errors.Join(errs...)
}
