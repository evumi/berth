package deploy

import (
	"context"
	"fmt"
	"maps"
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
	// checked: proxy instance -> what proxy_config last said about it.
	checked map[string]proxyCheck
	// fallback: proxy instance -> its list was the primary alone while replicas existed.
	fallback map[string]bool
	// write and writeNoted: proxy instance -> its write route, and whether the timeline says it
	// fails (writeroute.go).
	write      map[string]*writeRoute
	writeNoted map[string]bool
	kick       chan struct{}
	once       sync.Once
}

type readSent struct {
	container string
	key       string
	at        time.Time
}

// proxyCheck is the last proxy_config of one proxy container against the version the service
// wanted then. An answer is final for that pair: the proxy script writes its configuration when
// the container starts, so it changes only with a new container or a new wanted version, and
// either asks again. Without an answer (the agent failed, or an empty first line while a
// restarting proxy rewrites its file) the read is retried after a growing delay. Every read is
// an exec in the proxy, and under PgBouncer as PID 1 an older agent's BusyBox timeout leaves a
// zombie behind each time, so a proxy of an older script must not be asked every pass.
type proxyCheck struct {
	container, want string
	answered        bool // the proxy named its version
	current         bool // and it was want
	failures        int  // reads without an answer in a row
	retry           time.Time
}

// readCheckRetry is the first delay after a read without an answer; it doubles up to
// databases.ReadRefresh.
const readCheckRetry = 15 * time.Second

func readCheckDelay(failures int) time.Duration {
	d := readCheckRetry
	for i := 1; i < failures && d < databases.ReadRefresh; i++ {
		d *= 2
	}
	return min(d, databases.ReadRefresh)
}

func (s *readRouteState) init() { s.once.Do(func() { s.kick = make(chan struct{}, 1) }) }

// kickReadRoutes runs the pass soon (a deployment ended, a proxy or its node came back).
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
	// First, and done before the read lists: it holds each service's slot, which they respect.
	o.writeRoutePass(ctx, live)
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
	running := make(map[string]bool, len(live))
	for _, i := range live {
		running[i.ID] = true
	}
	o.rr.mu.Lock()
	maps.DeleteFunc(o.rr.sent, func(id string, _ readSent) bool { return !running[id] })
	maps.DeleteFunc(o.rr.checked, func(id string, _ proxyCheck) bool { return !running[id] })
	maps.DeleteFunc(o.rr.fallback, func(id string, _ bool) bool { return !running[id] })
	maps.DeleteFunc(o.rr.write, func(id string, _ *writeRoute) bool { return !running[id] })
	maps.DeleteFunc(o.rr.writeNoted, func(id string, _ bool) bool { return !running[id] })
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
	if busy || o.mysqlReopening(k.svc.ID, k.env) {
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
	want := databases.ServiceProxyConfigVersion(k.svc)
	// PostgreSQL: the databases are read once per pass on the primary, whose postgres PID 1 reaps
	// what BusyBox timeout leaves behind, and handed to each proxy, which then runs no client
	// (an older script's PgBouncer PID 1 keeps every orphan as a zombie). Only when a proxy needs
	// its list; "" lets the proxy's agent list them itself (an agent before the databases op).
	listed, dbList := false, ""
	databasesOnPrimary := func() string {
		if listed || k.svc.Source.DatabaseKind != "postgres" || inst[primary] == nil {
			return dbList
		}
		listed = true
		if res, err := o.memberControl(ctx, "postgres", inst[primary], "databases", "", nil); err == nil {
			dbList = res.GetPosition()
		}
		return dbList
	}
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
			o.rr.sent, o.rr.checked, o.rr.fallback = map[string]readSent{}, map[string]proxyCheck{}, map[string]bool{}
		}
		prev, have := o.rr.sent[p.ID]
		chk := o.rr.checked[p.ID]
		o.rr.mu.Unlock()
		pp := p
		if chk.container != p.ContainerID || chk.want != want || !chk.current {
			// A proxy of an older script has no read entry to point: the next deployment
			// replaces it (proxyOutdated), and this pass leaves it alone until then.
			if !o.checkReadProxy(ctx, k, &pp, want, chk, now) {
				continue
			}
		} else if have && prev.container == p.ContainerID && prev.key == key && now.Sub(prev.at) < databases.ReadRefresh {
			continue
		}
		list := databasesOnPrimary()
		_, err := o.memberControlAt(ctx, k.svc.Source.DatabaseKind, &pp, "proxy_read", pa, list, aliases)
		if err != nil && list != "" && strings.Contains(err.Error(), "invalid position") {
			// An agent before the list rejects it as a GTID set: it lists the databases itself.
			_, err = o.memberControl(ctx, k.svc.Source.DatabaseKind, &pp, "proxy_read", pa, aliases)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("proxy %s: %w", p.ID, err))
			continue
		}
		o.rr.mu.Lock()
		o.rr.sent[p.ID] = readSent{container: p.ContainerID, key: key, at: now}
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

// checkReadProxy reports whether proxy p runs the configuration version want, asking it
// (proxy_config) only when chk, the last check, does not settle it for this container and want.
func (o *Orchestrator) checkReadProxy(ctx context.Context, k redisTarget, p *core.Instance, want string, chk proxyCheck, now time.Time) bool {
	same := chk.container == p.ContainerID && chk.want == want
	if same && (chk.answered || now.Before(chk.retry)) {
		return chk.current
	}
	got := ""
	res, err := o.memberControl(ctx, k.svc.Source.DatabaseKind, p, "proxy_config", "", nil)
	if err == nil {
		got = strings.TrimSpace(res.GetPosition())
	}
	next := proxyCheck{container: p.ContainerID, want: want}
	if got == "" {
		if same {
			next.failures = chk.failures
		}
		next.failures++
		next.retry = now.Add(readCheckDelay(next.failures))
		o.log.Debug("read route pass: proxy configuration unread", "service", k.svc.ID, "proxy", p.ID, "failures", next.failures, "err", err)
	} else {
		next.answered, next.current = true, databases.ProxyReadRouteCompatible(k.svc, got)
		if !next.current {
			o.log.Info("read route pass: proxy runs an older configuration; it gets read entries after the database's next deployment replaces it",
				"service", k.svc.ID, "environment", k.env, "proxy", p.ID)
		}
	}
	o.rr.mu.Lock()
	o.rr.checked[p.ID] = next
	o.rr.mu.Unlock()
	return next.current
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
