package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

const (
	// inspectTimeout bounds asking a node whether a container runs.
	inspectTimeout = 15 * time.Second
	// memberRetryDelay is how often restartMembersLater looks whether the deployment is over.
	memberRetryDelay = 10 * time.Second
)

// dropExited takes members whose container does not run out of the cluster's running members:
// the panel keeps such an instance as healthy, and its containers all exit when the engine
// stops. Without this a deployment takes an exited primary for a running one and waits for
// replicas to follow it. recoverPrimary then starts the recorded primary first, on its volume,
// and the replicas are replaced after it.
func (c *cluster) dropExited(ctx context.Context) error {
	if c.kind == "mongodb" {
		return nil // elects its primary itself; its members are started in place (recoverableRun)
	}
	for _, m := range c.members {
		if m.PromotionPending {
			return nil // recoverPrimary reads from a missing target that it never ran as the primary
		}
	}
	for _, o := range c.ordinals() {
		if c.inst[o] == nil || !c.r.o.containerGone(ctx, *c.inst[o]) {
			continue
		}
		c.r.event(ctx, "", fmt.Sprintf("Database member %d is not running; Berth starts it again on its volume.", o))
		if err := c.stopMember(context.WithoutCancel(ctx), o); err != nil {
			return err
		}
		if c.kind == "libsql" && c.members[o].Role == core.DBReplica {
			// Its role can no longer be read, and it may be a former primary with writes of its
			// own (replace): it copies the primary again.
			c.members[o].Role = core.DBSyncing
		}
	}
	return nil
}

// containerGone reports whether i's node says that its container exited or does not exist. A
// node that does not answer is unknown, not evidence.
func (o *Orchestrator) containerGone(ctx context.Context, i core.Instance) bool {
	if i.ContainerID == "" || !o.connected(i.NodeID) {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	res, err := o.agents.Send(cctx, i.NodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_RecoverContainer{
		RecoverContainer: &agentpb.RecoverContainer{InstanceId: i.ID, ContainerId: i.ContainerID, InspectOnly: true},
	}})
	if err != nil || !res.GetOk() {
		return false
	}
	switch res.GetRecoverContainer().GetOutcome() {
	case "exited", "not_found":
		return true
	}
	return false
}

// deploying reports a deployment that has started and is not over.
func deploying(d core.Deployment) bool { return d.InProgress() && d.Status != core.DeployQueued }

// restartMembersLater looks again at members that stopped while a deployment of their database
// was in progress. That deployment may have passed them already, or fail and leave them down,
// and nothing else starts them (recoverableRun).
func (o *Orchestrator) restartMembersLater(node core.Node, members []core.Instance) {
	k := members[0].ServiceID + "|" + members[0].EnvironmentID + "|" + node.ID
	o.recoverMu.Lock()
	if o.membersLater == nil {
		o.membersLater = map[string][]core.Instance{}
	}
	waiting := len(o.membersLater[k]) > 0
	o.membersLater[k] = append(o.membersLater[k], members...)
	o.recoverMu.Unlock()
	if waiting {
		return
	}
	o.bg.Go(func() {
		for {
			if o.cfg.Sleep(o.runCtx, memberRetryDelay) != nil {
				return
			}
			o.recoverMu.Lock()
			all := o.membersLater[k]
			o.recoverMu.Unlock()
			os := o.store.Org(all[0].OrgID)
			ds, err := os.Deployments(o.runCtx, all[0].ServiceID, all[0].EnvironmentID, 20)
			if err != nil || slices.ContainsFunc(ds, deploying) {
				continue
			}
			o.recoverMu.Lock()
			all = o.membersLater[k]
			delete(o.membersLater, k)
			o.recoverMu.Unlock()
			var down []core.Instance
			for _, i := range all {
				cur, err := os.Instance(o.runCtx, i.ID)
				if err == nil && cur.State == core.InstanceHealthy && cur.Member != databases.ProxyMember &&
					!o.isStoppedOutside(cur.ID, cur.ContainerID) && o.containerGone(o.runCtx, *cur) {
					down = append(down, *cur)
				}
			}
			o.queueClusterRestarts(o.runCtx, node, down)
			return
		}
	})
}

func (c *cluster) beginPromotion(ctx context.Context, to int) error {
	m := c.members[to]
	m.PromotionPending = true
	return c.r.os.PutDBMember(ctx, m)
}

