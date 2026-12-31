package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// Write route of the PostgreSQL proxies (docs/ARCHITECTURE.md §16b "Write route"). A switchover
// points every PgBouncer at the new primary, in a file inside its container. A restart can
// rebuild that file system with the container keeping its ID (gVisor's root overlay), and the
// start script then names the primary of the container's creation again, a member that may be
// gone. So the route is kept, not only set: this pass compares it with the recorded primary
// after a proxy or member started, a node reconnected or a deployment ended, and every
// writeRouteCheck otherwise.
//
// The recorded primary is the only target, and only while it is settled: no promotion pending,
// its node connected, and the member itself answers as a primary. In doubt nothing is sent. The
// service's slot is held from reading the record to the last answer, so a deployment, switchover
// or promotion (which hold it too) never has its primary overwritten by an older one.

const (
	// writeRouteCheck is how often a verified route is compared again: two small file reads in
	// the proxy, no client.
	writeRouteCheck = time.Minute
	// writeRouteVerify is how often it is also proven with connections through the proxy.
	writeRouteVerify = 10 * time.Minute
	// writeRouteLimit bounds everything sent to one proxy: the slot must be free again before a
	// forced promotion stops waiting for it (promotionSlotWait). It is not shorter, because an
	// agent finishes an operation that the panel gave up, and then without the slot.
	writeRouteLimit = 75 * time.Second
	// pausedAskWait bounds the question whether a proxy is paused. The answer looks at every server
	// behind it too: one that hangs must not use up the time for the resume.
	pausedAskWait = 8 * time.Second
	// writeRouteNote is how many failures in a row put it on the service's timeline.
	writeRouteNote = 3
	// writeRouteParallel bounds the databases calibrated at once: one that hangs must not
	// hold up the others.
	writeRouteParallel = 8
	// proxyRouteWait is longer than the agent's own limit (45 s) and shorter than what a forced
	// promotion waits for the slot (promotionSlotWait).
	proxyRouteWait = time.Minute
)

// writeRouteSource tells which agents serve proxy_route (the production Router does).
type writeRouteSource interface {
	SupportsDBWriteRoute(nodeID string) bool
}

// writeRoute is what is known about one proxy's write route. An event that may have changed it
// drops the entry (writeRouteStarted), also while an operation runs: its answer is then ignored.
type writeRoute struct {
	service, env, node string
	container, primary string
	checked, verified  time.Time
	failures           int
	retry              time.Time
}

func (o *Orchestrator) supportsWriteRoute(nodeID string) bool {
	s, ok := o.router.(writeRouteSource)
	return ok && s.SupportsDBWriteRoute(nodeID)
}

// writeRouteStarted forgets the routes of a database one of whose containers started: a proxy
// may have lost its files, and a member may be the primary the proxies wait for.
func (o *Orchestrator) writeRouteStarted(i core.Instance) {
	hit := false
	o.rr.mu.Lock()
	for id, w := range o.rr.write {
		if w.service != i.ServiceID || w.env != i.EnvironmentID {
			continue
		}
		if i.Member == databases.ProxyMember && id != i.ID {
			continue
		}
		hit = true
		delete(o.rr.write, id)
	}
	if i.Member == databases.ProxyMember {
		delete(o.rr.sent, i.ID) // its read list went with the same file system
	}
	o.rr.mu.Unlock()
	if hit {
		o.kickReadRoutes()
	}
}

// writeRouteNodeBack does the same for a node that reconnected: what started while it was away
// sent no event. Proxies elsewhere that failed may have waited for a member on it.
func (o *Orchestrator) writeRouteNodeBack(nodeID string) {
	o.rr.mu.Lock()
	for id, w := range o.rr.write {
		if w.node == nodeID || w.failures > 0 {
			delete(o.rr.write, id)
			delete(o.rr.sent, id)
		}
	}
	o.rr.mu.Unlock()
	o.kickReadRoutes()
}

func (o *Orchestrator) writeRoutePass(ctx context.Context, live []core.Instance) {
	sem := make(chan struct{}, writeRouteParallel)
	var wg sync.WaitGroup
	for _, k := range replicatedClusters(ctx, o, live, "postgres", func(core.Instance) bool { return true }) {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := o.reconcileWriteRoute(ctx, k, live); err != nil && ctx.Err() == nil {
				o.log.Warn("write route pass", "service", k.svc.ID, "environment", k.env, "err", err)
			}
		})
	}
	wg.Wait()
}

// settledPrimary is the ordinal of the recorded primary, or -1 while a promotion is unsettled.
func settledPrimary(ms []core.DBMember) int {
	primary := -1
	for _, m := range ms {
		if m.PromotionPending || (m.Role == core.DBPrimary && primary >= 0) {
			return -1
		}
		if m.Role == core.DBPrimary {
			primary = m.Ordinal
		}
	}
	return primary
}

