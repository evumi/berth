package eastwest

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/vip"
	"github.com/evumi/berth/internal/agent/vipdns"
	"github.com/evumi/berth/internal/agentpb"
)

type fakeRoutes struct {
	mu    sync.Mutex
	specs []netfwd.RouteSpec
	link  *fakeLink // listeners need their address
	err   error
}

func (f *fakeRoutes) Apply(specs []netfwd.RouteSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range specs {
		if f.link != nil && !f.link.has(s.Listen.Addr()) {
			return fmt.Errorf("%s: address not on the link", s.Key)
		}
	}
	f.specs = append([]netfwd.RouteSpec(nil), specs...)
	return f.err
}

func (f *fakeRoutes) byKey() map[string]netfwd.RouteSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]netfwd.RouteSpec{}
	for _, s := range f.specs {
		out[s.Key] = s
	}
	return out
}

type fakeDNS struct {
	mu   sync.Mutex
	nets map[string]vipdns.Network
	fail map[string]bool // network -> cannot listen
}

func (f *fakeDNS) Apply(nets map[string]vipdns.Network) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nets = nets
	var errs []error
	for n := range nets {
		if f.fail[n] {
			errs = append(errs, fmt.Errorf("vipdns: listen udp 10.9.0.1:53 (network %q): address in use", n))
		}
	}
	return errors.Join(errs...)
}

func (f *fakeDNS) get(n string) (vipdns.Network, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.nets[n]
	return v, ok
}

type fakeLink struct {
	mu      sync.Mutex
	addrs   map[netip.Addr]bool
	ensured int
	dels    []netip.Addr
}

func (l *fakeLink) Ensure() error { l.mu.Lock(); l.ensured++; l.mu.Unlock(); return nil }
func (l *fakeLink) Addrs() ([]netip.Addr, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []netip.Addr
	for a := range l.addrs {
		out = append(out, a)
	}
	return out, nil
}
func (l *fakeLink) Add(a netip.Addr) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.addrs[a] = true
	return nil
}
func (l *fakeLink) Del(a netip.Addr) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.addrs, a)
	l.dels = append(l.dels, a)
	return nil
}
func (l *fakeLink) has(a netip.Addr) bool { l.mu.Lock(); defer l.mu.Unlock(); return l.addrs[a] }

type fakeContainers struct {
	mu  sync.Mutex
	cs  []BerthContainer
	err error
}

func (f *fakeContainers) BerthContainers(context.Context) ([]BerthContainer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]BerthContainer(nil), f.cs...), f.err
}

func (f *fakeContainers) set(cs ...BerthContainer) { f.mu.Lock(); f.cs = cs; f.mu.Unlock() }

// userContainer is a running instance on env's network; agent: created with the agent resolver.
func userContainer(env, instance string, agent bool) BerthContainer {
	l := map[string]string{docker.LabelManaged: "1", docker.LabelInstance: instance, LabelEnv: env}
	if agent {
		l[docker.LabelResolver] = docker.ResolverAgent
	}
	return BerthContainer{ID: "id-" + instance, Labels: l, Running: true, Networks: []string{"berth-" + env},
		IPs: map[string]netip.Addr{"berth-" + env: netip.MustParseAddr("172.30.0.5")}}
}

type fwdHarness struct {
	m      *Manager
	fd     *fakeDocker
	fe     *fakeExec
	routes *fakeRoutes
	dns    *fakeDNS
	link   *fakeLink
	cs     *fakeContainers
	alloc  *vip.Allocator
	state  string
	now    *time.Time
	later  *[]func()
}

var testVIPRange = netip.MustParsePrefix(vip.DefaultRange)

func newFwdHarness(t *testing.T, grace time.Duration, nets ...string) *fwdHarness {
	t.Helper()
	fd := newFakeDocker(nets...)
	for i := range fd.nets {
		fd.nets[i].Gateways = []netip.Addr{netip.AddrFrom4([4]byte{10, 9, byte(i), 1})}
	}
	h := &fwdHarness{fd: fd, fe: &fakeExec{}, dns: &fakeDNS{}, link: &fakeLink{addrs: map[netip.Addr]bool{}},
		cs: &fakeContainers{}, state: filepath.Join(t.TempDir(), "state.json")}
	h.routes = &fakeRoutes{link: h.link}
	alloc, err := vip.NewAllocator(testVIPRange, filepath.Join(t.TempDir(), "vips.json"))
	if err != nil {
		t.Fatal(err)
	}
	h.alloc = alloc
	h.m = h.build(grace)
	return h
}