func (c *cluster) finishPromotion(ctx context.Context, to int, cause error) error {
	st, err := c.status(ctx, to)
	if err != nil || st.GetRole() != "primary" || !st.GetReady() {
		return errors.Join(cause, err, fmt.Errorf("member %d promotion is unresolved; the former primary remains fenced", to))
	}
	if err := c.setPrimary(ctx, to); err != nil {
		return err
	}
	c.members[to].PromotionPending = false
	return nil
}

// recoverPrimary runs before replacing anything: an autonomous election or lost promotion
// reply must not make the actual primary look like a disposable replica.
func (c *cluster) recoverPrimary(ctx context.Context) error {
	for _, o := range c.ordinals() {
		if c.members[o].PromotionPending {
			if c.kind == "libsql" && c.inst[o] == nil && o != c.primary() {
				// A switchover stopped between the target's stop and its start: the target never
				// ran as the primary, and the recorded primary holds every write it fenced at.
				// Dropping the claim lets this deployment start the recorded primary again.
				c.members[o].PromotionPending = false
				if err := c.r.os.PutDBMember(ctx, c.members[o]); err != nil {
					return err
				}
				c.r.event(ctx, "", fmt.Sprintf("An interrupted switchover to database member %d is abandoned; member %d stays the primary.", o, c.primary()))
				continue
			}
			if c.kind == "postgres" && o != c.primary() && c.neverPromoted(ctx, o) {
				// The claim predates the fence (a fence that failed before Berth withdrew claims
				// on failure): lift whatever part of the fence took hold and resume the paused
				// proxies before clearing PromotionPending so a failure or crash retries cleanly.
				if _, err := c.control(ctx, c.inst[c.primary()], "unfence", "", ""); err != nil {
					return fmt.Errorf("unfence member %d after the interrupted switchover: %w", c.primary(), err)
				}
				if err := c.releaseForPrimary(ctx, o, c.primary()); err != nil {
					return fmt.Errorf("resume the database proxies after the interrupted switchover: %w", err)
				}
				c.members[o].PromotionPending = false
				if err := c.r.os.PutDBMember(ctx, c.members[o]); err != nil {
					c.members[o].PromotionPending = true
					return err
				}
				c.r.event(ctx, "", fmt.Sprintf("An interrupted switchover never promoted database member %d (it still replicates); member %d stays the primary.", o, c.primary()))
				continue
			}
			st, err := c.status(ctx, o)
			if err != nil || st.GetRole() != "primary" || !st.GetReady() {
				return errors.Join(err, fmt.Errorf("member %d promotion is unresolved; the former primary remains fenced", o))
			}
			// The switchover paused the proxies and may have stopped before it repointed and
			// resumed them: without this ProxySQL keeps the target OFFLINE_SOFT, and PgBouncer
			// stays paused (or points at the old primary) while the deployment reports live.
			// Resume them BEFORE SetDBPrimary clears PromotionPending so a failure or crash
			// mid-recovery retries cleanup on the next deployment.
			if c.kind == "mysql" || c.kind == "postgres" {
				if err := c.releaseForPrimary(ctx, o, o); err != nil {
					return fmt.Errorf("resume the database proxies after the interrupted switchover: %w", err)
				}
			}
			if err := c.setPrimary(ctx, o); err != nil {
				return err
			}
			c.members[o].PromotionPending = false
			// Promoted in place by the interrupted switchover: its container still says replica.
			if c.inst[o] != nil && (c.kind == "postgres" || c.kind == "mysql" || c.kind == "redis") {
				if err := c.restartPromoted(ctx, o); err != nil {
					return err
				}
			}
		}
	}
	if len(c.members) == 0 {
		return nil
	}
	if c.kind == "mongodb" {
		if settled, err := c.reconcileMongoPrimary(ctx); err != nil || settled {
			return err
		}
	}
	p := c.primary()
	if p < 0 {
		return nil
	}
	if c.inst[p] != nil {
		if c.kind == "libsql" {
			return c.libsqlRecover(ctx, p)
		}
		if c.kind != "mysql" {
			return nil
		}
		st, err := c.status(ctx, p)
		if err != nil {
			return err
		}
		if st.GetRole() == "primary" && st.GetReady() {
			return nil
		}
		// A restarted MySQL primary starts read-only. Check every peer before reopening it.
		for _, o := range c.ordinals() {
			if o == p || c.inst[o] == nil {
				continue
			}
			peer, err := c.status(ctx, o)
			if err != nil {
				return err
			}
			if peer.GetRole() == "primary" {
				return errors.New("another MySQL member is writable; refusing primary recovery")
			}
		}
		return c.eng.joined(ctx, c, p, false)
	}
	// Refuse to revive a stale primary if another running member claims primary.
	for _, o := range c.ordinals() {
		if o == p || c.inst[o] == nil {
			continue
		}
		st, err := c.status(ctx, o)
		if err != nil {
			return fmt.Errorf("cannot safely recover the primary: %w", err)
		}
		if st.GetRole() == "primary" {
			return errors.New("another member reports primary without a recorded switchover; refusing to revive the old primary")
		}
	}
	if c.members[p].Role != core.DBPrimary {
		return errors.New("no primary member to recover")
	}
	if err := c.startMember(ctx, p, false); err != nil || c.kind != "mysql" {
		return err
	}
	// The interrupted restart took the primary out of rotation on the proxies. This one finds the
	// member up to date and would not put it back, and an agent before v0.5.25 does not tell which
	// members are paused (resumeLeftBehind). Hardly anything runs on it yet that a resume can break.
	if err := c.releaseHeld(ctx); err != nil {
		c.mayBePaused(c.proxyList()...)
		c.r.event(ctx, "", "Warning: a database proxy could not be resumed and may still be paused; Berth keeps trying: "+c.r.red.String(humanize(err)))
	}
	return nil
}

