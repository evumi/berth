package deploy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// Read entries of the PostgreSQL and MySQL proxies (docs/ARCHITECTURE.md §16b "Read entries").
// Each proxy serves <db>_ro (PgBouncer) or the read user (ProxySQL) from the replicas nearest
// to it, so the list a proxy gets depends on its node and on every replica's health: this pass
// computes it, sends it (DatabaseControl proxy_read) when it changed, and resends it every
// databases.ReadRefresh (PostgreSQL databases created since get their entry from it). A replica
// whose replication lag exceeds Config.ReadMaxLag, that does not replicate, or that does not
// answer, leaves the lists; with none left they name the primary alone (a fallback, noted on
// the service's timeline once when it begins and once when it ends).
//
// It does not run while a deployment of the service holds its slot: the deployment moves the
// primary and replaces proxies, and ends by kicking this pass.

// readRouteSource tells which agents serve proxy_read (the production Router does).
type readRouteSource interface {
	SupportsDBReadRoutes(nodeID string) bool
}

func (o *Orchestrator) readRoutes() readRouteSource {
	r, _ := o.router.(readRouteSource)
	return r
}

// readRouteState is the pass's memory.
type readRouteState struct {
	mu   sync.Mutex
	sent map[string]readSent // proxy instance -> what it was last given
	// verified: proxy instance -> its configuration matched the service's version.
	verified map[string]bool
	// fallback: proxy instance -> its list was the primary alone while replicas existed.
	fallback map[string]bool
	kick     chan struct{}
	once     sync.Once
}

type readSent struct {
	key string
	at  time.Time
}

func (s *readRouteState) init() { s.once.Do(func() { s.kick = make(chan struct{}, 1) }) }

// kickReadRoutes runs the pass soon (a deployment ended).
func (o *Orchestrator) kickReadRoutes() {
	o.rr.init()
	select {
	case o.rr.kick <- struct{}{}:
	default:
	}
}

func (o *Orchestrator) readRouteLoop(ctx context.Context) {
	if o.cfg.ReadRouteInterval < 0 || o.readRoutes() == nil {
		return
	}
	o.rr.init()
	t := time.NewTicker(o.cfg.ReadRouteInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-o.rr.kick:
		}
		o.readRoutePass(ctx)
	}
}

func (o *Orchestrator) readRoutePass(ctx context.Context) {
	src := o.readRoutes()
	if src == nil {
		return
	}
	live, err := o.store.System().AllLiveInstances(ctx)
	if err != nil {
		o.log.Warn("read route pass: load instances", "err", err)
		return
	}
	for _, kind := range []string{"postgres", "mysql"} {
		for _, k := range replicatedClusters(ctx, o, live, kind, func(core.Instance) bool { return true }) {
			if ctx.Err() != nil {
				return
			}
			if err := o.reconcileReadRoutes(ctx, src, k, live); err != nil {
				o.log.Warn("read route pass", "service", k.svc.ID, "environment", k.env, "err", err)
			}
		}
	}
	o.rr.mu.Lock()
	for id := range o.rr.sent {
		if !slices.ContainsFunc(live, func(i core.Instance) bool { return i.ID == id }) {
			delete(o.rr.sent, id)
			delete(o.rr.verified, id)
			delete(o.rr.fallback, id)
		}
	}
	o.rr.mu.Unlock()
}

// readTargets asks every running replica of k for its state, concurrently.
func (o *Orchestrator) readTargets(ctx context.Context, k redisTarget, ms []core.DBMember, inst map[int]*core.Instance) []databases.ReadTarget {
	out := make([]databases.ReadTarget, len(ms))
	var wg sync.WaitGroup
	for i, m := range ms {
		t := databases.ReadTarget{Alias: databases.MemberAlias(k.svc.Slug, m.Ordinal), NodeID: m.NodeID, Primary: m.Role == core.DBPrimary}
		if n, err := o.store.System().Node(ctx, m.NodeID); err == nil && n != nil {
			t.Region = n.Region
		}
		out[i] = t
		in := inst[m.Ordinal]
		if t.Primary || m.Role != core.DBReplica || in == nil || in.State != core.InstanceHealthy {
			continue
		}
		wg.Go(func() {
			res, err := o.memberControl(ctx, k.svc.Source.DatabaseKind, in, "status", "", nil)
			if err != nil {
				return
			}
			out[i].Ready = res.GetRole() == "replica" && res.GetReady()
			out[i].Known = true
			secs := res.GetLag() // MySQL: seconds
			if k.svc.Source.DatabaseKind == "postgres" {
				secs = res.GetLagSeconds()
			}
			out[i].Lag = time.Duration(secs) * time.Second
		})
	}
	wg.Wait()
	return out
}

