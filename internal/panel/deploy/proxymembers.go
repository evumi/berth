package deploy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// Members of the MySQL proxies (docs/ARCHITECTURE.md §16b "Members of a restarted ProxySQL").
// ProxySQL starts with --initial from the members its container was created with, and every slot
// beyond them OFFLINE_HARD. A member added later is resumed once, when it joins, so a restart of
// the proxy parks it again, and ProxySQL's monitor does not look at a parked server: when it is
// the primary, the proxy has no writer. This pass resumes the recorded members a proxy has
// parked, after a proxy started, a node reconnected or the member list changed, and looks again
// every databases.ReadRefresh.
//
// Only recorded members are resumed, only while no promotion is pending, and only one that itself
// answers in its recorded role: a former primary that is still writable would become a second
// writer. The service's slot is held from reading the record to the last answer. A deployment that
// pauses a member (OFFLINE_SOFT) holds the slot too, so one found paused here was left so by a
// deployment that did not finish (the panel stopped, the node was away), and is resumed as well.

const (
	// proxyMembersNote is how many failures in a row (about 30 s) put it on the timeline.
	proxyMembersNote = 5
	// proxyMembersParallel bounds the databases looked at at once.
	proxyMembersParallel = 8
	proxyMembersRetry    = 2 * time.Second
	// proxyMembersLimit bounds all operations on one proxy together. The service's slot is held
	// meanwhile, and a forced promotion waits promotionSlotWait for it.
	proxyMembersLimit = time.Minute
)

// proxyMembersDelay is the wait after the nth failure in a row: a proxy that just started
// refuses its first connections, so it begins short and doubles up to databases.ReadRefresh.
func proxyMembersDelay(failures int) time.Duration {
	d := proxyMembersRetry
	for i := 1; i < failures && d < databases.ReadRefresh; i++ {
		d *= 2
	}
	return min(d, databases.ReadRefresh)
}

type proxyMembersState struct {
	mu   sync.Mutex
	seen map[string]*proxyMembers // proxy instance -> what is known about it
	kick chan struct{}
	once sync.Once
}

// proxyMembers is what is known about one proxy. An event that may have changed it replaces the
// entry, also while an operation runs, whose answer is then ignored.
type proxyMembers struct {
	service, env, node string
	container, members string // what was checked
	checked            time.Time
	failures           int
	retry              time.Time
	noted              bool // the timeline says it fails
	// started: the container was started again and its members were not settled since. An agent without
	// proxy_members cannot tell a parked member from a serving one, and resuming the primary
	// breaks its running transactions, so there members are resumed only then, each once.
	started bool
	resumed map[string]bool
}

func (o *Orchestrator) kickProxyMembers() {
	o.pm.once.Do(func() { o.pm.kick = make(chan struct{}, 1) })
	select {
	case o.pm.kick <- struct{}{}:
	default:
	}
}

// proxyMembersStarted forgets what is known about a proxy that started, and lets the proxies that
// wait for a member try at once when that member started.
func (o *Orchestrator) proxyMembersStarted(i core.Instance) {
	hit := i.Member == databases.ProxyMember
	o.pm.mu.Lock()
	if hit {
		if o.pm.seen == nil {
			o.pm.seen = map[string]*proxyMembers{}
		}
		noted := o.pm.seen[i.ID] != nil && o.pm.seen[i.ID].noted
		o.pm.seen[i.ID] = &proxyMembers{service: i.ServiceID, env: i.EnvironmentID, node: i.NodeID, noted: noted,
			started: i.State == core.InstanceHealthy} // else its first start: created with the current members
	} else {
		for id, e := range o.pm.seen {
			if e.service == i.ServiceID && e.env == i.EnvironmentID && e.failures > 0 {
				o.pm.seen[id], hit = e.again(), true
			}
		}
	}
	o.pm.mu.Unlock()
	if hit {
		if i.Member == databases.ProxyMember {
			o.resendReadRoute(i.ID)
		}
		o.kickProxyMembers()
	}
}

