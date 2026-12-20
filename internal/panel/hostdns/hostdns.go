// Package hostdns publishes placement-aware DNS for generated hostnames: a generated name
// resolves to the ingress nodes that run a healthy instance of its service (else ingress nodes
// in the instances' regions) instead of the organization wildcard, which lists every ingress
// node and makes most requests cross regions over the mesh. Without such a node the name has
// no record of its own and the wildcard answers. See docs/ARCHITECTURE.md "Placement-aware
// generated hostnames".
package hostdns

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/dnscheck"
	"github.com/evumi/berth/internal/panel/routing"
)

// Records is the DNS provider side (certs.HostRecords).
type Records interface {
	LookupA(ctx context.Context, name string) ([]string, error)
	SetA(ctx context.Context, name string, ips []string) error
}

// System is the unscoped part of the store: organizations, nodes and the publisher's own
// setting. Tenant data is read through Tenant only.
type System interface {
	ListOrgs(ctx context.Context) ([]core.Org, error)
	ListNodes(ctx context.Context) ([]core.Node, error)
	SystemSetting(ctx context.Context, key string) ([]byte, error)
	PutSystemSetting(ctx context.Context, key string, value []byte) error
}

// Tenant is one organization's scoped store (store.OrgStore).
type Tenant interface {
	Projects(ctx context.Context) ([]core.Project, error)
	ProjectDomains(ctx context.Context, projectID string) ([]core.Domain, error)
	ProjectServiceInstances(ctx context.Context, projectID string) ([]core.Instance, error)
}

// settingKey holds the names this publisher created, name -> addresses. Only those are ever
// changed or deleted; a record someone else created is left alone, even when it matches.
const settingKey = "generated_host_dns"

// Config of a Publisher.
type Config struct {
	System System
	// Org returns the scoped store of one organization.
	Org func(orgID string) Tenant
	// Records opens the DNS provider; an error (none configured) skips the pass.
	Records    func(ctx context.Context) (Records, error)
	BaseDomain string
	// Orgs selects the organizations by slug or id; "*" selects all. Empty: off, and names
	// published before are removed.
	Orgs []string
	// Serving tells whether a node still serves: online, or disconnected from the panel but
	// inside its reconnect window (presence.Clock.Serving, as the route tables use). A dropped
	// control stream says nothing about the node's public address, so its records stay until
	// the window ends; without this a blip on the panel link moves a single-region service's
	// name back to the wildcard, onto the ingress nodes that reach it across that same link.
	// Nil: only online nodes serve.
	Serving func(core.Node) bool
	// Interval between passes (default 15 s); Kick runs one sooner.
	Interval time.Duration
	// Verify: how often owned records are compared with the provider (default 10 min).
	Verify time.Duration
	// MaxWrites and MaxLookups per pass (default 25 and 50); the rest follow on later passes.
	MaxWrites  int
	MaxLookups int
	Log        *slog.Logger
	Now        func() time.Time
}

// Publisher keeps the records current.
type Publisher struct {
	cfg  Config
	kick chan struct{}

	mu       sync.Mutex
	owned    map[string][]string // as last saved: what this publisher created
	loaded   bool
	active   bool            // the provider was reachable on the last pass
	retry    map[string]bool // owned names whose last write failed
	skipped  map[string]bool // names with someone else's records, logged once
	swept    map[string]bool // owned names compared with the provider in the current sweep
	verified time.Time       // when the last sweep finished

	lastErr   string // Run logs a failure when it changes, or hourly while it lasts
	lastErrAt time.Time
}

