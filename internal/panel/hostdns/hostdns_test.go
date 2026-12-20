package hostdns

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/presence"
)

const base = "berth.example.com"

var (
	usWest = core.Node{ID: "n_us", Name: "us", Region: "us-west", Status: core.NodeOnline, Ingress: true, Worker: true, PublicIP: "45.0.0.1"}
	sg     = core.Node{ID: "n_sg", Name: "sg", Region: "sg", Status: core.NodeOnline, Ingress: true, Worker: true, PublicIP: "43.0.0.2"}
	seoul  = core.Node{ID: "n_kr", Name: "kr", Region: "seoul", Status: core.NodeOnline, Ingress: true, Worker: true, PublicIP: "43.0.0.3"}
	usWork = core.Node{ID: "n_usw", Name: "usw", Region: "us-west", Status: core.NodeOnline, Worker: true, PublicIP: "45.0.0.9"}
	euWork = core.Node{ID: "n_eu", Name: "eu", Region: "eu", Status: core.NodeOnline, Worker: true, PublicIP: "51.0.0.1"}
)

func inst(id, svc, node string) core.Instance {
	return core.Instance{ID: id, OrgID: "org_a", ServiceID: svc, EnvironmentID: "env_p", NodeID: node, State: core.InstanceHealthy, Weight: 100, BackendAddr: "100.64.0.1:32768"}
}

func dom(host, svc string) core.Domain {
	return core.Domain{ID: "dom_" + svc, OrgID: "org_a", ServiceID: svc, EnvironmentID: "env_p", Hostname: host, Generated: true}
}