// proxyMembersNodeBack looks again at the proxies of a node that reconnected (what started while
// it was away sent no event) and at those elsewhere that may wait for a member on it.
func (o *Orchestrator) proxyMembersNodeBack(nodeID string) {
	var here []string
	o.pm.mu.Lock()
	for id, e := range o.pm.seen {
		if e.node == nodeID {
			here = append(here, id)
		}
		if e.node == nodeID || e.failures > 0 {
			o.pm.seen[id] = e.again()
		}
	}
	o.pm.mu.Unlock()
	for _, id := range here {
		o.resendReadRoute(id)
	}
	o.kickProxyMembers()
}

// again is e to be looked at now.
func (e *proxyMembers) again() *proxyMembers {
	n := *e
	n.checked, n.retry, n.failures = time.Time{}, time.Time{}, 0
	n.resumed = maps.Clone(e.resumed)
	return &n
}

// resendReadRoute makes the read pass send proxy id its read list again: a restart lost it too.
func (o *Orchestrator) resendReadRoute(id string) {
	o.rr.mu.Lock()
	delete(o.rr.sent, id)
	o.rr.mu.Unlock()
}

func (o *Orchestrator) proxyMembersLoop(ctx context.Context) {
	if o.cfg.ReadRouteInterval < 0 || o.readRoutes() == nil {
		return
	}
	o.kickProxyMembers() // the first pass, and the channel
	t := time.NewTimer(o.cfg.ReadRouteInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-o.pm.kick:
		}
		o.proxyMembersPass(ctx)
		t.Reset(o.proxyMembersWait())
	}
}

// proxyMembersWait is the time to the next pass: the interval, or less for a due retry.
func (o *Orchestrator) proxyMembersWait() time.Duration {
	now, wait := o.cfg.Now(), o.cfg.ReadRouteInterval
	o.pm.mu.Lock()
	defer o.pm.mu.Unlock()
	for _, e := range o.pm.seen {
		// One already due found the slot taken: the interval is soon enough.
		if d := e.retry.Sub(now); e.failures > 0 && d > 0 {
			wait = min(wait, d)
		}
	}
	return wait
}

func (o *Orchestrator) proxyMembersPass(ctx context.Context) {
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		o.log.Warn("proxy members pass: load instances", "err", err)
		return
	}
	sem := make(chan struct{}, proxyMembersParallel)
	var wg sync.WaitGroup
	for _, k := range replicatedClusters(ctx, o, live, "mysql", func(core.Instance) bool { return true }) {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := o.reconcileProxyMembers(ctx, k, live); err != nil && ctx.Err() == nil {
				o.log.Warn("proxy members pass", "service", k.svc.ID, "environment", k.env, "err", err)
			}
		})
	}
	wg.Wait()
	running := make(map[string]bool, len(live))
	for _, i := range live {
		running[i.ID] = true
	}
	o.pm.mu.Lock()
	maps.DeleteFunc(o.pm.seen, func(id string, _ *proxyMembers) bool { return !running[id] })
	o.pm.mu.Unlock()
}

// proxyMemberRoles maps the aliases of the members that belong in rotation to their recorded
// role, and lists them, the primary first. None while the primary is not settled. A member that
// is being copied (DBSyncing) serves nothing yet, and may be a former primary.
func proxyMemberRoles(slug string, ms []core.DBMember) (map[string]core.DBMember, []string) {
	roles := map[string]core.DBMember{}
	var primary, replicas []string
	for _, m := range ms {
		a := databases.MemberAlias(slug, m.Ordinal)
		switch {
		case m.PromotionPending:
			return nil, nil
		case m.Role == core.DBPrimary:
			primary = append(primary, a)
		case m.Role == core.DBReplica:
			replicas = append(replicas, a)
		default:
			continue
		}
		roles[a] = m
	}
	if len(primary) != 1 {
		return nil, nil
	}
	slices.Sort(replicas)
	return roles, append(primary, replicas...)
}

// proxyMembersDue lists the proxies of k in live to look at now, for the members want.
func (o *Orchestrator) proxyMembersDue(k redisTarget, live []core.Instance, want []string) []core.Instance {
	now, key := o.cfg.Now(), strings.Join(slices.Sorted(slices.Values(want)), ",")
	var due []core.Instance
	o.pm.mu.Lock()
	defer o.pm.mu.Unlock()
	for _, i := range live {
		if i.ServiceID != k.svc.ID || i.EnvironmentID != k.env || i.Member != databases.ProxyMember ||
			i.State != core.InstanceHealthy || i.ContainerID == "" || !o.connected(i.NodeID) {
			continue
		}
		if e := o.pm.seen[i.ID]; e != nil && e.container == i.ContainerID && e.members == key {
			if e.failures > 0 && now.Before(e.retry) || e.failures == 0 && now.Sub(e.checked) < databases.ReadRefresh {
				continue
			}
		}
		due = append(due, i)
	}
	return due
}