func New(cfg Config) *Publisher {
	if cfg.Interval <= 0 {
		cfg.Interval = 15 * time.Second
	}
	if cfg.Verify <= 0 {
		cfg.Verify = 10 * time.Minute
	}
	if cfg.MaxWrites <= 0 {
		cfg.MaxWrites = 25
	}
	if cfg.MaxLookups <= 0 {
		cfg.MaxLookups = 50
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cfg.BaseDomain = strings.ToLower(strings.TrimSuffix(cfg.BaseDomain, "."))
	return &Publisher{cfg: cfg, kick: make(chan struct{}, 1), retry: map[string]bool{}, skipped: map[string]bool{}, swept: map[string]bool{}}
}

// Kick asks for a pass soon (instances changed). It never blocks.
func (p *Publisher) Kick() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

// Run passes until ctx ends.
func (p *Publisher) Run(ctx context.Context) {
	t := time.NewTicker(p.cfg.Interval)
	defer t.Stop()
	for {
		if err := p.Sync(ctx); ctx.Err() == nil {
			p.report(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-p.kick:
			// Let a burst of instance changes (a rollout) settle into one pass.
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}
}

// report logs a failure once, again hourly while it lasts, and its recovery: a missing DNS
// provider would otherwise warn every pass.
func (p *Publisher) report(err error) {
	now := p.cfg.Now()
	switch {
	case err == nil && p.lastErr != "":
		p.cfg.Log.Info("generated hostname DNS recovered")
		p.lastErr = ""
	case err != nil && (err.Error() != p.lastErr || now.Sub(p.lastErrAt) >= time.Hour):
		p.cfg.Log.Warn("generated hostname DNS", "err", err)
		p.lastErr, p.lastErrAt = err.Error(), now
	}
}

// Published returns the addresses a generated hostname resolves to through its own record,
// and whether publishing is on and working. ok with no addresses: the wildcard answers.
func (p *Publisher) Published(host string) (ips []string, ok bool) {
	if p == nil {
		return nil, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	host = strings.ToLower(host)
	if p.retry[host] {
		return nil, p.active
	}
	return slices.Clone(p.owned[host]), p.active
}

// Enabled reports whether org's generated hostnames are placement-aware.
func (p *Publisher) Enabled(org core.Org) bool {
	if p == nil || p.cfg.BaseDomain == "" {
		return false
	}
	for _, o := range p.cfg.Orgs {
		if o == "*" || o == org.ID || strings.EqualFold(o, org.Slug) {
			return true
		}
	}
	return false
}

// Sync runs one pass. Sync is not safe for concurrent use; Run is its only caller.
func (p *Publisher) Sync(ctx context.Context) error {
	if err := p.load(ctx); err != nil {
		return err
	}
	want, err := p.wanted(ctx)
	if err != nil {
		return err // never act on a partial view: it would delete records
	}
	p.mu.Lock()
	owned := maps.Clone(p.owned)
	p.mu.Unlock()
	verify := p.cfg.Now().Sub(p.verified) >= p.cfg.Verify

	// A name outside the namespace the provider accepts (the base domain changed) can be
	// neither updated nor deleted through it: forget it, once, rather than fail every pass.
	for n := range owned {
		if _, err := certs.CheckGeneratedName(p.cfg.BaseDomain, n); err != nil {
			delete(owned, n)
			p.setRetry(n, false)
			p.cfg.Log.Warn("generated hostname DNS: a record Berth created is outside the base domain now; remove it at the DNS provider", "host", n)
		}
	}

	names := map[string]bool{}
	for n := range want {
		names[n] = true
	}
	for n := range owned {
		names[n] = true
	}
	var todo []string
	for n := range names {
		w, has := want[n]
		o, own := owned[n]
		switch {
		case own && (!slices.Equal(w, o) || p.isRetry(n) || verify && !p.swept[n]):
			todo = append(todo, n)
		case !own && has && (!p.skipped[n] || verify):
			// A name left alone for someone else's records is looked at again only when verifying.
			todo = append(todo, n)
		}
	}
	sort.Strings(todo)

	var errs []error
	if len(todo) > 0 {
		recs, err := p.cfg.Records(ctx)
		if err != nil {
			p.setActive(false)
			return errors.Join(err, p.save(ctx, owned))
		}
		p.setActive(true)
		errs = p.apply(ctx, recs, todo, want, owned, verify)
	}
	if err := p.save(ctx, owned); err != nil {
		errs = append(errs, err)
	}
	if verify && len(errs) == 0 && p.sweepDone(owned) {
		p.verified, p.swept = p.cfg.Now(), map[string]bool{}
	}
	return errors.Join(errs...)
}

func (p *Publisher) apply(ctx context.Context, recs Records, todo []string, want, owned map[string][]string, verify bool) []error {
	var errs []error
	writes, lookups := 0, 0
	for _, n := range todo {
		if writes >= p.cfg.MaxWrites || lookups >= p.cfg.MaxLookups {
			break
		}
		w := want[n]
		o, own := owned[n]
		switch {
		case own && slices.Equal(w, o) && !p.isRetry(n):
			// Verification: rewrite only when the provider drifted.
			lookups++
			cur, err := recs.LookupA(ctx, n)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			p.swept[n] = true
			if slices.Equal(cur, w) {
				continue
			}
		case !own:
			lookups++
			cur, err := recs.LookupA(ctx, n)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if len(cur) > 0 {
				// Someone else's records, even when they match: never adopted, so never deleted.
				if !p.skipped[n] {
					p.skipped[n] = true
					p.cfg.Log.Warn("generated hostname DNS: the name has A records Berth did not create; leaving them", "host", n)
				}
				continue
			}
			delete(p.skipped, n)
			// Claim the name before writing, so records a crash leaves behind are still ours.
			owned[n] = w
			if err := p.save(ctx, owned); err != nil {
				delete(owned, n)
				errs = append(errs, err)
				continue
			}
		}
		writes++
		if err := recs.SetA(ctx, n, w); err != nil {
			p.setRetry(n, true)
			errs = append(errs, err)
			continue
		}
		p.setRetry(n, false)
		if verify {
			p.swept[n] = true // a write outside a sweep says nothing about the next one
		}
		if len(w) == 0 {
			delete(owned, n)
		} else {
			owned[n] = w
		}
		p.cfg.Log.Info("generated hostname DNS", "host", n, "addresses", strings.Join(w, ","))
	}
	return errs
}

// sweepDone: every owned name was compared with the provider since the sweep began.
func (p *Publisher) sweepDone(owned map[string][]string) bool {
	for n := range owned {
		if !p.swept[n] {
			return false
		}
	}
	return true
}

func (p *Publisher) isRetry(n string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.retry[n]
}

func (p *Publisher) setRetry(n string, v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if v {
		p.retry[n] = true
	} else {
		delete(p.retry, n)
	}
}

func (p *Publisher) setActive(v bool) {
	p.mu.Lock()
	p.active = v
	p.mu.Unlock()
}

func (p *Publisher) load(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded {
		return nil
	}
	p.owned = map[string][]string{}
	b, err := p.cfg.System.SystemSetting(ctx, settingKey)
	if errors.Is(err, core.ErrNotFound) {
		p.loaded = true
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &p.owned); err != nil {
		return err
	}
	p.loaded = true
	return nil
}

// save persists owned when it differs from what was saved last.
func (p *Publisher) save(ctx context.Context, owned map[string][]string) error {
	p.mu.Lock()
	same := maps.EqualFunc(owned, p.owned, slices.Equal)
	p.mu.Unlock()
	if same {
		return nil
	}
	b, err := json.Marshal(owned)
	if err != nil {
		return err
	}
	if err := p.cfg.System.PutSystemSetting(ctx, settingKey, b); err != nil {
		return err
	}
	p.mu.Lock()
	p.owned = maps.Clone(owned)
	p.mu.Unlock()
	return nil
}

func (p *Publisher) wanted(ctx context.Context) (map[string][]string, error) {
	out := map[string][]string{}
	if p.cfg.BaseDomain == "" || len(p.cfg.Orgs) == 0 {
		return out, nil
	}
	orgs, err := p.cfg.System.ListOrgs(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := p.cfg.System.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, o := range orgs {
		if !p.Enabled(o) {
			continue
		}
		t := p.cfg.Org(o.ID)
		projects, err := t.Projects(ctx)
		if err != nil {
			return nil, err
		}
		for _, pr := range projects {
			domains, err := t.ProjectDomains(ctx, pr.ID)
			if err != nil {
				return nil, err
			}
			instances, err := t.ProjectServiceInstances(ctx, pr.ID)
			if err != nil {
				return nil, err
			}
			maps.Copy(out, WantedServing(p.cfg.BaseDomain, domains, instances, nodes, p.cfg.Serving))
		}
	}
	return out, nil
}

// Wanted is the record set of every generated hostname whose service has a near ingress
// node: the ingress nodes running a healthy, routed instance; without one, the ingress nodes
// in those instances' regions. Only online nodes in service count, so a node that went away
// leaves the set at the next pass. Names with neither are absent (the wildcard answers).
// Addresses are sorted public IPv4 addresses.
func Wanted(base string, domains []core.Domain, instances []core.Instance, nodes []core.Node) map[string][]string {
	return WantedServing(base, domains, instances, nodes, nil)
}

// WantedServing is Wanted with the caller's notion of a node that serves (Config.Serving).
func WantedServing(base string, domains []core.Domain, instances []core.Instance, nodes []core.Node, serving func(core.Node) bool) map[string][]string {
	if serving == nil {
		serving = func(n core.Node) bool { return n.Status == core.NodeOnline }
	}
	var up []core.Node
	online := map[string]bool{}
	for _, n := range nodes {
		if serving(n) && n.OfflineState == core.NodeInService {
			up = append(up, n)
			online[n.ID] = true
		}
	}
	ingresses := dnscheck.Ingresses(up)
	type key struct{ svc, env string }
	running := map[key][]core.Instance{}
	for _, i := range instances {
		if routing.Routable(i) && online[i.NodeID] {
			k := key{i.ServiceID, i.EnvironmentID}
			running[k] = append(running[k], i)
		}
	}
	out := map[string][]string{}
	for _, d := range domains {
		host, err := certs.CheckGeneratedName(base, d.Hostname)
		if !d.Generated || d.StorageBucket != "" || d.StorageEndpoint || err != nil {
			continue
		}
		where := dnscheck.PlacementOf(running[key{d.ServiceID, d.EnvironmentID}], up)
		if !where.Known() {
			continue
		}
		var ips []string
		for _, rel := range []string{dnscheck.RelationLocal, dnscheck.RelationRegion} {
			for _, ing := range ingresses {
				if dnscheck.Relation(ing, where) == rel {
					if ip := publicIPv4(ing.Addresses); ip != "" {
						ips = append(ips, ip)
					}
				}
			}
			if len(ips) > 0 {
				break
			}
		}
		if len(ips) == 0 {
			continue
		}
		slices.Sort(ips)
		out[host] = slices.Compact(ips)
	}
	return out
}

// publicIPv4 is the first public IPv4 address among an ingress node's DNS addresses.
func publicIPv4(addrs []string) string {
	for _, s := range addrs {
		if a, err := netip.ParseAddr(s); err == nil && a.Is4() && a.IsGlobalUnicast() && !a.IsPrivate() {
			return a.String()
		}
	}
	return ""
}