// writeRouteDue lists the proxies of k in live whose write route is to be compared now.
func (o *Orchestrator) writeRouteDue(k redisTarget, live []core.Instance, primary string) []core.Instance {
	now := o.cfg.Now()
	var due []core.Instance
	o.rr.mu.Lock()
	defer o.rr.mu.Unlock()
	for _, i := range live {
		if i.ServiceID != k.svc.ID || i.EnvironmentID != k.env || i.Member != databases.ProxyMember ||
			i.State != core.InstanceHealthy || i.ContainerID == "" || !o.connected(i.NodeID) {
			continue
		}
		w := o.rr.write[i.ID]
		switch {
		case w == nil || w.container != i.ContainerID || w.primary != primary:
		case w.failures > 0:
			if now.Before(w.retry) {
				continue
			}
		case !o.supportsWriteRoute(i.NodeID):
			continue // an older agent is told once per start (sendWriteRoute)
		case now.Sub(w.checked) < writeRouteCheck:
			continue
		}
		due = append(due, i)
	}
	return due
}

// takeNoWorkerSlot keeps a claimed service from counting as a running deployment until the
// returned function is called: a proxy check only waits for agents, and several run at once.
func (o *Orchestrator) takeNoWorkerSlot() func() {
	o.mu.Lock()
	o.parked++
	o.mu.Unlock()
	return func() {
		o.mu.Lock()
		o.parked--
		o.mu.Unlock()
	}
}

func (o *Orchestrator) reconcileWriteRoute(ctx context.Context, k redisTarget, live []core.Instance) error {
	ms, err := k.os.DBMembers(ctx, k.svc.ID, k.env)
	if err != nil {
		return fmt.Errorf("load the database members: %w", err)
	}
	primary := settledPrimary(ms)
	if primary < 0 || len(o.writeRouteDue(k, live, databases.MemberAlias(k.svc.Slug, primary))) == 0 {
		return nil
	}
	ctx, release, _ := o.claimRecovery(ctx, k.any)
	if release == nil {
		return nil // the holder may be moving the primary; the next pass looks again
	}
	defer release()
	defer o.takeNoWorkerSlot()()
	return o.settleWriteRoute(ctx, k)
}

// settleWriteRoute is reconcileWriteRoute for a caller that holds the service's slot.
func (o *Orchestrator) settleWriteRoute(ctx context.Context, k redisTarget) error {
	// Everything is read again: the primary may have moved before the slot was free.
	now, err := k.os.ServiceInstances(ctx, k.svc.ID, k.env)
	if err != nil {
		return fmt.Errorf("load the instances: %w", err)
	}
	now = slices.DeleteFunc(now, func(i core.Instance) bool { return i.State != core.InstanceHealthy || i.ContainerID == "" })
	ms, inst, aliases, err := redisMembers(ctx, k, now)
	if err != nil {
		return err
	}
	primary := settledPrimary(ms)
	if primary < 0 {
		return nil
	}
	target := databases.MemberAlias(k.svc.Slug, primary)
	due := o.writeRouteDue(k, now, target)
	in := inst[primary]
	if len(due) == 0 || in == nil || !o.connected(in.NodeID) {
		return nil
	}
	sctx, cancel := context.WithTimeout(ctx, promotionStatusTimeout)
	st, err := o.memberControl(sctx, "postgres", in, "status", "", aliases)
	cancel()
	if err != nil || st.GetRole() != "primary" || !st.GetReady() {
		o.log.Debug("write route pass: the recorded primary does not answer as one", "service", k.svc.ID, "environment", k.env, "member", primary, "role", st.GetRole(), "err", err)
		return nil
	}
	var wg sync.WaitGroup
	errs := make([]error, len(due))
	for n, p := range due {
		wg.Go(func() { errs[n] = o.sendWriteRoute(ctx, k, p, target, aliases) })
	}
	wg.Wait()
	return joinErrs(slices.DeleteFunc(errs, func(err error) bool { return err == nil }))
}