func TestWanted(t *testing.T) {
	nodes := []core.Node{usWest, sg, seoul, usWork, euWork}
	offline := func(n core.Node) core.Node { n.Status = core.NodeOffline; return n }
	cases := []struct {
		name      string
		nodes     []core.Node
		domains   []core.Domain
		instances []core.Instance
		want      map[string][]string
	}{
		{
			name:      "runs on one ingress: only that ingress",
			domains:   []core.Domain{dom("web-production.acme."+base, "web")},
			instances: []core.Instance{inst("i1", "web", "n_us")},
			want:      map[string][]string{"web-production.acme." + base: {"45.0.0.1"}},
		},
		{
			name:      "runs on two ingress nodes: both",
			domains:   []core.Domain{dom("web-production.acme."+base, "web")},
			instances: []core.Instance{inst("i1", "web", "n_us"), inst("i2", "web", "n_sg"), inst("i3", "web", "n_sg")},
			want:      map[string][]string{"web-production.acme." + base: {"43.0.0.2", "45.0.0.1"}},
		},
		{
			name:      "an ingress that went offline leaves the set",
			nodes:     []core.Node{usWest, offline(sg), seoul},
			domains:   []core.Domain{dom("web-production.acme."+base, "web")},
			instances: []core.Instance{inst("i1", "web", "n_us"), inst("i2", "web", "n_sg")},
			want:      map[string][]string{"web-production.acme." + base: {"45.0.0.1"}},
		},
		{
			name:      "every node offline: the wildcard answers",
			nodes:     []core.Node{offline(usWest), sg, seoul},
			domains:   []core.Domain{dom("web-production.acme."+base, "web")},
			instances: []core.Instance{inst("i1", "web", "n_us")},
			want:      map[string][]string{},
		},
		{
			name:      "runs on a worker: ingress nodes of its region",
			domains:   []core.Domain{dom("web-production.acme."+base, "web")},
			instances: []core.Instance{inst("i1", "web", "n_usw")},
			want:      map[string][]string{"web-production.acme." + base: {"45.0.0.1"}},
		},
		{
			name:      "runs where no ingress is near: the wildcard answers",
			domains:   []core.Domain{dom("web-production.acme."+base, "web")},
			instances: []core.Instance{inst("i1", "web", "n_eu")},
			want:      map[string][]string{},
		},
		{
			name:    "not healthy or not routed: the wildcard answers",
			domains: []core.Domain{dom("web-production.acme."+base, "web")},
			instances: []core.Instance{
				func() core.Instance { i := inst("i1", "web", "n_us"); i.State = core.InstanceStarting; return i }(),
				func() core.Instance { i := inst("i2", "web", "n_sg"); i.Weight = 0; return i }(),
			},
			want: map[string][]string{},
		},
		{
			name: "custom, foreign-base, database-namespace and bucket hostnames are never published",
			domains: []core.Domain{
				{OrgID: "org_a", ServiceID: "web", EnvironmentID: "env_p", Hostname: "shop.example.org"},
				{OrgID: "org_a", ServiceID: "web", EnvironmentID: "env_p", Hostname: "web-production-acme.1.2.3.4.sslip.io", Generated: true},
				{OrgID: "org_a", ServiceID: "web", EnvironmentID: "env_p", Hostname: "web-production.db." + base, Generated: true},
				{OrgID: "org_a", ServiceID: "web", EnvironmentID: "env_p", Hostname: "files.acme." + base, Generated: true, StorageBucket: "b"},
			},
			instances: []core.Instance{inst("i1", "web", "n_us")},
			want:      map[string][]string{},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ns := tt.nodes
			if ns == nil {
				ns = nodes
			}
			got := Wanted(base, tt.domains, tt.instances, ns)
			if !maps.EqualFunc(got, tt.want, slices.Equal) {
				t.Fatalf("Wanted = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPublicIPv4(t *testing.T) {
	for _, tt := range []struct {
		addrs []string
		want  string
	}{
		{[]string{"45.0.0.1"}, "45.0.0.1"},
		{[]string{"46.0.0.1", "45.0.0.1"}, "46.0.0.1"},
		{[]string{"2001:db8::1", "45.0.0.1"}, "45.0.0.1"},
		{[]string{"10.0.0.1"}, ""},
		{[]string{"127.0.0.1"}, ""},
		{[]string{"2001:db8::1"}, ""},
		{nil, ""},
	} {
		if got := publicIPv4(tt.addrs); got != tt.want {
			t.Errorf("publicIPv4(%v) = %q, want %q", tt.addrs, got, tt.want)
		}
	}
}

type fakeSystem struct {
	orgs     []core.Org
	nodes    []core.Node
	settings map[string][]byte
	fail     error
}

func (s *fakeSystem) ListOrgs(context.Context) ([]core.Org, error)   { return s.orgs, s.fail }
func (s *fakeSystem) ListNodes(context.Context) ([]core.Node, error) { return s.nodes, nil }
func (s *fakeSystem) SystemSetting(_ context.Context, k string) ([]byte, error) {
	if b, ok := s.settings[k]; ok {
		return b, nil
	}
	return nil, core.ErrNotFound
}
func (s *fakeSystem) PutSystemSetting(_ context.Context, k string, v []byte) error {
	s.settings[k] = v
	return nil
}

// fakeTenants is the scoped store: each organization sees only its own rows.
type fakeTenants struct {
	domains   []core.Domain
	instances []core.Instance
}

type fakeTenant struct {
	org string
	all *fakeTenants
}

func (t fakeTenant) Projects(context.Context) ([]core.Project, error) {
	return []core.Project{{ID: "prj_" + t.org}}, nil
}
func (t fakeTenant) ProjectDomains(_ context.Context, project string) ([]core.Domain, error) {
	var out []core.Domain
	for _, d := range t.all.domains {
		if d.OrgID == t.org && project == "prj_"+t.org {
			out = append(out, d)
		}
	}
	return out, nil
}
func (t fakeTenant) ProjectServiceInstances(_ context.Context, project string) ([]core.Instance, error) {
	var out []core.Instance
	for _, i := range t.all.instances {
		if i.OrgID == t.org && project == "prj_"+t.org {
			out = append(out, i)
		}
	}
	return out, nil
}

type fakeRecords struct {
	recs    map[string][]string
	writes  int
	lookups int
	err     error
}

func (r *fakeRecords) LookupA(_ context.Context, n string) ([]string, error) {
	r.lookups++
	return slices.Clone(r.recs[n]), nil
}
func (r *fakeRecords) SetA(_ context.Context, n string, ips []string) error {
	if r.err != nil {
		return r.err
	}
	r.writes++
	if len(ips) == 0 {
		delete(r.recs, n)
	} else {
		r.recs[n] = slices.Clone(ips)
	}
	return nil
}

type world struct {
	sys     *fakeSystem
	tenants *fakeTenants
	recs    *fakeRecords
	now     time.Time
	log     *bytes.Buffer
}

func newWorld() *world {
	return &world{
		sys:     &fakeSystem{orgs: []core.Org{{ID: "org_a", Slug: "evumi"}, {ID: "org_b", Slug: "other"}}, nodes: []core.Node{usWest, sg, seoul}, settings: map[string][]byte{}},
		tenants: &fakeTenants{},
		recs:    &fakeRecords{recs: map[string][]string{}},
		now:     time.Unix(1_800_000_000, 0),
		log:     &bytes.Buffer{},
	}
}

func (w *world) publisher(mod func(*Config)) *Publisher {
	cfg := Config{
		System: w.sys, Org: func(id string) Tenant { return fakeTenant{org: id, all: w.tenants} },
		BaseDomain: base, Orgs: []string{"evumi"}, Log: slog.New(slog.NewTextHandler(w.log, nil)), Now: func() time.Time { return w.now },
		Records: func(context.Context) (Records, error) { return w.recs, nil },
	}
	if mod != nil {
		mod(&cfg)
	}
	return New(cfg)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestPublisherLifecycle(t *testing.T) {
	ctx := context.Background()
	host := "evumi-production.evumi." + base
	w := newWorld()
	w.tenants.domains = []core.Domain{dom(host, "web"), {ID: "d2", OrgID: "org_b", ServiceID: "x", EnvironmentID: "env_p", Hostname: "x-production.other." + base, Generated: true}}
	w.tenants.instances = []core.Instance{inst("i1", "web", "n_us"), {ID: "i9", OrgID: "org_b", ServiceID: "x", EnvironmentID: "env_p", NodeID: "n_sg", State: core.InstanceHealthy, Weight: 100, BackendAddr: "100.64.0.2:1"}}
	p := w.publisher(nil)
	must(t, p.Sync(ctx))
	if got := w.recs.recs[host]; !slices.Equal(got, []string{"45.0.0.1"}) {
		t.Fatalf("record = %v", got)
	}
	if _, ok := w.recs.recs["x-production.other."+base]; ok {
		t.Fatal("an organization that was not selected got a record")
	}
	if ips, ok := p.Published(host); !ok || !slices.Equal(ips, []string{"45.0.0.1"}) {
		t.Fatalf("Published = %v %v", ips, ok)
	}

	// Steady state: no provider calls at all.
	writes, lookups := w.recs.writes, w.recs.lookups
	must(t, p.Sync(ctx))
	if w.recs.writes != writes || w.recs.lookups != lookups {
		t.Fatal("steady pass called the provider")
	}

	// Scale out to sg: both nodes.
	w.tenants.instances = append(w.tenants.instances, inst("i2", "web", "n_sg"))
	must(t, p.Sync(ctx))
	if got := w.recs.recs[host]; !slices.Equal(got, []string{"43.0.0.2", "45.0.0.1"}) {
		t.Fatalf("after scale out = %v", got)
	}

	// A store failure never deletes anything.
	w.sys.fail = errors.New("db busy")
	if err := p.Sync(ctx); err == nil || len(w.recs.recs[host]) != 2 {
		t.Fatalf("failed read acted: %v %v", err, w.recs.recs[host])
	}
	w.sys.fail = nil

	// A restarted panel picks up what it owns: drift is repaired at the first verification.
	w.recs.recs[host] = []string{"1.2.3.4"}
	p = w.publisher(nil)
	must(t, p.Sync(ctx))
	if got := w.recs.recs[host]; !slices.Equal(got, []string{"43.0.0.2", "45.0.0.1"}) {
		t.Fatalf("drift not repaired: %v", got)
	}

	// Moved to a node far from every ingress: the record goes, the wildcard answers.
	w.sys.nodes = append(w.sys.nodes, euWork)
	w.tenants.instances = []core.Instance{inst("i3", "web", "n_eu")}
	must(t, p.Sync(ctx))
	if _, ok := w.recs.recs[host]; ok {
		t.Fatal("record kept with no near ingress")
	}

	// Turned off: owned names are removed.
	w.tenants.instances = []core.Instance{inst("i1", "web", "n_us")}
	must(t, p.Sync(ctx))
	p = w.publisher(func(c *Config) { c.Orgs = nil })
	must(t, p.Sync(ctx))
	if _, ok := w.recs.recs[host]; ok {
		t.Fatal("record kept after turning off")
	}
}

// Records someone else made are never adopted, even when they hold exactly the wanted
// addresses: the publisher would otherwise delete them when the service moves.
func TestPublisherNeverAdoptsForeignRecords(t *testing.T) {
	ctx := context.Background()
	host := "evumi-production.evumi." + base
	w := newWorld()
	w.tenants.domains = []core.Domain{dom(host, "web")}
	w.tenants.instances = []core.Instance{inst("i1", "web", "n_us")}
	w.recs.recs[host] = []string{"45.0.0.1"} // made by hand, matching
	p := w.publisher(nil)
	must(t, p.Sync(ctx))
	if w.recs.writes != 0 {
		t.Fatal("wrote over a foreign record")
	}
	if ips, _ := p.Published(host); len(ips) != 0 {
		t.Fatalf("foreign record reported as published: %v", ips)
	}
	// The service moves: the hand-made record stays exactly as it was.
	w.tenants.instances = []core.Instance{inst("i2", "web", "n_sg")}
	w.now = w.now.Add(time.Hour) // a verification pass looks again
	must(t, p.Sync(ctx))
	if got := w.recs.recs[host]; !slices.Equal(got, []string{"45.0.0.1"}) || w.recs.writes != 0 {
		t.Fatalf("foreign record changed: %v", got)
	}
	if n := strings.Count(w.log.String(), "did not create"); n != 1 {
		t.Fatalf("foreign record logged %d times, want once", n)
	}
	// Once it is removed by hand, the name becomes the publisher's.
	delete(w.recs.recs, host)
	w.now = w.now.Add(time.Hour)
	must(t, p.Sync(ctx))
	if got := w.recs.recs[host]; !slices.Equal(got, []string{"43.0.0.2"}) {
		t.Fatalf("after removal: %v", got)
	}
}

// After the base domain changes, names under the old one cannot go through the provider: they
// are forgotten once instead of failing every pass.
func TestPublisherForgetsOutOfScopeNames(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	w.sys.settings[settingKey] = []byte(`{"web-production.evumi.old.example.com":["45.0.0.1"]}`)
	p := w.publisher(nil)
	must(t, p.Sync(ctx))
	must(t, p.Sync(ctx))
	if strings.Contains(string(w.sys.settings[settingKey]), "old.example.com") {
		t.Fatalf("stale name kept: %s", w.sys.settings[settingKey])
	}
	if n := strings.Count(w.log.String(), "outside the base domain"); n != 1 {
		t.Fatalf("logged %d times, want once", n)
	}
}

// A failed write is retried on the next pass, not only at the next verification, and the
// name is not reported as published meanwhile.
func TestPublisherRetriesFailedWrite(t *testing.T) {
	ctx := context.Background()
	host := "evumi-production.evumi." + base
	w := newWorld()
	w.tenants.domains = []core.Domain{dom(host, "web")}
	w.tenants.instances = []core.Instance{inst("i1", "web", "n_us")}
	w.recs.err = errors.New("rate limited")
	p := w.publisher(nil)
	if err := p.Sync(ctx); err == nil {
		t.Fatal("no error")
	}
	if ips, _ := p.Published(host); len(ips) != 0 {
		t.Fatalf("failed write reported as published: %v", ips)
	}
	w.recs.err = nil
	must(t, p.Sync(ctx))
	if got := w.recs.recs[host]; !slices.Equal(got, []string{"45.0.0.1"}) {
		t.Fatalf("not retried: %v", got)
	}
}

func TestPublisherBudgets(t *testing.T) {
	ctx := context.Background()
	w := newWorld()
	w.sys.orgs = []core.Org{{ID: "org_a", Slug: "acme"}}
	for _, s := range []string{"a", "b", "c", "d", "e"} {
		w.tenants.domains = append(w.tenants.domains, dom(s+"-production.acme."+base, s))
		w.tenants.instances = append(w.tenants.instances, inst("i"+s, s, "n_us"))
	}
	p := w.publisher(func(c *Config) { c.Orgs = []string{"*"}; c.MaxWrites = 2; c.MaxLookups = 2 })
	for i, want := range []int{2, 4, 5} {
		must(t, p.Sync(ctx))
		if len(w.recs.recs) != want {
			t.Fatalf("pass %d: %d records, want %d", i, len(w.recs.recs), want)
		}
	}
	// A verification sweep of five names under a budget of two lookups per pass: three passes,
	// each looking at different names, then the sweep is done and lookups stop.
	w.now = w.now.Add(time.Hour)
	w.recs.lookups = 0
	for range 3 {
		must(t, p.Sync(ctx))
	}
	if w.recs.lookups != 5 {
		t.Fatalf("sweep looked up %d names, want 5", w.recs.lookups)
	}
	must(t, p.Sync(ctx))
	if w.recs.lookups != 5 {
		t.Fatalf("lookups after the sweep finished: %d", w.recs.lookups)
	}
}

// A provider that stays unavailable is logged once (and hourly), not every pass.
func TestReportDeduplicates(t *testing.T) {
	w := newWorld()
	p := w.publisher(nil)
	for range 5 {
		p.report(errors.New("no DNS provider"))
	}
	w.now = w.now.Add(2 * time.Hour)
	p.report(errors.New("no DNS provider"))
	p.report(nil)
	p.report(nil)
	out := w.log.String()
	if n := strings.Count(out, "no DNS provider"); n != 2 {
		t.Fatalf("logged %d times, want 2:\n%s", n, out)
	}
	if n := strings.Count(out, "recovered"); n != 1 {
		t.Fatalf("recovery logged %d times", n)
	}
}

// A service on a worker whose only regional ingress is offline gets no record: the wildcard
// answers, rather than an exact record naming only the dead ingress (PR #90 review).
func TestWantedOfflineRegionalIngress(t *testing.T) {
	offUS := usWest
	offUS.Status = core.NodeOffline // agentsrv marks it offline; OfflineState stays in service
	got := Wanted(base, []core.Domain{dom("web-production.acme."+base, "web")}, []core.Instance{inst("i1", "web", "n_usw")}, []core.Node{offUS, sg, seoul, usWork})
	if len(got) != 0 {
		t.Fatalf("Wanted = %v, want the wildcard", got)
	}
}

// A node whose control stream dropped keeps its records while it is expected back (the
// 2026-12 Seoul incident: six ~55 s panel-link drops; the node kept serving the whole time, and
// moving the name to the wildcard would have sent visitors to ingress nodes across that link).
func TestWantedKeepsReconnectingNode(t *testing.T) {
	host := "web-production.acme." + base
	now := time.Date(2026, 12, 20, 3, 25, 0, 0, time.UTC)
	clock := presence.Clock{Started: now.Add(-time.Hour), Now: func() time.Time { return now }, Grace: 2 * time.Minute}
	away := func(d time.Duration) core.Node {
		n := seoul
		n.Status, n.LastSeen = core.NodeOffline, now.Add(-d)
		return n
	}
	doms := []core.Domain{dom(host, "web")}
	insts := []core.Instance{inst("i1", "web", seoul.ID)}
	tests := []struct {
		name  string
		seoul core.Node
		kept  bool
	}{
		{"online", seoul, true},
		{"away 55 s, inside the grace", away(55 * time.Second), true},
		{"away past the grace", away(3 * time.Minute), false},
	}
	for _, tc := range tests {
		got := WantedServing(base, doms, insts, []core.Node{usWest, sg, tc.seoul}, clock.Serving)
		if _, ok := got[host]; ok != tc.kept {
			t.Errorf("%s: records %v, kept = %v", tc.name, got, tc.kept)
		}
		if ips := got[host]; tc.kept && (len(ips) != 1 || ips[0] != seoul.PublicIP) {
			t.Errorf("%s: addresses %v", tc.name, ips)
		}
	}
	// Taken out of service by the operator: gone at once, grace or not.
	drained := away(10 * time.Second)
	drained.OfflineState = core.NodeOfflineDone
	if got := WantedServing(base, doms, insts, []core.Node{usWest, sg, drained}, clock.Serving); len(got) != 0 {
		t.Errorf("drained node kept its records: %v", got)
	}
}

// partialRecords creates the first address of a write, then fails: the provider state a
// rate limit or timeout leaves halfway through a multi-address SetA.
type partialRecords struct {
	fakeRecords
	failing bool
}

func (r *partialRecords) SetA(ctx context.Context, n string, ips []string) error {
	if r.failing && len(ips) > 1 {
		r.recs[n] = slices.Clone(ips[:1])
		return errors.New("rate limited")
	}
	return r.fakeRecords.SetA(ctx, n, ips)
}

// The publisher's own partial records stay its own: the name is claimed before the first
// write, so neither the next pass nor a restarted panel mistakes them for someone else's
// (PR #90 review).
func TestPublisherKeepsOwnershipOfPartialWrites(t *testing.T) {
	ctx := context.Background()
	host := "evumi-production.evumi." + base
	for _, restart := range []bool{false, true} {
		w := newWorld()
		w.tenants.domains = []core.Domain{dom(host, "web")}
		w.tenants.instances = []core.Instance{inst("i1", "web", "n_us"), inst("i2", "web", "n_sg")}
		recs := &partialRecords{fakeRecords: fakeRecords{recs: map[string][]string{}}, failing: true}
		pub := func() *Publisher {
			return w.publisher(func(c *Config) { c.Records = func(context.Context) (Records, error) { return recs, nil } })
		}
		p := pub()
		if err := p.Sync(ctx); err == nil {
			t.Fatal("no error from the partial write")
		}
		if got := recs.recs[host]; len(got) != 1 {
			t.Fatalf("setup: provider holds %v, want one address", got)
		}
		if !strings.Contains(string(w.sys.settings[settingKey]), host) {
			t.Fatalf("restart=%v: the name was not claimed before writing: %s", restart, w.sys.settings[settingKey])
		}
		recs.failing = false
		if restart {
			p = pub()
		}
		must(t, p.Sync(ctx))
		if got := recs.recs[host]; !slices.Equal(got, []string{"43.0.0.2", "45.0.0.1"}) {
			t.Fatalf("restart=%v: partial records not completed: %v", restart, got)
		}
		if strings.Contains(w.log.String(), "did not create") {
			t.Fatalf("restart=%v: own partial records treated as someone else's", restart)
		}
		// Still the publisher's: turning the organization off removes them.
		p = w.publisher(func(c *Config) { c.Orgs = nil; c.Records = func(context.Context) (Records, error) { return recs, nil } })
		must(t, p.Sync(ctx))
		if _, ok := recs.recs[host]; ok {
			t.Fatalf("restart=%v: records kept after turning off", restart)
		}
	}
}
