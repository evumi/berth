package deploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// A MySQL member starts read-only on existing data, the primary too: only the panel knows
// whether another member replaced it meanwhile (databases.mysqlMemberScript). A deployment
// reopens the primary it starts (mysqlEngine.joined). Every other start of its container, by the
// engine's restart policy or by container recovery, ends here; without it the database answers
// and refuses writes until someone redeploys it.

const (
	// mysqlReopenDelay is the wait between two looks at a primary that is still starting.
	mysqlReopenDelay = 2 * time.Second
	// mysqlReopenAttempts bounds them, to about 15 minutes: a crash recovery can take long.
	mysqlReopenAttempts = 450
	// mysqlReopenSlotWait bounds the wait for the deployment slot in one look.
	mysqlReopenSlotWait = 30 * time.Second
	// mysqlReopenPriority is how long the passes over the proxies leave the database alone: a
	// primary that takes longer must not keep dead replicas in the read entry.
	mysqlReopenPriority = 2 * time.Minute
	// mysqlReopenPeerLooks is how many looks wait for the answer of a peer that runs.
	mysqlReopenPeerLooks = 15
)

// mysqlReopen is the state of one database's loop.
type mysqlReopen struct {
	again bool // a member started meanwhile: look again
	since time.Time
}

var (
	// errNotReopened: the members contradict the panel's record, so the primary stays read-only.
	errNotReopened = errors.New("not reopened")
	// errSlotTaken: a deployment or another operation works on the database.
	errSlotTaken = errors.New("a deployment or another operation holds the database")
)

// reopenMySQLOf looks at the MySQL databases with a member among started. Starting instances
// belong to their deployment.
func (o *Orchestrator) reopenMySQLOf(ctx context.Context, started []core.Instance) {
	for _, k := range replicatedClusters(ctx, o, started, "mysql", func(i core.Instance) bool { return i.State == core.InstanceHealthy }) {
		o.reopenMySQL(k.any)
	}
}

// reopenMySQL makes the recorded primary of i's database writable again once it answers. One
// loop runs per database; a start reported meanwhile makes it look again.
func (o *Orchestrator) reopenMySQL(i core.Instance) {
	k := i.ServiceID + "|" + i.EnvironmentID
	o.recoverMu.Lock()
	if o.reopening == nil {
		o.reopening = map[string]*mysqlReopen{}
	}
	if r := o.reopening[k]; r != nil {
		r.again = true
		o.recoverMu.Unlock()
		return
	}
	r := &mysqlReopen{since: o.cfg.Now()}
	o.reopening[k] = r
	o.recoverMu.Unlock()
	o.bg.Go(func() {
		for n := 0; ; n++ {
			done, err := o.reopenMySQLOnce(o.runCtx, i, n)
			if errors.Is(err, errSlotTaken) {
				n-- // however long it takes: it may fail and leave the primary read-only
			}
			if err != nil && (errors.Is(err, errNotReopened) || n >= mysqlReopenAttempts) {
				o.log.Warn("mysql primary stays read-only", "service", i.ServiceID, "environment", i.EnvironmentID, "err", err)
				done = true
			}
			o.recoverMu.Lock()
			if done && r.again {
				r.again, r.since, done, n = false, o.cfg.Now(), false, -1
			}
			if done || o.runCtx.Err() != nil {
				delete(o.reopening, k)
				o.recoverMu.Unlock()
				o.kickProxyMembers()
				o.kickReadRoutes()
				return
			}
			o.recoverMu.Unlock()
			_ = o.cfg.Sleep(o.runCtx, mysqlReopenDelay)
		}
	})
}

// mysqlReopening reports whether the database's primary is waiting to be opened for writes. The
// passes over its proxies leave it alone meanwhile: what they run on ProxySQL waits for a
// writable primary, and holding the deployment slot or the proxy for it kept the primary from
// being opened until they timed out (30 s and more without writes). Opening it kicks them.
func (o *Orchestrator) mysqlReopening(service, env string) bool {
	o.recoverMu.Lock()
	defer o.recoverMu.Unlock()
	r := o.reopening[service+"|"+env]
	return r != nil && o.cfg.Now().Sub(r.since) < mysqlReopenPriority
}

