package eastwest

import (
	"bytes"
	"net/netip"
	"strings"
	"testing"
)

func TestRenderForwarderRules(t *testing.T) {
	vipA := netip.MustParseAddr("198.18.4.7")
	base := ruleInput()
	plain4, _ := Render(base, 4)
	plain6, _ := Render(base, 6)
	withVIP := func(mod func(*RuleInput)) RuleInput {
		in := ruleInput()
		in.VIPRange = netip.MustParsePrefix("198.18.0.0/15")
		in.VIPRoutes = []BridgePort{
			{Bridge: "bth-bbbbbbbbbbb", Addr: netip.MustParseAddr("198.18.9.1"), Port: 5432},
			{Bridge: "bth-aaaaaaaaaaa", Addr: vipA, Port: 6379},
			{Bridge: "bth-aaaaaaaaaaa", Addr: vipA, Port: 6379},                          // duplicate
			{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("10.1.2.3"), Port: 80}, // outside the range
		}
		in.DNSGateways = []BridgeAddr{{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.21.0.1")}}
		if mod != nil {
			mod(&in)
		}
		return in
	}
	cases := []struct {
		name    string
		in      RuleInput
		fam     int
		want    []string // in this order, consecutive
		absent  []string
		same    []byte // the whole document must equal this
		wantErr bool
	}{
		{name: "no forwarder: unchanged v4", in: func() RuleInput { in := ruleInput(); in.VIPRoutes = withVIP(nil).VIPRoutes; return in }(), fam: 4, same: plain4},
		{name: "no forwarder: unchanged v6", in: ruleInput(), fam: 6, same: plain6},
		{name: "routes, range drop, DNS per gateway", in: withVIP(nil), fam: 4, want: []string{
			"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 198.18.4.7/32 -p tcp --dport 6379 -j ACCEPT",
			"-A BERTH-ISO-IN -i bth-bbbbbbbbbbb -d 198.18.9.1/32 -p tcp --dport 5432 -j ACCEPT",
			"-A BERTH-ISO-IN -d 198.18.0.0/15 -j DROP",
			"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p udp --dport 53 -j ACCEPT",
			"-A BERTH-ISO-IN -d 172.21.0.1/32 -p udp --dport 53 -j DROP",
			"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 172.21.0.1/32 -p tcp --dport 53 -j ACCEPT",
			"-A BERTH-ISO-IN -d 172.21.0.1/32 -p tcp --dport 53 -j DROP",
			"-A BERTH-ISO-IN -d 100.64.0.0/10 -j DROP",
			"-A BERTH-ISO-IN -p udp --dport 53 -j RETURN",
			"-A BERTH-ISO-IN -p tcp -m multiport --dports 53,80,443 -j RETURN",
		}, absent: []string{"10.1.2.3"}},
		{name: "no routes still drops the range", in: withVIP(func(in *RuleInput) { in.VIPRoutes, in.DNSGateways = nil, nil }), fam: 4,
			want: []string{"-A BERTH-ISO-IN -d 198.18.0.0/15 -j DROP", "-A BERTH-ISO-IN -d 100.64.0.0/10 -j DROP"}},
		{name: "IPv6 has no VIP rules", in: withVIP(nil), fam: 6, same: plain6},
		{name: "bad bridge", in: withVIP(func(in *RuleInput) { in.VIPRoutes[0].Bridge = "bad bridge" }), fam: 4, wantErr: true},
		{name: "bad DNS bridge", in: withVIP(func(in *RuleInput) { in.DNSGateways[0].Bridge = "x;y" }), fam: 4, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc, err := Render(c.in, c.fam)
			if c.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.same != nil && !bytes.Equal(doc, c.same) {
				t.Fatalf("document changed:\n%s", doc)
			}
			lines := strings.Split(string(doc), "\n")
			at := -1
			for i, l := range lines {
				if len(c.want) > 0 && l == c.want[0] {
					at = i
					break
				}
			}
			if len(c.want) > 0 {
				if at < 0 || at+len(c.want) > len(lines) || strings.Join(lines[at:at+len(c.want)], "\n") != strings.Join(c.want, "\n") {
					t.Fatalf("want consecutive\n%s\nin\n%s", strings.Join(c.want, "\n"), doc)
				}
			}
			for _, a := range c.absent {
				if strings.Contains(string(doc), a) {
					t.Fatalf("%q in\n%s", a, doc)
				}
			}
		})
	}
}

// A Podman node's rules with the forwarder on: every environment gateway's port 53 is aardvark-dns's
// and open to its own bridge only (ACCEPT, so a host firewall with a DROP policy on INPUT, ufw or
// firewalld, still lets the container's queries through), and the agent's own DNS addresses sit
// in the virtual IP range, which no rule opens to a bridge: they drop with the rest of the range.
func TestRenderPodmanForwarderGolden(t *testing.T) {
	in := RuleInput{
		Bridges:   []string{"bth-aaaaaaaaaaa", "bth-bbbbbbbbbbb"},
		HostAddrs: []netip.Addr{netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("100.64.0.1")},
		VIPRange:  netip.MustParsePrefix("198.18.0.0/15"),
		VIPNAT:    true,
		VIPRoutes: []BridgePort{
			{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("198.18.0.7"), Port: 6379, Listen: 24001},
			{Bridge: "bth-bbbbbbbbbbb", Addr: netip.MustParseAddr("198.18.0.8"), Port: 5432},
		},
		DNSGateways: []BridgeAddr{
			{Bridge: "bth-bbbbbbbbbbb", Addr: netip.MustParseAddr("10.89.1.1")},
			{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("10.89.0.1")},
		},
		ConfigPort: 9100,
		ConfigGateways: []BridgeAddr{
			{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("10.89.0.1")},
			{Bridge: "bth-bbbbbbbbbbb", Addr: netip.MustParseAddr("10.89.1.1")},
		},
	}
	doc, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "rules-podman-forwarder-v4", doc)
	// The same input rendered for the Podman table split keeps the INPUT rules in filter.
	moved, err := moveChains(doc, "mangle", forwardChains...)
	if err != nil {
		t.Fatal(err)
	}
	filter, mangle, _ := strings.Cut(string(moved), "COMMIT\n*mangle\n")
	for _, want := range []string{
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 10.89.0.1/32 -p udp --dport 53 -j ACCEPT",
		"-A BERTH-ISO-IN -d 10.89.0.1/32 -p udp --dport 53 -j DROP",
		"-A BERTH-ISO-IN -i bth-bbbbbbbbbbb -d 10.89.1.1/32 -p tcp --dport 53 -j ACCEPT",
		"-A BERTH-ISO-IN -d 198.18.0.0/15 -j DROP",
	} {
		if !strings.Contains(filter, want+"\n") || strings.Contains(mangle, want) {
			t.Fatalf("%q is not a filter-table INPUT rule:\n%s", want, moved)
		}
	}
	// Only a gateway's own bridge is accepted to a gateway, never the other's.
	for _, bad := range []string{
		"-i bth-bbbbbbbbbbb -d 10.89.0.1/32 -p udp --dport 53 -j ACCEPT",
		"-i bth-aaaaaaaaaaa -d 10.89.1.1/32 -p udp --dport 53 -j ACCEPT",
	} {
		if strings.Contains(string(doc), bad) {
			t.Fatalf("%q in\n%s", bad, doc)
		}
	}
}