// resumeLeftPaused resumes a proxy that a deployment paused and did not resume: the panel stopped
// meanwhile, or the node was away. The caller holds the service's slot, so no maintenance is
// going on, and target is the settled primary, which answers as one. An agent that cannot tell
// whether the proxy is paused is told to resume it anyway, which changes nothing for one that runs.
func (o *Orchestrator) resumeLeftPaused(ctx context.Context, k redisTarget, p core.Instance, target string, aliases []string) error {
	var act core.ProxyActivity
	ask, stop := context.WithTimeout(ctx, pausedAskWait)
	defer stop()
	res, err := o.memberControl(ask, "postgres", &p, "proxy_activity", "", aliases)
	if err == nil {
		err = json.Unmarshal([]byte(res.GetPosition()), &act)
	}
	if err == nil && !act.Paused {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if _, err := o.memberControl(ctx, "postgres", &p, "proxy_primary", target, aliases); err != nil {
		return err
	}
	if _, err := o.memberControl(ctx, "postgres", &p, "proxy_resume", "", aliases); err != nil {
		return err
	}
	if act.Paused {
		o.log.Warn("resumed a paused database proxy", "service", k.svc.ID, "environment", k.env, "proxy", p.ID, "node", p.NodeID)
		o.serviceEvent(ctx, k.os.OrgID(), k.svc.ID, k.env, fmt.Sprintf("The database proxy on node %s was still paused by maintenance that did not finish; Berth resumed it.", p.NodeID))
	}
	return nil
}

// mayBePaused has the next passes look at proxy id in full: whoever paused it could not resume it.
func (o *Orchestrator) mayBePaused(id string) {
	o.rr.mu.Lock()
	delete(o.rr.write, id)
	o.rr.mu.Unlock()
	o.kickReadRoutes()
	o.pm.mu.Lock()
	if e := o.pm.seen[id]; e != nil {
		o.pm.seen[id] = e.again()
	}
	o.pm.mu.Unlock()
	o.kickProxyMembers()
}

// retryProxiesNow ends the wait before the next try for those of ps whose last check failed: what
// comes next may hold the service for long, and they may be paused.
func (o *Orchestrator) retryProxiesNow(ps []*core.Instance) {
	o.rr.mu.Lock()
	for _, p := range ps {
		if w := o.rr.write[p.ID]; w != nil {
			w.retry = time.Time{}
		}
	}
	o.rr.mu.Unlock()
	o.pm.mu.Lock()
	for _, p := range ps {
		if e := o.pm.seen[p.ID]; e != nil {
			e.retry = time.Time{}
		}
	}
	o.pm.mu.Unlock()
}

// sendWriteRoute points proxy p at target. The service's slot is held.
func (o *Orchestrator) sendWriteRoute(ctx context.Context, k redisTarget, p core.Instance, target string, aliases []string) error {
	started := o.cfg.Now()
	o.rr.mu.Lock()
	if o.rr.write == nil {
		o.rr.write, o.rr.writeNoted = map[string]*writeRoute{}, map[string]bool{}
	}
	w := o.rr.write[p.ID]
	if w == nil || w.container != p.ContainerID || w.primary != target {
		w = &writeRoute{service: k.svc.ID, env: k.env, node: p.NodeID, container: p.ContainerID, primary: target}
		o.rr.write[p.ID] = w
	}
	// Whether it was left paused is asked until it is known once, not with every full check: the
	// question runs clients in the proxy, which an older one's PgBouncer (PID 1) never reaps.
	unknown := w.failures > 0 || w.verified.IsZero()
	full := unknown || started.Sub(w.verified) >= writeRouteVerify
	o.rr.mu.Unlock()

	op, position := "proxy_route", ""
	if !full {
		position = "quick"
	}
	if !o.supportsWriteRoute(p.NodeID) {
		// An older agent writes and reloads, without comparing or verifying: sent once per
		// start of the proxy, because each call runs clients in it.
		op, position = "proxy_primary", ""
	}
	var res *agentpb.DatabaseControlResult
	var err error
	lctx, cancel := context.WithTimeout(ctx, writeRouteLimit)
	defer cancel()
	if unknown {
		if err = o.resumeLeftPaused(lctx, k, p, target, aliases); err != nil {
			err = fmt.Errorf("it may still be paused: %w", err)
		} else if end, _ := lctx.Deadline(); time.Until(end) < proxyRouteWait {
			err = errors.New("no time is left to check the route") // it would outlive the slot
		}
	}
	if err == nil {
		res, err = o.memberControlAt(lctx, "postgres", &p, op, target, position, aliases)
	}
	if err != nil && ctx.Err() != nil {
		o.rr.mu.Lock()
		if o.rr.write[p.ID] == w {
			delete(o.rr.write, p.ID) // cut short, not failed: whatever took the slot goes first
		}
		o.rr.mu.Unlock()
		return nil
	}

	o.rr.mu.Lock()
	if err != nil {
		w.failures++
		w.retry = o.cfg.Now().Add(readCheckDelay(w.failures))
	} else {
		w.failures, w.checked = 0, started
		if full {
			w.verified = started
		}
	}
	failures, noted := w.failures, o.rr.writeNoted[p.ID]
	note := failures >= writeRouteNote && !noted
	switch {
	case note:
		o.rr.writeNoted[p.ID] = true
	case err == nil:
		delete(o.rr.writeNoted, p.ID)
	}
	o.rr.mu.Unlock()

	switch {
	case err != nil:
		if note {
			o.serviceEvent(ctx, k.os.OrgID(), k.svc.ID, k.env, fmt.Sprintf("The database proxy on node %s does not reach the primary %s for writes, or may still be paused. Berth keeps trying.", p.NodeID, target))
		}
		return fmt.Errorf("proxy %s to %s (failure %d): %w", p.ID, target, failures, err)
	case res.GetPosition() == "changed":
		o.log.Warn("write route repaired", "service", k.svc.ID, "environment", k.env, "proxy", p.ID, "node", p.NodeID, "primary", target)
		o.serviceEvent(ctx, k.os.OrgID(), k.svc.ID, k.env, fmt.Sprintf("The database proxy on node %s did not send writes to the primary %s; Berth corrected it.", p.NodeID, target))
	case noted:
		o.serviceEvent(ctx, k.os.OrgID(), k.svc.ID, k.env, fmt.Sprintf("The database proxy on node %s reaches the primary %s again.", p.NodeID, target))
	}
	return nil
}