// reopenMySQLOnce is look number n. It reports done when there is nothing (left) to do. An error
// that is not errNotReopened is worth another try.
func (o *Orchestrator) reopenMySQLOnce(ctx context.Context, i core.Instance, n int) (done bool, err error) {
	// The deployment slot: no switchover, fence or deployment changes the primary meanwhile.
	// Health checks take it too, often while a database starts: wait for those.
	asked := o.cfg.Now()
	ctx, release, err := o.claimRecoveryWait(ctx, i, mysqlReopenSlotWait)
	if err != nil {
		return false, err
	}
	if release == nil {
		return false, errSlotTaken
	}
	defer release()
	slotWait := o.cfg.Now().Sub(asked)
	os := o.store.Org(i.OrgID)
	svc, err := os.Service(ctx, i.ServiceID)
	if errors.Is(err, core.ErrNotFound) || err == nil && svc.Deleting {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	ms, err := os.DBMembers(ctx, i.ServiceID, i.EnvironmentID)
	if err != nil {
		return false, err
	}
	is, err := os.ServiceInstances(ctx, i.ServiceID, i.EnvironmentID)
	if err != nil {
		return false, err
	}
	var primary *core.Instance
	var peers []*core.Instance
	var aliases []string
	for _, m := range ms {
		if m.PromotionPending {
			return true, nil // an unresolved switchover: a deployment settles it (recoverPrimary)
		}
		aliases = append(aliases, databases.MemberAlias(svc.Slug, m.Ordinal))
		at := slices.IndexFunc(is, func(x core.Instance) bool {
			return x.Member == m.Ordinal && x.NodeID == m.NodeID && x.State == core.InstanceHealthy && x.ContainerID != ""
		})
		switch {
		case at < 0:
		case m.Role == core.DBPrimary:
			primary = &is[at]
		default:
			peers = append(peers, &is[at])
		}
	}
	if primary == nil || !o.connected(primary.NodeID) {
		return true, nil // the node's next Hello looks again
	}
	// Asked at once: one answer takes seconds on a node that is starting everything again.
	asks := []*core.Instance{primary}
	for _, p := range peers {
		// One that is away is promoted only by this panel, which would have recorded it.
		if o.connected(p.NodeID) {
			asks = append(asks, p)
		}
	}
	sts, errs := make([]*agentpb.DatabaseControlResult, len(asks)), make([]error, len(asks))
	var wg sync.WaitGroup
	for x, m := range asks {
		wg.Go(func() {
			if sts[x], errs[x] = o.memberControl(ctx, "mysql", m, "status", "", aliases); errs[x] != nil {
				errs[x] = fmt.Errorf("member %d: %w", m.Member, errs[x])
				// A peer that does not run is not writable. One that runs and never answers is
				// like one that is away.
				if x > 0 && (n >= mysqlReopenPeerLooks || o.containerGone(ctx, *m)) {
					errs[x] = nil
				}
			}
		})
	}
	wg.Wait()
	if errs[0] == nil && sts[0].GetRole() == "primary" {
		return true, nil
	}
	if err := errors.Join(errs...); err != nil {
		return false, err
	}
	if sts[0].GetReady() {
		return true, fmt.Errorf("%w: the recorded primary, member %d, replicates from another member", errNotReopened, primary.Member)
	}
	for x, p := range asks[1:] {
		if sts[x+1].GetRole() == "primary" {
			return true, fmt.Errorf("%w: member %d is writable, but member %d is the recorded primary", errNotReopened, p.Member, primary.Member)
		}
	}
	if _, err := o.memberControl(ctx, "mysql", primary, "promote", "", aliases); err != nil {
		return false, err
	}
	o.log.Info("mysql primary opened for writes", "service", svc.ID, "environment", i.EnvironmentID, "instance", primary.ID, "slot_wait", slotWait.Round(time.Millisecond))
	o.event(ctx, os, primary.DeploymentID, "", fmt.Sprintf("Database member %d restarted read-only; Berth confirmed that it is the primary and opened it for writes again.", primary.Member))
	return true, nil
}
