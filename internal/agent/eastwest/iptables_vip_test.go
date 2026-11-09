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
