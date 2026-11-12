package eastwest

import (
	"context"
	"net/netip"
	"strings"
	"testing"
)

// Off the mesh, nodes publish container ports on LAN addresses that only the host-address drop
// covered for the node itself: a container could reach every other node's published ports.
func TestRenderDropsLANBackendRange(t *testing.T) {
	in := RuleInput{
		BackendRanges: []netip.Prefix{netip.MustParsePrefix("192.168.10.0/24")},
		Proxies: []ProxyRule{{Bridge: "bth-bbbbbbbbbbb", IP: netip.MustParseAddr("172.20.0.9"), Backends: []netip.AddrPort{
			netip.MustParseAddrPort("192.168.10.12:32001"),
		}}},
	}
	doc, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(doc), "\n")
	idx := func(sub string) int {
		for i, l := range lines {
			if strings.Contains(l, sub) {
				return i
			}
		}
		t.Fatalf("no rule containing %q in\n%s", sub, doc)
		return -1
	}
	allow := idx("--ctorigdst 192.168.10.12/32 --ctorigdstport 32001 -j RETURN")
	dns := idx("-A BERTH-ISO-FWD -p udp -m conntrack --ctorigdstport 53 -j RETURN")
	drop := idx("-A BERTH-ISO-FWD -m conntrack --ctorigdst 192.168.10.0/24 -j DROP")
	if !(allow < drop && dns < drop) {
		t.Fatalf("the LAN drop must follow the proxy allowlist and DNS:\n%s", doc)
	}
	v6, _ := Render(in, 6)
	if strings.Contains(string(v6), "192.168.10.0") {
		t.Fatal("IPv4 range in the IPv6 rules")
	}
}

func TestManagerPartialIsolation(t *testing.T) {
	ctx := context.Background()
	fe := &fakeExec{}
	m := New(Config{Docker: newFakeDocker("berth-env_a"), Isolator: &Isolator{Exec: fe}, Log: quiet(), HostAddrs: hosts,
		Partial: "backend range unknown"})
	m.Init(ctx)
	if ok, why := m.Isolation(); ok || why != "partial: backend range unknown" {
		t.Fatalf("isolation = %v %q", ok, why)
	}
	if len(fe.stdin["iptables-restore"]) == 0 {
		t.Fatal("rules not applied in partial mode")
	}

	lan := New(Config{Docker: newFakeDocker("berth-env_a"), Isolator: &Isolator{Exec: &fakeExec{}}, Log: quiet(), HostAddrs: hosts,
		BackendRanges: []netip.Prefix{netip.MustParsePrefix("10.20.0.0/24")}})
	lan.Init(ctx)
	if ok, _ := lan.Isolation(); !ok {
		t.Fatal("isolation not reported with a backend range")
	}
	if err := lan.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
}

// LAN mode rule order, both families. The DNS exception matches the conntrack original
// destination port: with --dport (the port after Docker's DNAT) a container could reach
// another container's published port whose container port is 53 on a host or LAN address.
func TestRenderLANGolden(t *testing.T) {
	in := RuleInput{
		HostAddrs: []netip.Addr{netip.MustParseAddr("192.168.1.10"), netip.MustParseAddr("fd00:1::10")},
		BackendRanges: []netip.Prefix{
			netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("fd00:1::/64"),
		},
		Proxies: []ProxyRule{{Bridge: "bth-bbbbbbbbbbb", IP: netip.MustParseAddr("172.20.0.9"), Backends: []netip.AddrPort{
			netip.MustParseAddrPort("192.168.1.12:32001"),
		}}},
	}
	for _, fam := range []int{4, 6} {
		doc, err := Render(in, fam)
		if err != nil {
			t.Fatal(err)
		}
		golden(t, map[int]string{4: "rules-lan-v4", 6: "rules-lan-v6"}[fam], doc)
		for l := range strings.SplitSeq(string(doc), "\n") {
			if strings.HasPrefix(l, "-A BERTH-ISO-FWD") && strings.Contains(l, "--dport") {
				t.Errorf("forward rule matches the post-DNAT port: %s", l)
			}
		}
	}
}