func (h *fwdHarness) build(grace time.Duration) *Manager {
	m := New(Config{Docker: h.fd, Isolator: &Isolator{Exec: h.fe}, StateFile: h.state, HostAddrs: hosts, Log: quiet(),
		ReplaceGrace: grace, Containers: h.cs,
		Forward: &Forward{Routes: h.routes, DNS: h.dns, Link: h.link, Alloc: h.alloc, Range: testVIPRange, Local: NewLocalBackends(),
			Fallback: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.0.2.53")} },
			Options:  func() []string { return []string{"edns0"} }},
	})
	now := time.Unix(1_700_000_000, 0)
	var later []func()
	h.now, h.later = &now, &later
	m.now = func() time.Time { return *h.now }
	m.after = func(_ time.Duration, f func()) { *h.later = append(*h.later, f) }
	m.spawn = func(f func()) { f() }
	return m
}

func (h *fwdHarness) apply(t *testing.T, ver string, envs ...*agentpb.EnvProxy) {
	t.Helper()
	if _, _, err := h.m.Apply(context.Background(), &agentpb.ApplyEnvProxies{Version: ver, Envs: envs}); err != nil {
		t.Fatalf("apply %s: %v", ver, err)
	}
}

func redisSvc(alias string, port int32, primary string, members ...string) *agentpb.ProxiedService {
	return &agentpb.ProxiedService{Alias: alias, Port: port, Redis: &agentpb.RedisRoute{
		Members: members, Primary: primary, Probe: &agentpb.RedisProbe{User: probeUser, Password: "s3cret-probe"},
	}}
}

const probeUser = "berth-probe"