func (o *Orchestrator) reconcileReadRoutes(ctx context.Context, src readRouteSource, k redisTarget, live []core.Instance) error {
	o.mu.Lock()
	busy := o.active[k.svc.ID+"|"+k.env] != nil || o.heldLocked(k.svc.ID, k.env)
	o.mu.Unlock()
	if busy {
		return nil
	}
	var proxies []core.Instance
	for _, i := range live {
		if i.ServiceID == k.svc.ID && i.EnvironmentID == k.env && i.Member == databases.ProxyMember &&
			i.State == core.InstanceHealthy && i.ContainerID != "" && src.SupportsDBReadRoutes(i.NodeID) {
			proxies = append(proxies, i)
		}
	}
	if len(proxies) == 0 {
		return nil
	}
	ms, inst, _, err := redisMembers(ctx, k, live)
	if err != nil {
		return err
	}
	primary := -1
	for _, m := range ms {
		if m.Role == core.DBPrimary {
			primary = m.Ordinal
		}
	}
	if primary < 0 {
		return nil // no recorded primary (a switchover is unsettled): nothing to fall back to
	}
	pa := databases.MemberAlias(k.svc.Slug, primary)
	targets := o.readTargets(ctx, k, ms, inst)
	maxLag := o.cfg.ReadMaxLag
	var errs []error
	for _, p := range proxies {
		region := ""
		if n, err := o.store.System().Node(ctx, p.NodeID); err == nil && n != nil {
			region = n.Region
		}
		aliases, fallback := databases.ReadMembers(p.NodeID, region, targets, pa, maxLag)
		key := strings.Join(aliases, ",")
		now := o.cfg.Now()
		o.rr.mu.Lock()
		if o.rr.sent == nil {
			o.rr.sent, o.rr.verified, o.rr.fallback = map[string]readSent{}, map[string]bool{}, map[string]bool{}
		}
		prev, have := o.rr.sent[p.ID]
		verified := o.rr.verified[p.ID]
		o.rr.mu.Unlock()
		if have && prev.key == key && now.Sub(prev.at) < databases.ReadRefresh {
			continue
		}
		pp := p
		if !verified {
			// A proxy of an older script has no read entry to point: the next deployment
			// replaces it (proxyOutdated), and this pass leaves it alone until then.
			res, err := o.memberControl(ctx, k.svc.Source.DatabaseKind, &pp, "proxy_config", "", nil)
			if err != nil || res.GetPosition() != databases.ServiceProxyConfigVersion(k.svc) {
				continue
			}
			o.rr.mu.Lock()
			o.rr.verified[p.ID] = true
			o.rr.mu.Unlock()
		}
		if _, err := o.memberControl(ctx, k.svc.Source.DatabaseKind, &pp, "proxy_read", pa, aliases); err != nil {
			errs = append(errs, fmt.Errorf("proxy %s: %w", p.ID, err))
			continue
		}
		o.rr.mu.Lock()
		o.rr.sent[p.ID] = readSent{key: key, at: now}
		was := o.rr.fallback[p.ID]
		replicas := len(ms) > 1
		o.rr.fallback[p.ID] = fallback && replicas
		o.rr.mu.Unlock()
		switch {
		case fallback && replicas && !was:
			o.log.Warn("read entries fall back to the primary", "service", k.svc.ID, "environment", k.env, "proxy", p.ID)
			o.serviceEvent(ctx, k.os.OrgID(), k.svc.ID, k.env, fmt.Sprintf("The read entry of the proxy on node %s falls back to the primary: no replica replicates within %s.", p.NodeID, maxLag))
		case !fallback && was:
			o.serviceEvent(ctx, k.os.OrgID(), k.svc.ID, k.env, fmt.Sprintf("The read entry of the proxy on node %s serves from replicas again.", p.NodeID))
		}
	}
	return joinErrs(errs)
}

func joinErrs(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	return fmt.Errorf("%d proxies: %w", len(errs), errs[0])
}
