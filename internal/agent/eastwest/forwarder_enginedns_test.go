package eastwest

import (
	"context"
	"fmt"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/vip"
)

// newEngineDNSHarness is newFwdHarness on an engine whose own DNS holds the gateways' port 53
// (Podman's aardvark-dns).
func newEngineDNSHarness(t *testing.T, nets ...string) *fwdHarness {
	t.Helper()
	h := newFwdHarness(t, -1, nets...)
	h.m.cfg.Forward.EngineDNS = true
	return h
}

func (h *fwdHarness) dnsVIP(t *testing.T, network string) netip.Addr {
	t.Helper()
	a, ok := h.alloc.Lookup(dnsVIPKey(network))
	if !ok || !testVIPRange.Contains(a) {
		t.Fatalf("%s: DNS address %v (allocated: %v)", network, a, ok)
	}
	return a
}

// With the engine's DNS on the gateways, every environment network gets a DNS address of its
// own on the virtual IP interface: the listener is there, bound to that interface, and
// the address stays while the network does.
func TestEngineDNSListensOnVirtualIPs(t *testing.T) {
	ctx := context.Background()
	h := newEngineDNSHarness(t, "berth-env_a", "berth-env_b", "berth-buildkit-x")
	h.fd.nets[2].Gateways = nil // not an environment network
	h.m.Init(ctx)
	h.apply(t, "1", env("env_a", svc("db", 5432, "100.64.0.2:32001")), env("env_b", svc("db", 5432, "100.64.0.3:32001")))

	a, b := h.dnsVIP(t, "berth-env_a"), h.dnsVIP(t, "berth-env_b")
	if a == b {
		t.Fatalf("both networks share the DNS address %s", a)
	}
	vipA, _ := h.alloc.Lookup("env_a|db")
	vipB, _ := h.alloc.Lookup("env_b|db")
	for _, c := range []struct {
		network string
		dns     netip.Addr
		db      netip.Addr
	}{
		{"berth-env_a", a, vipA},
		{"berth-env_b", b, vipB},
	} {
		n, ok := h.dns.get(c.network)
		if !ok || len(n.Gateways) != 1 || n.Gateways[0] != c.dns || n.Device != vip.DefaultLinkName {
			t.Fatalf("%s: served on %+v, want %s on %s", c.network, n, c.dns, vip.DefaultLinkName)
		}
		if n.Names["db"] != c.db || !c.db.IsValid() || c.db == c.dns {
			t.Fatalf("%s: db = %v (service address %v, DNS address %v)", c.network, n.Names["db"], c.db, c.dns)
		}
		if !h.link.has(c.dns) {
			t.Fatalf("%s: DNS address %s is not on the interface", c.network, c.dns)
		}
	}
	if _, ok := h.dns.get("berth-buildkit-x"); ok {
		t.Fatal("a network without a gateway is served")
	}
	if _, ok := h.alloc.Lookup(dnsVIPKey("berth-buildkit-x")); ok {
		t.Fatal("a network without a gateway got a DNS address")
	}

	// A reconcile keeps the addresses (they are no service's, but wanted all the same).
	if err := h.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if !h.link.has(a) || !h.link.has(b) || h.dnsVIP(t, "berth-env_a") != a {
		t.Fatalf("DNS addresses after a reconcile: %s on link %v, %s on link %v", a, h.link.has(a), b, h.link.has(b))
	}
	// An environment that is no longer listed keeps its DNS address: its containers still
	// resolve aliases and public names through it.
	h.apply(t, "2", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	if n, ok := h.dns.get("berth-env_b"); !ok || len(n.Names) != 0 || !h.link.has(b) || h.link.has(vipB) {
		t.Fatalf("unlisted env_b: served %+v, DNS address on link %v, service address on link %v", n, h.link.has(b), h.link.has(vipB))
	}
	// The network goes: so does its address.
	h.fd.mu.Lock()
	h.fd.nets = h.fd.nets[:1]
	h.fd.mu.Unlock()
	if err := h.m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.dns.get("berth-env_b"); ok || h.link.has(b) || !h.link.has(a) {
		t.Fatalf("after env_b's network went: served %v, its address on link %v, env_a's %v", ok, h.link.has(b), h.link.has(a))
	}
}

// A container names its network's DNS address, not the gateway, where the engine's DNS answers.
func TestEngineDNSContainerResolver(t *testing.T) {
	ctx := context.Background()
	h := newEngineDNSHarness(t, "berth-env_a", "berth-env_b", "berth-buildkit-x")
	h.fd.nets[2].Gateways = nil
	h.dns.fail = map[string]bool{"berth-env_b": true}
	h.m.Init(ctx)
	a := h.dnsVIP(t, "berth-env_a")
	cases := []struct {
		network string
		want    string
	}{
		{"berth-env_a", fmt.Sprintf("[%s 192.0.2.53]", a)},
		{"berth-env_b", "[]"},      // the DNS server cannot listen there: a legacy container
		{"berth-buildkit-x", "[]"}, // no gateway
		{"berth-missing", "[]"},    // no such network
		{"bridge", "[]"},           // not a Berth network
	}
	for _, c := range cases {
		got := "[]"
		if rc := h.m.ContainerResolver(ctx, c.network); rc != nil {
			got = fmt.Sprint(rc.Servers)
			if fmt.Sprint(rc.Options) != "[edns0 ndots:15]" || fmt.Sprint(rc.Search) != "[agent.berth.internal]" {
				t.Fatalf("%s: options %v search %v", c.network, rc.Options, rc.Search)
			}
		}
		if got != c.want {
			t.Fatalf("%s: %s, want %s", c.network, got, c.want)
		}
	}
	if _, ok := h.alloc.Lookup(dnsVIPKey("berth-missing")); ok {
		t.Fatal("a missing network got a DNS address")
	}

	// A network created after the last reconcile gets its address and listener before the
	// container; the reconcile this asks for runs later (in the background in production).
	h.m.spawn = func(func()) {}
	h.fd.mu.Lock()
	h.fd.nets = append(h.fd.nets, NetInfo{Name: "berth-env_c", Bridge: "bth-cccccccccc", Gateways: []netip.Addr{netip.MustParseAddr("10.9.7.1")}})
	h.fd.mu.Unlock()
	rc := h.m.ContainerResolver(ctx, "berth-env_c")
	c := h.dnsVIP(t, "berth-env_c")
	if rc == nil || fmt.Sprint(rc.Servers) != fmt.Sprintf("[%s 192.0.2.53]", c) || c == a {
		t.Fatalf("new network: %+v (DNS address %s, env_a's %s)", rc, c, a)
	}
	if n, ok := h.dns.get("berth-env_c"); !ok || n.Gateways[0] != c || n.Device != vip.DefaultLinkName || !h.link.has(c) {
		t.Fatalf("listener not opened on the new address: %+v (on link: %v)", n, h.link.has(c))
	}

	// A failing listing keeps a served network's address; an address that cannot be added to
	// the interface gives a legacy container, not a resolver nobody answers.
	h.fd.mu.Lock()
	h.fd.netErrs = 1000
	h.fd.mu.Unlock()
	if rc := h.m.ContainerResolver(ctx, "berth-env_a"); rc == nil || rc.Servers[0] != a {
		t.Fatalf("resolver while listing fails: %+v", rc)
	}
	h.fd.mu.Lock()
	h.fd.netErrs = 0
	h.fd.nets = append(h.fd.nets, NetInfo{Name: "berth-env_d", Bridge: "bth-dddddddddd", Gateways: []netip.Addr{netip.MustParseAddr("10.9.8.1")}})
	h.fd.mu.Unlock()
	h.m.cfg.Forward.Link = &fakeFlakyLink{fakeLink: h.link, failing: true}
	if rc := h.m.ContainerResolver(ctx, "berth-env_d"); rc != nil {
		t.Fatalf("resolver without its address on the interface: %+v", rc)
	}
}

// The rules on an engine with its own DNS: a gateway's port 53 (the engine's DNS) is open to
// its own bridge only, as on Docker, and no rule opens a DNS address to a bridge, so the drop
// of the virtual IP range keeps every container away from every network's DNS address.
func TestEngineDNSRules(t *testing.T) {
	ctx := context.Background()
	h := newEngineDNSHarness(t, "berth-env_a", "berth-env_b")
	h.dns.fail = map[string]bool{"berth-env_b": true}
	h.m.Init(ctx)
	_ = h.m.Refresh(ctx) // env_b's listener fails
	rules := string(h.fe.stdin["iptables-restore"])
	for _, want := range []string{
		"-A BERTH-ISO-IN -i bth-00000000000 -d 10.9.0.1/32 -p udp --dport 53 -j ACCEPT",
		"-A BERTH-ISO-IN -d 10.9.0.1/32 -p tcp --dport 53 -j DROP",
		// The engine's DNS answers on a gateway whether or not the agent's DNS could listen.
		"-A BERTH-ISO-IN -i bth-00000000001 -d 10.9.1.1/32 -p udp --dport 53 -j ACCEPT",
		"-A BERTH-ISO-IN -d 10.9.1.1/32 -p udp --dport 53 -j DROP",
		"-A BERTH-ISO-IN -d " + testVIPRange.String() + " -j DROP",
	} {
		if !strings.Contains(rules, want+"\n") {
			t.Fatalf("missing rule %q:\n%s", want, rules)
		}
	}
	for _, network := range []string{"berth-env_a", "berth-env_b"} {
		if a := h.dnsVIP(t, network); strings.Contains(rules, a.String()+"/32") {
			t.Fatalf("a rule names %s's DNS address %s:\n%s", network, a, rules)
		}
	}
}

// Docker keeps the gateways: nothing is allocated for DNS, and the listeners stay on the
// bridges.
func TestGatewayDNSAllocatesNothing(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, -1, "berth-env_a")
	h.m.Init(ctx)
	h.apply(t, "1", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	if rc := h.m.ContainerResolver(ctx, "berth-env_a"); rc == nil || fmt.Sprint(rc.Servers) != "[10.9.0.1 192.0.2.53]" {
		t.Fatalf("resolver: %+v", rc)
	}
	if a, ok := h.alloc.Lookup(dnsVIPKey("berth-env_a")); ok {
		t.Fatalf("a DNS address was allocated on Docker: %s", a)
	}
	if n, _ := h.dns.get("berth-env_a"); fmt.Sprint(n.Gateways) != "[10.9.0.1]" || n.Device != "bth-00000000000" {
		t.Fatalf("served on %+v", n)
	}
	vipDB, _ := h.alloc.Lookup("env_a|db")
	if addrs, _ := h.link.Addrs(); len(addrs) != 1 || addrs[0] != vipDB {
		t.Fatalf("addresses on the interface: %v, want only %s", addrs, vipDB)
	}
}

func TestDNSVIPKeyIsNoServiceKey(t *testing.T) {
	// A service's key is "<env>|<alias>" with a validated, non-empty environment id.
	if k := dnsVIPKey("berth-env_a"); !strings.HasPrefix(k, "|") || envIDRE.MatchString(strings.SplitN(k, "|", 2)[0]) {
		t.Fatalf("key %q could be a service's", k)
	}
}

// An agent restart keeps each network's DNS address: the allocator's state file holds it, so the
// containers already created with it (and aardvark-dns, which forwards to it) keep resolving,
// and the dataplane's listener (it outlives the agent) is applied to the same address again.
func TestEngineDNSAddressSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	h := newEngineDNSHarness(t, "berth-env_a", "berth-env_b")
	file := filepath.Join(t.TempDir(), "vips.json")
	var err error
	if h.alloc, err = vip.NewAllocator(testVIPRange, file); err != nil {
		t.Fatal(err)
	}
	h.m = h.build(-1)
	h.m.cfg.Forward.EngineDNS = true
	h.m.Init(ctx)
	a, b := h.dnsVIP(t, "berth-env_a"), h.dnsVIP(t, "berth-env_b")

	// A new process: the allocator is read back from disk, the interface and the dataplane's
	// listeners are as the old agent left them.
	if h.alloc, err = vip.NewAllocator(testVIPRange, file); err != nil {
		t.Fatal(err)
	}
	h.m = h.build(-1)
	h.m.cfg.Forward.EngineDNS = true
	h.m.Init(ctx)
	if a2, b2 := h.dnsVIP(t, "berth-env_a"), h.dnsVIP(t, "berth-env_b"); a2 != a || b2 != b {
		t.Fatalf("DNS addresses after a restart: %s %s, were %s %s", a2, b2, a, b)
	}
	if n, ok := h.dns.get("berth-env_a"); !ok || len(n.Gateways) != 1 || n.Gateways[0] != a || n.Device != vip.DefaultLinkName {
		t.Fatalf("env_a served on %+v after the restart", n)
	}
	// A container created after the restart names the same address.
	if rc := h.m.ContainerResolver(ctx, "berth-env_a"); rc == nil || rc.Servers[0] != a {
		t.Fatalf("resolver after the restart: %+v", rc)
	}
}