// neverPromoted reports whether a Postgres switchover to member o provably stopped before its
// promote: the promote is sent only after the old primary is stopped, so a recorded primary
// that still answers as the primary, beside a target that still replicates, was never replaced.
// A lost promote reply leaves the old primary stopped and stays unresolved.
func (c *cluster) neverPromoted(ctx context.Context, o int) bool {
	p := c.primary()
	if p < 0 || c.inst[p] == nil || c.inst[o] == nil {
		return false
	}
	if st, err := c.status(ctx, o); err != nil || st.GetRole() != "replica" {
		return false
	}
	st, err := c.status(ctx, p)
	return err == nil && st.GetRole() == "primary"
}

// releaseForPrimary runs the engine's proxy release targeting primary while keeping
// PromotionPending persisted in the store until release succeeds. The in-memory member
// state is restored before returning so a failure or crash leaves the claim intact for retry.
func (c *cluster) releaseForPrimary(ctx context.Context, pending, primary int) error {
	savedRoles := make(map[int]core.DBRole, len(c.members))
	for ord, m := range c.members {
		savedRoles[ord] = m.Role
		if ord == primary {
			m.Role = core.DBPrimary
		} else if m.Role == core.DBPrimary {
			m.Role = core.DBReplica
		}
	}
	wasPending := c.members[pending].PromotionPending
	c.members[pending].PromotionPending = false
	defer func() {
		for ord, role := range savedRoles {
			c.members[ord].Role = role
		}
		c.members[pending].PromotionPending = wasPending
	}()
	return c.eng.release(ctx, c)
}

// reconcileMongoPrimary records the member the replica set actually elected as the primary
// (MongoDB elects without the panel). settled: a primary was found and is recorded. Without one,
// a set of several members is an error (an election is running) and a single member falls
// through to the generic recovery.
func (c *cluster) reconcileMongoPrimary(ctx context.Context) (settled bool, err error) {
	actual := -1
	for _, o := range c.ordinals() {
		if c.inst[o] == nil {
			continue
		}
		st, err := c.status(ctx, o)
		if err != nil {
			return false, fmt.Errorf("cannot establish MongoDB election state: %w", err)
		}
		if st.GetRole() == "primary" && st.GetReady() {
			if actual >= 0 {
				return false, errors.New("multiple MongoDB primaries reported; refusing deployment")
			}
			actual = o
		}
	}
	if actual >= 0 {
		if actual != c.primary() {
			return true, c.setPrimary(ctx, actual)
		}
		return true, nil
	}
	if len(c.members) > 1 {
		return false, errors.New("MongoDB has no confirmed primary; wait for an election before deploying")
	}
	return false, nil
}