func TestPlanForward(t *testing.T) {
	withExtra := svc("d2", 8080, "100.64.0.2:32001")
	withExtra.ExtraPorts = []*agentpb.ProxiedPort{{Port: 5001, Backends: []string{"100.64.0.2:32002"}}, {Port: 5002}}
	withExtra.ServiceId = "svc_d2"
	both := redisSvc("cache", 6379, "100.64.0.3:32010", "100.64.0.3:32010", "100.64.0.2:32011")
	both.Backends = []string{"100.64.0.9:1"} // HAProxy's list; the forwarder follows the master
	cases := []struct {
		name    string
		svcs    []*agentpb.ProxiedService
		want    []string // "alias port backends|redis members primary"
		wantErr string
	}{
		{name: "ordinary and extra ports", svcs: []*agentpb.ProxiedService{withExtra},
			want: []string{"d2 8080 [100.64.0.2:32001]", "d2 5001 [100.64.0.2:32002]"}},
		{name: "redis only", svcs: []*agentpb.ProxiedService{redisSvc("kv", 6379, "", "100.64.0.3:1", "100.64.0.2:2", "100.64.0.3:1")},
			want: []string{"kv 6379 redis [100.64.0.3:1 100.64.0.2:2] invalid AddrPort"}},
		{name: "redis replaces backends", svcs: []*agentpb.ProxiedService{both},
			want: []string{"cache 6379 redis [100.64.0.3:32010 100.64.0.2:32011] 100.64.0.3:32010"}},
		{name: "nothing to forward", svcs: []*agentpb.ProxiedService{svc("idle", 80), {Alias: "r", Port: 6379, Redis: &agentpb.RedisRoute{}}}},
		{name: "bad member", svcs: []*agentpb.ProxiedService{redisSvc("kv", 6379, "", "0.0.0.0:1")}, wantErr: "Redis member"},
		{name: "primary not a member", svcs: []*agentpb.ProxiedService{redisSvc("kv", 6379, "100.64.0.4:1", "100.64.0.3:1")}, wantErr: "not a member"},
		{name: "credential with newline", svcs: []*agentpb.ProxiedService{{Alias: "kv", Port: 6379, Redis: &agentpb.RedisRoute{
			Members: []string{"100.64.0.3:1"}, Probe: &agentpb.RedisProbe{User: "u", Password: "a\r\nFLUSHALL"}}}}, wantErr: "credentials"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := PlanForward(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", c.svcs...)}})
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var lines []string
			for _, s := range got {
				for _, p := range s.Ports {
					if p.Redis != nil {
						lines = append(lines, fmt.Sprintf("%s %d redis %v %v", s.Alias, p.Port, p.Redis.Members, p.Redis.Primary))
					} else {
						lines = append(lines, fmt.Sprintf("%s %d %v", s.Alias, p.Port, p.Backends))
					}
				}
			}
			if !slices.Equal(lines, c.want) {
				t.Fatalf("routes = %q\nwant     %q", lines, c.want)
			}
		})
	}
	// A Redis route never reaches HAProxy without backends.
	ps, err := Plan(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", redisSvc("kv", 6379, "", "100.64.0.3:1"))}})
	if err != nil || len(ps) != 0 {
		t.Fatalf("HAProxy plan of a Redis-only service = %+v %v", ps, err)
	}
}

func TestForwarderRoutesVIPsAndDNS(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a", "berth-env_b")
	h.m.Init(ctx)
	db := svc("db", 5432, "100.64.0.2:32001")
	db.ServiceId = "svc_db"
	d2 := svc("d2", 8080, "100.64.0.2:32003")
	d2.ExtraPorts = []*agentpb.ProxiedPort{{Port: 5001, Backends: []string{"100.64.0.2:32004"}}}
	kv := redisSvc("kv", 6379, "100.64.0.3:32010", "100.64.0.3:32010", "100.64.0.2:32011")
	h.apply(t, "1", env("env_a", db, d2, kv), env("env_b", svc("api", 3000, "100.64.0.4:32020")), env("env_gone", svc("x", 1, "100.64.0.4:1")))

	vipOf := func(key string) netip.Addr {
		a, ok := h.alloc.Lookup(key)
		if !ok {
			t.Fatalf("no VIP for %s", key)
		}
		return a
	}
	vdb, vd2, vkv, vapi := vipOf("env_a|db"), vipOf("env_a|d2"), vipOf("env_a|kv"), vipOf("env_b|api")
	if _, ok := h.alloc.Lookup("env_gone|x"); ok {
		t.Fatal("a VIP for an environment whose network is not on this node")
	}
	routes := h.routes.byKey()
	// Listeners bind a port of their own (VIPPortMin..VIPPortMax); the service port is DNAT'd
	// there from the route's bridge.
	want := map[string]string{
		"env_a|db|5432":  vdb.String() + " 5432 bth-00000000000 [100.64.0.2:32001]",
		"env_a|d2|8080":  vd2.String() + " 8080 bth-00000000000 [100.64.0.2:32003]",
		"env_a|d2|5001":  vd2.String() + " 5001 bth-00000000000 [100.64.0.2:32004]",
		"env_a|kv|6379":  vkv.String() + " 6379 bth-00000000000 []",
		"env_b|api|3000": vapi.String() + " 3000 bth-00000000001 [100.64.0.4:32020]",
	}
	if len(routes) != len(want) {
		t.Fatalf("routes = %v", routes)
	}
	for k, w := range want {
		r := routes[k]
		svcPort := k[strings.LastIndex(k, "|")+1:]
		if got := fmt.Sprintf("%s %s %s %v", r.Listen.Addr(), svcPort, r.Device, r.Backends); got != w {
			t.Fatalf("%s = %s, want %s", k, got, w)
		}
		if !vipPortInRange(r.Listen.Port()) {
			t.Fatalf("%s listens on %s, outside %d-%d", k, r.Listen, VIPPortMin, VIPPortMax)
		}
	}
	if routes["env_a|d2|8080"].Listen.Port() == routes["env_a|d2|5001"].Listen.Port() {
		t.Fatal("two ports of one VIP share a listener port")
	}
	if r := routes["env_a|kv|6379"].Redis; r == nil || r.User != probeUser || r.Password != "s3cret-probe" ||
		r.Primary != netip.MustParseAddrPort("100.64.0.3:32010") || len(r.Members) != 2 {
		t.Fatalf("redis spec = %+v", r)
	}
	// DNS: every name of a service on its own environment's gateway only.
	na, _ := h.dns.get("berth-env_a")
	if na.Names["db"] != vdb || na.Names["kv"] != vkv || na.Names[envHostname("env_a", "svc_db")] != vdb || na.Names["api"].IsValid() {
		t.Fatalf("env_a names = %v", na.Names)
	}
	if nb, _ := h.dns.get("berth-env_b"); nb.Names["api"] != vapi || nb.Names["db"].IsValid() || nb.Gateways[0] != netip.MustParseAddr("10.9.1.1") {
		t.Fatalf("env_b = %+v", nb)
	}
	// Each network's DNS listener is bound to its own bridge.
	for _, n := range h.fd.nets {
		if d, ok := h.dns.get(n.Name); ok && d.Device != n.Bridge {
			t.Fatalf("%s DNS bound to %q, want %q", n.Name, d.Device, n.Bridge)
		}
	}
	// Isolation: each listener from its bridge, the range dropped, DNS per gateway.
	rules := string(h.fe.stdin["iptables-restore"])
	lkv, lapi := routes["env_a|kv|6379"].Listen.Port(), routes["env_b|api|3000"].Listen.Port()
	for _, r := range []string{
		fmt.Sprintf("-A BERTH-ISO-IN -i bth-00000000000 -d %s/32 -p tcp --dport %d -m conntrack --ctorigdstport 6379 -j ACCEPT", vkv, lkv),
		fmt.Sprintf("-A BERTH-ISO-IN -i bth-00000000001 -d %s/32 -p tcp --dport %d -m conntrack --ctorigdstport 3000 -j ACCEPT", vapi, lapi),
		fmt.Sprintf("-A BERTH-VIP-DNAT -i bth-00000000000 -d %s/32 -p tcp --dport 6379 -j DNAT --to-destination %s:%d", vkv, vkv, lkv),
		fmt.Sprintf("-A BERTH-VIP-DNAT -i bth-00000000001 -d %s/32 -p tcp --dport 3000 -j DNAT --to-destination %s:%d", vapi, vapi, lapi),
		"-A BERTH-ISO-IN -d 198.18.0.0/15 -j DROP",
		"-A BERTH-ISO-IN -i bth-00000000001 -d 10.9.1.1/32 -p udp --dport 53 -j ACCEPT",
		"-A BERTH-ISO-IN -d 10.9.1.1/32 -p udp --dport 53 -j DROP",
	} {
		if !strings.Contains(rules, r) {
			t.Fatalf("missing %q in\n%s", r, rules)
		}
	}
	// No proxy container: nothing legacy on this node.
	if ps, _ := h.fd.ListProxies(ctx); len(ps) != 0 {
		t.Fatalf("proxies = %+v", ps)
	}

	// Probe credentials never reach the state file.
	b, err := os.ReadFile(h.state)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "s3cret-probe") || strings.Contains(string(b), probeUser) {
		t.Fatalf("credentials in the state file:\n%s", b)
	}
	if !strings.Contains(string(b), "100.64.0.3:32010") {
		t.Fatalf("Redis route missing from the state file:\n%s", b)
	}

	// New backends, one service gone: the VIPs stay, the gone service's address leaves the link
	// only after its route closed.
	h.apply(t, "2", env("env_a", svc("db", 5432, "100.64.0.5:32001"), kv), env("env_b", svc("api", 3000, "100.64.0.4:32020")))
	if a := vipOf("env_a|db"); a != vdb {
		t.Fatalf("db moved from %s to %s", vdb, a)
	}
	if r2 := h.routes.byKey(); len(r2) != 3 || r2["env_a|db|5432"].Backends[0] != netip.MustParseAddrPort("100.64.0.5:32001") {
		t.Fatalf("routes = %v", r2)
	} else if r2["env_a|db|5432"].Listen != routes["env_a|db|5432"].Listen || r2["env_a|kv|6379"].Listen != routes["env_a|kv|6379"].Listen {
		t.Fatalf("listeners moved: %v -> %v", routes, r2)
	}
	if h.link.has(vd2) || !h.link.has(vdb) || !slices.Contains(h.link.dels, vd2) {
		t.Fatalf("link = %v dels %v", h.link.addrs, h.link.dels)
	}
	// berth-vip is the forwarder's alone: an address outside the range (a previous
	// --vip-range) is removed too.
	foreign := netip.MustParseAddr("10.200.0.1")
	_ = h.link.Add(foreign)
	_ = h.m.Refresh(ctx)
	if h.link.has(foreign) {
		t.Fatal("kept an address outside the VIP range")
	}

	// A restarted agent brings the routes back from its state file, without credentials (the
	// recorded primary serves until the panel pushes them again), with the same addresses.
	h.routes.specs = nil
	m2 := h.build(DefaultReplaceGrace)
	m2.Init(ctx)
	r := h.routes.byKey()["env_a|kv|6379"]
	// The same listener port too, though the new process has no previous routes: it is a hash of
	// the route key.
	if r.Redis == nil || r.Redis.User != "" || r.Redis.Password != "" || r.Redis.Primary != netip.MustParseAddrPort("100.64.0.3:32010") || r.Listen != routes["env_a|kv|6379"].Listen {
		t.Fatalf("restored redis route = %+v", r)
	}
}