func (o *Orchestrator) reconcileProxyMembers(ctx context.Context, k redisTarget, live []core.Instance) error {
	ms, err := k.os.DBMembers(ctx, k.svc.ID, k.env)
	if err != nil {
		return fmt.Errorf("load the database members: %w", err)
	}
	if _, want := proxyMemberRoles(k.svc.Slug, ms); len(want) == 0 || len(o.proxyMembersDue(k, live, want)) == 0 {
		return nil
	}
	if o.mysqlReopening(k.svc.ID, k.env) {
		return nil // opening the primary for writes comes first, and kicks this pass
	}
	ctx, release, _ := o.claimRecovery(ctx, k.any)
	if release == nil {
		return nil // a deployment or promotion may be moving the primary; the next pass looks again
	}
	defer release()
	defer o.takeNoWorkerSlot()()
	return o.settleMembers(ctx, k)
}

// settleMembers is reconcileProxyMembers for a caller that holds the service's slot.
func (o *Orchestrator) settleMembers(ctx context.Context, k redisTarget) error {
	// Everything is read again: it may have changed before the slot was free.
	now, err := k.os.ServiceInstances(ctx, k.svc.ID, k.env)
	if err != nil {
		return fmt.Errorf("load the instances: %w", err)
	}
	now = slices.DeleteFunc(now, func(i core.Instance) bool { return i.State != core.InstanceHealthy || i.ContainerID == "" })
	ms, inst, _, err := redisMembers(ctx, k, now)
	if err != nil {
		return err
	}
	roles, want := proxyMemberRoles(k.svc.Slug, ms)
	if len(want) == 0 {
		return nil
	}
	due := o.proxyMembersDue(k, now, want)
	errs := make([]error, len(due))
	var wg sync.WaitGroup
	for n, p := range due {
		wg.Go(func() { errs[n] = o.settleProxyMembers(ctx, k, p, want, roles, inst) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// settleProxyMembers brings the members want into rotation on proxy p and records the outcome.
// The service's slot is held.
func (o *Orchestrator) settleProxyMembers(ctx context.Context, k redisTarget, p core.Instance, want []string, roles map[string]core.DBMember, inst map[int]*core.Instance) error {
	key := strings.Join(slices.Sorted(slices.Values(want)), ",")
	o.pm.mu.Lock()
	if o.pm.seen == nil {
		o.pm.seen = map[string]*proxyMembers{}
	}
	e := o.pm.seen[p.ID]
	switch {
	case e == nil || (e.container != "" && e.container != p.ContainerID):
		e = &proxyMembers{service: k.svc.ID, env: k.env, node: p.NodeID}
		o.pm.seen[p.ID] = e
	case e.container != "" && e.members != key:
		e = e.again() // another list: nothing is known about it
		o.pm.seen[p.ID] = e
	}
	e.container, e.members = p.ContainerID, key
	started, resumed := e.started, maps.Clone(e.resumed)
	o.pm.mu.Unlock()
	if resumed == nil {
		resumed = map[string]bool{}
	}

	at := o.cfg.Now()
	lctx, cancel := context.WithTimeout(ctx, proxyMembersLimit)
	back, err := o.resumeParked(lctx, p, want, roles, inst, started, resumed)
	cancel()
	if len(back) > 0 {
		o.log.Warn("proxy members resumed", "service", k.svc.ID, "environment", k.env, "proxy", p.ID, "node", p.NodeID, "members", back)
		o.serviceEvent(ctx, k.os.OrgID(), k.svc.ID, k.env, fmt.Sprintf("The database proxy on node %s had %s paused or out of rotation; Berth put it back.", p.NodeID, strings.Join(back, ", ")))
		o.resendReadRoute(p.ID)
		o.kickReadRoutes() // its read list needs the writer that is back now
	}

	o.pm.mu.Lock()
	if o.pm.seen[p.ID] != e { // an event came meanwhile: this answer is of before it
		o.pm.mu.Unlock()
		return nil
	}
	e.resumed = resumed
	if err != nil && ctx.Err() != nil { // cut short, not failed: whatever took the slot goes first
		o.pm.mu.Unlock()
		return nil
	}
	note, recovered := false, false
	if err != nil {
		e.failures++
		e.retry = o.cfg.Now().Add(proxyMembersDelay(e.failures))
		note = e.failures >= proxyMembersNote && !e.noted
		e.noted = e.noted || note
	} else {
		recovered = e.noted
		e.failures, e.checked, e.started, e.resumed, e.noted = 0, at, false, nil, false
	}
	failures := e.failures
	o.pm.mu.Unlock()
	switch {
	case note:
		o.serviceEvent(ctx, k.os.OrgID(), k.svc.ID, k.env, fmt.Sprintf("The database proxy on node %s could not be checked, or does not have every member in rotation. Berth keeps trying.", p.NodeID))
	case recovered:
		o.serviceEvent(ctx, k.os.OrgID(), k.svc.ID, k.env, fmt.Sprintf("The database proxy on node %s has every member in rotation again.", p.NodeID))
	}
	if err != nil {
		return fmt.Errorf("proxy %s (failure %d): %w", p.ID, failures, err)
	}
	return nil
}

// resumeParked resumes the members of want that proxy p has parked or paused and returns those it is known
// to have brought back. With an agent before proxy_members it resumes each once after the proxy
// started, adding it to resumed.
func (o *Orchestrator) resumeParked(ctx context.Context, p core.Instance, want []string, roles map[string]core.DBMember, inst map[int]*core.Instance, started bool, resumed map[string]bool) (back []string, err error) {
	parked, known, err := o.parkedMembers(ctx, p, want)
	if err != nil {
		return nil, err
	}
	if !known {
		if !started {
			return nil, nil
		}
		parked = slices.DeleteFunc(slices.Clone(want), func(a string) bool { return resumed[a] })
	}
	var errs []error
	var sent []string
	for _, a := range parked {
		if err := o.answersAsRecorded(ctx, roles[a], inst[roles[a].Ordinal], want); err != nil {
			errs = append(errs, fmt.Errorf("%s stays out of rotation: %w", a, err))
			continue
		}
		if _, err := o.memberControl(ctx, "mysql", &p, "proxy_resume", a, want); err != nil {
			errs = append(errs, err)
			continue
		}
		sent = append(sent, a)
		if !known {
			resumed[a] = true
		}
	}
	if !known || len(sent) == 0 {
		return nil, errors.Join(errs...)
	}
	left, _, err := o.parkedMembers(ctx, p, sent)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	if len(left) > 0 {
		errs = append(errs, fmt.Errorf("%s still parked after the resume", strings.Join(left, ", ")))
	}
	return slices.DeleteFunc(sent, func(a string) bool { return slices.Contains(left, a) }), errors.Join(errs...)
}

// parkedMembers asks proxy p which of want it has parked or paused, in want's order; known is false when
// its agent is too old to tell.
func (o *Orchestrator) parkedMembers(ctx context.Context, p core.Instance, want []string) (parked []string, known bool, err error) {
	// The target is for older agents only: without one they refuse the request for that instead.
	res, err := o.memberControl(ctx, "mysql", &p, "proxy_members", want[0], want)
	if err != nil {
		if strings.Contains(err.Error(), "does not support proxy_members") {
			return nil, false, nil
		}
		return nil, false, err
	}
	got := append(strings.Split(res.GetPosition(), ","), res.GetPaused()...)
	return slices.DeleteFunc(slices.Clone(want), func(a string) bool { return !slices.Contains(got, a) }), true, nil
}

// answersAsRecorded asks member m itself for its role.
func (o *Orchestrator) answersAsRecorded(ctx context.Context, m core.DBMember, in *core.Instance, aliases []string) error {
	if in == nil || !o.connected(in.NodeID) {
		return errors.New("it does not run, or its node is offline")
	}
	sctx, cancel := context.WithTimeout(ctx, promotionStatusTimeout)
	defer cancel()
	st, err := o.memberControl(sctx, "mysql", in, "status", "", aliases)
	if err != nil {
		return err
	}
	if st.GetRole() != string(m.Role) {
		return fmt.Errorf("it is recorded as %s and answers as %q", m.Role, st.GetRole())
	}
	return nil
}