func envHostname(envID, svcID string) string {
	ps, _ := PlanForward(&agentpb.ApplyEnvProxies{Envs: []*agentpb.EnvProxy{env(envID, &agentpb.ProxiedService{Alias: "x", ServiceId: svcID, Port: 1, Backends: []string{"10.0.0.1:1"}})}})
	return ps[0].Names[len(ps[0].Names)-1]
}

// Legacy containers keep their environment's HAProxy envproxy; once the last one is gone the
// proxy runs out ReplaceGrace and is removed. Other environments never get one.
func TestForwarderLegacyEnvproxies(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a", "berth-env_b")
	h.cs.set(userContainer("env_a", "ins_old", false), userContainer("env_b", "ins_new", true))
	h.m.Init(ctx)
	kvOnly := redisSvc("kv", 6379, "", "100.64.0.3:1")
	h.apply(t, "1", env("env_a", svc("db", 5432, "100.64.0.2:32001"), kvOnly), env("env_b", svc("db", 5432, "100.64.0.2:32002")))
	if got := h.fd.takeOps(); got != "create berth-envproxy-env_a-db db,db.agent.berth.internal; reload berth-envproxy-env_a-db" {
		t.Fatalf("ops = %s (only the legacy env, without its Redis-only service)", got)
	}
	if got, _ := h.m.LegacyResolvers(ctx); len(got) != 1 || got[0].GetEnvId() != "env_a" || got[0].GetContainers() != 1 || !slices.Equal(got[0].GetInstanceIds(), []string{"ins_old"}) {
		t.Fatalf("legacy = %v", got)
	}
	// The proxy's allowlist and the forwarder's rules coexist.
	rules := string(h.fe.stdin["iptables-restore"])
	if !strings.Contains(rules, "--ctorigdst 100.64.0.2/32 --ctorigdstport 32001 -j RETURN") || !strings.Contains(rules, "-d 198.18.0.0/15 -j DROP") {
		t.Fatalf("rules:\n%s", rules)
	}

	// The legacy container goes: the proxy stays for the grace, then goes.
	h.cs.set(userContainer("env_b", "ins_new", true))
	if got, _ := h.m.LegacyResolvers(ctx); len(got) != 0 {
		t.Fatalf("legacy = %v", got)
	}
	_ = h.m.Refresh(ctx)
	if got := h.fd.takeOps(); got != "" || len(*h.later) != 1 {
		t.Fatalf("within the grace: ops %q, %d timers", got, len(*h.later))
	}
	_ = h.m.Refresh(ctx) // no second timer
	if len(*h.later) != 1 {
		t.Fatalf("%d timers", len(*h.later))
	}
	*h.now = h.now.Add(DefaultReplaceGrace)
	(*h.later)[0]()
	if got := h.fd.takeOps(); got != "remove berth-envproxy-env_a-db" {
		t.Fatalf("after the grace: %q", got)
	}
	if strings.Contains(string(h.fe.stdin["iptables-restore"]), "--ctorigdstport 32001 -j RETURN") {
		t.Fatal("the removed proxy is still allowlisted")
	}

	// A legacy container again (a node rolled back and forth): the proxy comes back.
	h.cs.set(userContainer("env_a", "ins_old2", false))
	_ = h.m.Refresh(ctx)
	if got := h.fd.takeOps(); !strings.HasPrefix(got, "create berth-envproxy-env_a-db db") {
		t.Fatalf("ops = %q", got)
	}

	// Without the container list every environment keeps its proxies (fail safe).
	h.cs.mu.Lock()
	h.cs.err = errors.New("docker down")
	h.cs.mu.Unlock()
	h.apply(t, "2", env("env_a", svc("db", 5432, "100.64.0.2:32001")), env("env_b", svc("db", 5432, "100.64.0.2:32002")))
	if got := h.fd.takeOps(); !strings.Contains(got, "create berth-envproxy-env_b-db db") {
		t.Fatalf("ops = %q", got)
	}
}

// Rollback: without Forward the manager behaves as before the forwarder: a proxy for every
// listed environment, no VIP rules, no legacy report.
func TestForwarderOffIsHAProxyOnly(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fe := &fakeExec{}
	cs := &fakeContainers{cs: []BerthContainer{userContainer("env_a", "ins_new", true)}}
	m := New(Config{Docker: fd, Isolator: &Isolator{Exec: fe}, HostAddrs: hosts, Log: quiet(), Containers: cs})
	m.Init(ctx)
	if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", svc("db", 5432, "100.64.0.2:1"), redisSvc("kv", 6379, "", "100.64.0.3:1"))}}); err != nil {
		t.Fatal(err)
	}
	if got := fd.takeOps(); got != "create berth-envproxy-env_a-db db,db.agent.berth.internal; reload berth-envproxy-env_a-db" {
		t.Fatalf("ops = %s", got)
	}
	if lr, _ := m.LegacyResolvers(ctx); m.Forwarder() || lr != nil || m.ContainerResolver(ctx, "berth-env_a") != nil {
		t.Fatal("forwarder parts active while off")
	}
	for line := range strings.SplitSeq(string(fe.stdin["iptables-restore"]), "\n") {
		if !strings.HasPrefix(line, "-A "+ChainSandboxFwd+" ") && strings.Contains(line, "198.18") {
			t.Fatalf("VIP rules while off: %s", line)
		}
	}
}

func TestLegacyResolvers(t *testing.T) {
	sys := userContainer("env_a", "", false)
	sys.Labels = map[string]string{docker.LabelManaged: "1", LabelSystem: "envproxy"}
	bk := userContainer("env_a", "", false)
	bk.Labels = map[string]string{docker.LabelManaged: "1", "berth.buildkit": "org_a", docker.LabelInstance: "x"}
	job := userContainer("env_a", "", false)
	job.Labels = map[string]string{docker.LabelManaged: "1", docker.LabelJob: "run_1"}
	stopped := userContainer("env_a", "ins_stopped", false)
	stopped.Running = false
	other := userContainer("env_a", "ins_x", false)
	other.Networks = []string{"bridge", "berth-test-mesh.x"}
	cached := userContainer("env_a", "ins_cached", true)
	cached.Labels[docker.LabelResolver] = "agent"
	cases := []struct {
		name string
		cs   []BerthContainer
		want string
	}{
		{name: "none", want: ""},
		{name: "agent resolver only", cs: []BerthContainer{userContainer("env_a", "i1", true)}, want: ""},
		{name: "resolver without search can cache Docker proxy IPs", cs: []BerthContainer{cached}, want: "env_a [ins_cached] [] 1"},
		{name: "system, buildkit, stopped and foreign networks never count", cs: []BerthContainer{sys, bk, stopped, other}, want: ""},
		{name: "instances and jobs", cs: []BerthContainer{userContainer("env_b", "i2", false), userContainer("env_b", "i1", false), job, userContainer("env_b", "i1", false)},
			want: "env_a [] [run_1] 1; env_b [i1 i2] [] 3"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var parts []string
			for _, e := range legacyResolvers(c.cs) {
				parts = append(parts, fmt.Sprintf("%s %v %v %d", e.GetEnvId(), e.GetInstanceIds(), e.GetJobIds(), e.GetContainers()))
			}
			if got := strings.Join(parts, "; "); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestLocalBackends(t *testing.T) {
	l := NewLocalBackends()
	mesh := netip.MustParseAddr("100.64.0.7")
	c := userContainer("env_a", "i1", true)
	c.Ports = []PortBinding{
		{HostIP: mesh, HostPort: 32001, ContainerPort: 8080},
		{HostIP: netip.IPv4Unspecified(), HostPort: 20001, ContainerPort: 5432}, // external port
	}
	stopped := userContainer("env_a", "i2", true)
	stopped.Running = false
	stopped.Ports = []PortBinding{{HostIP: mesh, HostPort: 32002, ContainerPort: 8080}}
	l.Set([]BerthContainer{c, stopped})
	cases := []struct{ in, want string }{
		{"100.64.0.7:32001", "172.30.0.5:8080"},
		{"100.64.0.7:32002", "100.64.0.7:32002"}, // stopped: as listed
		{"0.0.0.0:20001", "0.0.0.0:20001"},
		{"100.64.0.8:32001", "100.64.0.8:32001"}, // another node
	}
	for _, tc := range cases {
		if got := l.Rewrite(netip.MustParseAddrPort(tc.in)); got.String() != tc.want {
			t.Fatalf("%s -> %s, want %s", tc.in, got, tc.want)
		}
	}
	l.Invalidate()
	if got := l.Rewrite(netip.MustParseAddrPort("100.64.0.7:32001")); got.String() != "100.64.0.7:32001" {
		t.Fatalf("after invalidate: %s", got)
	}
	var nilL *LocalBackends
	if got := nilL.Rewrite(netip.MustParseAddrPort("1.2.3.4:5")); got.String() != "1.2.3.4:5" {
		t.Fatal("nil rewrite")
	}
}

func TestForwarderLocalRewriteFollowsContainers(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, -1, "berth-env_a")
	c := userContainer("env_a", "i1", true)
	c.Ports = []PortBinding{{HostIP: netip.MustParseAddr("100.64.0.7"), HostPort: 32001, ContainerPort: 8080}}
	h.cs.set(c)
	h.m.Init(ctx)
	local := h.m.cfg.Forward.Local
	backend := netip.MustParseAddrPort("100.64.0.7:32001")
	if got := local.Rewrite(backend); got.String() != "172.30.0.5:8080" {
		t.Fatalf("rewrite = %s", got)
	}
	// The container stops: the mapping is dropped at once and rebuilt from Docker.
	h.cs.set()
	h.m.ContainersChanged()
	if got := local.Rewrite(backend); got != backend {
		t.Fatalf("stale mapping right after the event: %s", got)
	}
	c.IPs["berth-env_a"] = netip.MustParseAddr("172.30.0.9")
	h.cs.set(c)
	h.m.ContainersChanged()
	deadline := time.Now().Add(5 * time.Second)
	for local.Rewrite(backend).String() != "172.30.0.9:8080" {
		if time.Now().After(deadline) {
			t.Fatalf("not rebuilt: %s", local.Rewrite(backend))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestContainerDNS(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, -1, "berth-env_a", "berth-env_b", "berth-buildkit-x")
	h.fd.nets[2].Gateways = nil // not an environment network
	h.dns.fail = map[string]bool{"berth-env_b": true}
	h.m.Init(ctx)
	cases := []struct {
		network string
		want    string
	}{
		{"berth-env_a", "[10.9.0.1 192.0.2.53]"},
		{"berth-env_b", "[]"},      // port 53 not available there: a legacy container
		{"berth-buildkit-x", "[]"}, // no gateway
		{"berth-missing", "[]"},    // no such network
		{"bridge", "[]"},           // not a Berth network
	}
	for _, c := range cases {
		got := "[]"
		if rc := h.m.ContainerResolver(ctx, c.network); rc != nil {
			got = fmt.Sprint(rc.Servers)
			if fmt.Sprint(rc.Options) != "[edns0 ndots:15]" || fmt.Sprint(rc.Search) != "[agent.berth.internal]" {
				t.Fatalf("%s: options %v", c.network, rc.Options)
			}
		}
		if got != c.want {
			t.Fatalf("%s: %s, want %s", c.network, got, c.want)
		}
	}
	// A network created after the last reconcile gets its listener before the container.
	h.fd.mu.Lock()
	h.fd.nets = append(h.fd.nets, NetInfo{Name: "berth-env_c", Bridge: "bth-cccccccccc", Gateways: []netip.Addr{netip.MustParseAddr("10.9.7.1")}})
	h.fd.mu.Unlock()
	if rc := h.m.ContainerResolver(ctx, "berth-env_c"); rc == nil || fmt.Sprint(rc.Servers) != "[10.9.7.1 192.0.2.53]" {
		t.Fatalf("new network: %+v", rc)
	}
	if n, ok := h.dns.get("berth-env_c"); !ok || n.Gateways[0] != netip.MustParseAddr("10.9.7.1") || n.Device != "bth-cccccccccc" {
		t.Fatalf("listener not opened (on its bridge): %+v", n)
	}
	// The isolation rules only claim gateways the DNS server listens on.
	_ = h.m.Refresh(ctx)
	rules := string(h.fe.stdin["iptables-restore"])
	if !strings.Contains(rules, "-d 10.9.0.1/32 -p udp --dport 53 -j DROP") || strings.Contains(rules, "-d 10.9.1.1/32 -p udp --dport 53") {
		t.Fatalf("rules:\n%s", rules)
	}
}

func TestDNSOptionsWithoutNdots(t *testing.T) {
	cases := []struct{ conf, want string }{
		{"nameserver 127.0.0.53\noptions edns0 trust-ad\n", "[]"},                       // Docker's own ndots:0 applies
		{"nameserver 127.0.0.11\noptions edns0 trust-ad ndots:0\n", "[edns0 trust-ad]"}, // a node that is a container
		{"options ndots:2\noptions rotate # comment\noptions rotate\n", "[rotate]"},
		{"options ndots:5\n", "[timeout:5]"},
		{"", "[]"},
	}
	for _, c := range cases {
		if got := fmt.Sprint(dnsOptionsWithoutNdots(c.conf)); got != c.want {
			t.Errorf("%q: %s, want %s", c.conf, got, c.want)
		}
	}
	if HostDNSOptions(filepath.Join(t.TempDir(), "missing")) != nil {
		t.Fatal("missing file")
	}
}

// Routes carry their bridge's interface index, so a bridge recreated under the same name (a new
// index) reopens the listeners bound to the old one.
func TestForwarderRoutesCarryTheBridgeIndex(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	idx := 7
	h.m.cfg.Forward.IfIndex = func(name string) int {
		if name == "bth-00000000000" {
			return idx
		}
		return 0
	}
	h.m.Init(ctx)
	h.apply(t, "1", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	if r := h.routes.byKey()["env_a|db|5432"]; r.DeviceIndex != 7 {
		t.Fatalf("device index %d, want 7", r.DeviceIndex)
	}
	idx = 9 // the network was removed and created again
	_ = h.m.Refresh(ctx)
	if r := h.routes.byKey()["env_a|db|5432"]; r.DeviceIndex != 9 {
		t.Fatalf("after the bridge was recreated: device index %d, want 9", r.DeviceIndex)
	}
}

// The near backends of a service and of its extra ports reach the forwarder's routes; an
// address that is not one of the backends names nothing and is dropped, a malformed one is
// refused.
func TestPlanForwardNearBackends(t *testing.T) {
	s := svc("api", 8080, "100.64.0.2:32001", "100.64.0.3:32001", "100.64.0.4:32001")
	s.NearBackends = []string{"100.64.0.4:32001", "100.64.0.2:32001", "100.64.0.9:1"}
	s.ExtraPorts = []*agentpb.ProxiedPort{{Port: 5001, Backends: []string{"100.64.0.2:32002", "100.64.0.3:32002"}, NearBackends: []string{"100.64.0.3:32002"}}}
	s.ServiceId = "svc_api"
	got, err := PlanForward(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", s)}})
	if err != nil || len(got) != 1 || len(got[0].Ports) != 2 {
		t.Fatalf("plan = %+v %v", got, err)
	}
	if n := fmt.Sprint(got[0].Ports[0].Near); n != "[100.64.0.2:32001 100.64.0.4:32001]" {
		t.Errorf("main port near = %s", n)
	}
	if n := fmt.Sprint(got[0].Ports[1].Near); n != "[100.64.0.3:32002]" {
		t.Errorf("extra port near = %s", n)
	}
	s.NearBackends = []string{"not an address"}
	if _, err := PlanForward(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", s)}}); err == nil {
		t.Error("a malformed near backend was accepted")
	}
	// HAProxy's plan ignores the preference: its backends are unchanged.
	s.NearBackends = []string{"100.64.0.2:32001"}
	ps, err := Plan(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", s)}})
	if err != nil || len(ps) != 1 || len(ps[0].Services[0].Backends) != 3 {
		t.Fatalf("HAProxy plan = %+v %v", ps, err)
	}
}

// A service with a routed copy on this node is answered in its search-domain form only, with a
// route to that copy; the bare name stays unanswered (the engine's), and no HAProxy proxy exists.
func TestForwarderAnswersLocalServiceInSearchDomainOnly(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	h.m.Init(ctx)
	e := env("env_a", svc("db", 5432, "100.64.0.2:32001"))
	e.LocalServices = []*agentpb.ProxiedService{svc("api", 8080, "100.64.0.1:32002")}
	h.apply(t, "1", e)
	vapi, ok := h.alloc.Lookup("env_a|api")
	if !ok {
		t.Fatal("no VIP for the local service")
	}
	if r := h.routes.byKey()["env_a|api|8080"]; len(r.Backends) != 1 || r.Backends[0].String() != "100.64.0.1:32002" {
		t.Fatalf("local route = %+v", r)
	}
	n, _ := h.dns.get("berth-env_a")
	if n.Names["api.agent.berth.internal"] != vapi || n.Names["api"].IsValid() || !n.Names["db"].IsValid() {
		t.Fatalf("names = %v", n.Names)
	}
	if got := h.fd.takeOps(); strings.Contains(got, "env_a-api") {
		t.Fatalf("a local service got a proxy container: %s", got)
	}
}
