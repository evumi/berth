package eastwest

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestRenderSandboxEgressRulesV4AndV6(t *testing.T) {
	in := RuleInput{
		Bridges:       []string{"br-0123456789ab", "bsx-egress"}, // bsx-* in Bridges must not enter BERTH-ISO-*
		HostAddrs:     []netip.Addr{netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("2001:db8::10")},
		BackendRanges: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("2001:db8:2::/48")},
		VIPRange:      netip.MustParsePrefix("198.19.0.0/16"),
		VIPRoutes:     []BridgePort{{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("198.19.0.5"), Port: 5432}},
		ConfigPort:    7300,
		KVPort:        7301,
		KVReadPort:    7302,
		OtelGRPCPort:  7303,
		ConfigGateways: []BridgeAddr{
			{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.20.0.1")},
		},
		DNSGateways: []BridgeAddr{
			{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.20.0.1")},
		},
		GatewayPorts: []BridgePort{
			{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("172.20.0.1"), Port: core.S3GatewayPort},
		},
	}

	v4b, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	v4 := string(v4b)
	lines4 := strings.Split(v4, "\n")
	idx4 := func(sub string) int {
		for i, l := range lines4 {
			if strings.Contains(l, sub) {
				return i
			}
		}
		t.Fatalf("missing %q in v4:\n%s", sub, v4)
		return -1
	}

	// bsx-* must never jump to tenant BERTH-ISO-* chains.
	if strings.Contains(v4, "-i bsx-egress -j BERTH-ISO-") {
		t.Fatalf("sandbox bridge entered tenant chain:\n%s", v4)
	}

	// Inbound drop into bsx-+ precedes jumps out of bsx-+.
	inDrop := idx4("-A BERTH-ISOLATION -o bsx-+ ! -i bsx-+ -m conntrack --ctstate NEW -m conntrack ! --ctstate DNAT -j DROP")
	fwdJump := idx4("-A BERTH-ISOLATION -i bsx-+ -j BERTH-SBX-FWD")
	inJump := idx4("-A BERTH-ISOLATION-INPUT -i bsx-+ -j BERTH-SBX-IN")
	if inDrop >= fwdJump || inJump < 0 {
		t.Fatalf("unexpected jump ordering in v4:\n%s", v4)
	}

	// Forward chain ordering & required IPv4 drops: all non-public/mesh/backend/VIP/host drops
	// MUST precede port-53 RETURN rules (H1).
	rel := idx4("-A BERTH-SBX-FWD -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN")
	icc := idx4("-A BERTH-SBX-FWD -o bsx-+ -j DROP")
	bth := idx4("-A BERTH-SBX-FWD -o bth-+ -j DROP")
	dnsUDP := idx4("-A BERTH-SBX-FWD -p udp -m conntrack --ctorigdstport 53 -j RETURN")
	dnsTCP := idx4("-A BERTH-SBX-FWD -p tcp -m conntrack --ctorigdstport 53 -j RETURN")
	ret := idx4("-A BERTH-SBX-FWD -j RETURN")
	if !(rel < icc && icc < bth && bth < dnsUDP && dnsUDP < dnsTCP && dnsTCP < ret) {
		t.Fatalf("unexpected BERTH-SBX-FWD prefix order:\n%s", v4)
	}

	requiredV4Drops := []string{
		"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10",
		"169.254.0.0/16", "168.63.129.16/32", "127.0.0.0/8", "0.0.0.0/8",
		"192.0.0.0/24", "198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4",
		"198.51.100.0/24", // BackendRanges
		"198.19.0.0/16",   // custom VIPRange
		"203.0.113.10/32", // HostAddrs
	}
	for _, cidr := range requiredV4Drops {
		pos := idx4("-A BERTH-SBX-FWD -m conntrack --ctorigdst " + cidr + " -j DROP")
		if !(bth < pos && pos < dnsUDP) {
			t.Fatalf("drop %s out of order (%d vs bth=%d, dnsUDP=%d):\n%s", cidr, pos, bth, dnsUDP, v4)
		}
	}

	// BERTH-SBX-IN must never ACCEPT/RETURN 80, 443, configsrv, KV, OTel, S3 or VIPs,
	// and must explicitly DROP VIPRange and tenant gateways BEFORE port-53 RETURN (H1).
	for _, line := range lines4 {
		if !strings.HasPrefix(line, "-A BERTH-SBX-IN ") {
			continue
		}
		if strings.HasSuffix(line, "-j DROP") {
			continue
		}
		for _, forbidden := range []string{"80", "443", "7300", "7301", "7302", "7303", "7305", "5432", "198.19."} {
			if strings.Contains(line, forbidden) {
				t.Fatalf("BERTH-SBX-IN unexpectedly allows %q: %s", forbidden, line)
			}
		}
	}
	vipDropIn := idx4("-A BERTH-SBX-IN -d 198.19.0.0/16 -j DROP")
	gwDropIn := idx4("-A BERTH-SBX-IN -d 172.20.0.1/32 -j DROP")
	sbxInDNSUDP := idx4("-A BERTH-SBX-IN -p udp --dport 53 -j RETURN")
	sbxInDNSTCP := idx4("-A BERTH-SBX-IN -p tcp --dport 53 -j RETURN")
	sbxInDrop := idx4("-A BERTH-SBX-IN -j DROP")
	if !(vipDropIn < sbxInDNSUDP && gwDropIn < sbxInDNSUDP && sbxInDNSUDP < sbxInDNSTCP && sbxInDNSTCP < sbxInDrop) {
		t.Fatalf("BERTH-SBX-IN ordering wrong (vip=%d gw=%d udp53=%d tcp53=%d drop=%d):\n%s",
			vipDropIn, gwDropIn, sbxInDNSUDP, sbxInDNSTCP, sbxInDrop, v4)
	}

	// IPv6 rules including H2 transition/reserved prefixes.
	v6b, err := Render(in, 6)
	if err != nil {
		t.Fatal(err)
	}
	v6 := string(v6b)
	for _, cidr := range []string{
		"::1/128", "::/96", "::ffff:0.0.0.0/96", "64:ff9b::/96", "64:ff9b:1::/48",
		"2002::/16", "100::/64", "fc00::/7", "fe80::/10", "fec0::/10",
		"fd7a:115c:a1e0::/48", "fd00:ec2::254/128", "ff00::/8",
		"2001:db8:2::/48", "2001:db8::10/128",
	} {
		want := "-A BERTH-SBX-FWD -m conntrack --ctorigdst " + cidr + " -j DROP"
		if !strings.Contains(v6, want+"\n") {
			t.Fatalf("missing v6 rule %q in:\n%s", want, v6)
		}
		if strings.Index(v6, want) >= strings.Index(v6, "-A BERTH-SBX-FWD -p udp -m conntrack --ctorigdstport 53 -j RETURN") {
			t.Fatalf("v6 drop %s must precede port-53 RETURN:\n%s", cidr, v6)
		}
	}
	if !strings.Contains(v6, "-A BERTH-SBX-IN -p ipv6-icmp -j RETURN\n") {
		t.Fatalf("missing IPv6 neighbor discovery in BERTH-SBX-IN:\n%s", v6)
	}
	if strings.Contains(v6, "10.0.0.0/8") || strings.Contains(v4, "fc00::/7") {
		t.Fatal("cross-family CIDR rendered")
	}
}

func TestRenderSandboxAllowlistProxyAndBlockedFwdIPs(t *testing.T) {
	in := RuleInput{
		SandboxProxyPort: 41234,
		SandboxGateway:   netip.MustParseAddr("172.30.0.1"),
		SandboxProxies: []BridgePort{
			{Bridge: "bsx-a1b2c3d4", Addr: netip.MustParseAddr("10.89.1.1"), Port: 41235},
		},
		SandboxBlockedFwdIPs: []netip.Addr{
			netip.MustParseAddr("172.30.0.9"),
			netip.MustParseAddr("172.30.0.4"),
			netip.MustParseAddr("172.30.0.4"), // duplicate
			netip.MustParseAddr("fd00:30::9"), // IPv6
		},
	}
	v4b, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	v4 := string(v4b)
	wantProxy := "-A BERTH-SBX-IN -i bsx-egress -d 172.30.0.1/32 -p tcp --dport 41234 -j ACCEPT"
	wantPodmanProxy := "-A BERTH-SBX-IN -i bsx-a1b2c3d4 -d 10.89.1.1/32 -p tcp --dport 41235 -j ACCEPT"
	if !strings.Contains(v4, wantProxy+"\n") || !strings.Contains(v4, wantPodmanProxy+"\n") {
		t.Fatalf("missing allowlist proxy rules in:\n%s", v4)
	}
	wantBlkIn4 := "-A BERTH-SBX-IN -i bsx-+ -s 172.30.0.4/32 -j DROP"
	wantBlkIn9 := "-A BERTH-SBX-IN -i bsx-+ -s 172.30.0.9/32 -j DROP"
	if !strings.Contains(v4, wantBlkIn4+"\n") || !strings.Contains(v4, wantBlkIn9+"\n") {
		t.Fatalf("missing allowlist blocked IPs in BERTH-SBX-IN:\n%s", v4)
	}
	// Proxy ACCEPT must precede allowlist DROP in BERTH-SBX-IN, and allowlist DROP must precede DNS port 53!
	if !(strings.Index(v4, wantProxy) < strings.Index(v4, wantBlkIn4) &&
		strings.Index(v4, wantBlkIn9) < strings.Index(v4, "-A BERTH-SBX-IN -p udp --dport 53 -j RETURN")) {
		t.Fatalf("BERTH-SBX-IN allowlist proxy/block/DNS order wrong:\n%s", v4)
	}

	wantBlk4 := "-A BERTH-SBX-FWD -i bsx-+ -s 172.30.0.4/32 -j DROP"
	wantBlk9 := "-A BERTH-SBX-FWD -i bsx-+ -s 172.30.0.9/32 -j DROP"
	if strings.Count(v4, wantBlk4) != 1 || strings.Count(v4, wantBlk9) != 1 {
		t.Fatalf("expected deduplicated blocked fwd IPs in:\n%s", v4)
	}
	if strings.Index(v4, wantBlk4) > strings.Index(v4, wantBlk9) ||
		strings.Index(v4, wantBlk9) > strings.Index(v4, "-A BERTH-SBX-FWD -p udp -m conntrack --ctorigdstport 53") {
		t.Fatalf("blocked fwd IPs must be sorted and precede DNS/RETURN:\n%s", v4)
	}

	// IPv6 must not get IPv4 proxy rule, but gets IPv6 blocked fwd IP in BOTH BERTH-SBX-FWD and BERTH-SBX-IN!
	v6b, err := Render(in, 6)
	if err != nil {
		t.Fatal(err)
	}
	v6 := string(v6b)
	if strings.Contains(v6, "41234") || strings.Contains(v6, "41235") {
		t.Fatalf("IPv4 proxy leaked into IPv6 rules:\n%s", v6)
	}
	wantBlk6Fwd := "-A BERTH-SBX-FWD -i bsx-+ -s fd00:30::9/128 -j DROP"
	wantBlk6In := "-A BERTH-SBX-IN -i bsx-+ -s fd00:30::9/128 -j DROP"
	if !strings.Contains(v6, wantBlk6Fwd+"\n") || !strings.Contains(v6, wantBlk6In+"\n") {
		t.Fatalf("missing IPv6 blocked fwd/in IP:\n%s", v6)
	}
	if strings.Index(v6, wantBlk6In) >= strings.Index(v6, "-A BERTH-SBX-IN -p udp --dport 53 -j RETURN") {
		t.Fatalf("IPv6 blocked IP must precede DNS in BERTH-SBX-IN:\n%s", v6)
	}

	// Podman mangle table split keeps BERTH-SBX-FWD in mangle and BERTH-SBX-IN in filter.
	moved, err := moveChains(v4b, "mangle", forwardChains...)
	if err != nil {
		t.Fatal(err)
	}
	filter, mangle, ok := strings.Cut(string(moved), "COMMIT\n*mangle\n")
	if !ok {
		t.Fatalf("expected filter+mangle split:\n%s", moved)
	}
	if !strings.Contains(mangle, wantBlk4+"\n") || strings.Contains(filter, wantBlk4) {
		t.Fatalf("BERTH-SBX-FWD not moved to mangle:\n%s", moved)
	}
	if !strings.Contains(filter, wantProxy+"\n") || !strings.Contains(filter, wantPodmanProxy+"\n") || strings.Contains(mangle, wantProxy) {
		t.Fatalf("BERTH-SBX-IN not kept in filter:\n%s", moved)
	}
}

func TestRenderSandboxExternalInputNoBypass(t *testing.T) {
	// C1: BERTH-EXTERNAL-INPUT runs at INPUT 1 before BERTH-ISOLATION-INPUT;
	// sandbox traffic on bsx-+ MUST RETURN before any host external DB/TCP ACCEPT.
	cases := []struct {
		name string
		rule ExternalRule
		fam  int
	}{
		{
			name: "v4 open host DB port",
			rule: ExternalRule{Host: true, Protocol: "tcp", HostPort: 25432},
			fam:  4,
		},
		{
			name: "v4 allowlisted host TCP port",
			rule: ExternalRule{Host: true, Protocol: "tcp", HostPort: 26379, Allow: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}},
			fam:  4,
		},
		{
			name: "v6 open host DB port",
			rule: ExternalRule{Host: true, Protocol: "tcp", HostPort: 25432},
			fam:  6,
		},
		{
			name: "v4 host UDP port",
			rule: ExternalRule{Host: true, Protocol: "udp", HostPort: 29132},
			fam:  4,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			docBytes, err := Render(RuleInput{External: []ExternalRule{tc.rule}}, tc.fam)
			if err != nil {
				t.Fatal(err)
			}
			doc := string(docBytes)
			proto := tc.rule.proto()
			wantRet := fmt.Sprintf("-A BERTH-EXTERNAL-INPUT -i bsx-+ -p %s --dport %d -j RETURN", proto, tc.rule.HostPort)
			retIdx := strings.Index(doc, wantRet)
			if retIdx < 0 {
				t.Fatalf("missing bsx-+ RETURN %q in BERTH-EXTERNAL-INPUT:\n%s", wantRet, doc)
			}
			for _, line := range strings.Split(doc, "\n") {
				if strings.HasPrefix(line, "-A BERTH-EXTERNAL-INPUT ") && strings.HasSuffix(line, "-j ACCEPT") {
					if idx := strings.Index(doc, line); idx < retIdx {
						t.Fatalf("ACCEPT rule appeared before bsx-+ RETURN (%d < %d):\n%s", idx, retIdx, doc)
					}
				}
			}
		})
	}
}

func TestRenderSandboxCustomMeshAndDNSGateways(t *testing.T) {
	// H1 + H2: custom MeshRanges (v4 & v6) and DNSGateways dropped before port-53 in both chains.
	in := RuleInput{
		MeshRanges: []netip.Prefix{
			netip.MustParsePrefix("100.120.0.0/16"),
			netip.MustParsePrefix("fd12:3456:789a::/48"),
		},
		DNSGateways: []BridgeAddr{
			{Bridge: "bth-11111111111", Addr: netip.MustParseAddr("198.19.0.1")},
		},
		VIPRange: netip.MustParsePrefix("198.19.0.0/16"),
	}
	v4b, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	v4 := string(v4b)
	if strings.Index(v4, "-A BERTH-SBX-FWD -m conntrack --ctorigdst 100.120.0.0/16 -j DROP") >=
		strings.Index(v4, "-A BERTH-SBX-FWD -p udp -m conntrack --ctorigdstport 53 -j RETURN") {
		t.Fatalf("custom v4 mesh range not dropped before DNS in BERTH-SBX-FWD:\n%s", v4)
	}
	for _, want := range []string{
		"-A BERTH-SBX-IN -d 198.19.0.0/16 -j DROP",
		"-A BERTH-SBX-IN -d 198.19.0.1/32 -j DROP",
		"-A BERTH-SBX-IN -d 100.120.0.0/16 -j DROP",
	} {
		idx := strings.Index(v4, want)
		dnsIdx := strings.Index(v4, "-A BERTH-SBX-IN -p udp --dport 53 -j RETURN")
		if idx < 0 || idx >= dnsIdx {
			t.Fatalf("missing or misplaced %q before DNS in BERTH-SBX-IN:\n%s", want, v4)
		}
	}
	v6b, err := Render(in, 6)
	if err != nil {
		t.Fatal(err)
	}
	v6 := string(v6b)
	if strings.Index(v6, "-A BERTH-SBX-FWD -m conntrack --ctorigdst fd12:3456:789a::/48 -j DROP") >=
		strings.Index(v6, "-A BERTH-SBX-FWD -p udp -m conntrack --ctorigdstport 53 -j RETURN") {
		t.Fatalf("custom v6 mesh range not dropped before DNS in BERTH-SBX-FWD:\n%s", v6)
	}
}

func TestManagerSandboxIsolationAndProxyUpdates(t *testing.T) {
	ctx := context.Background()

	// Without isolator (non-root), sandbox isolation is false.
	noRoot := New(Config{Docker: newFakeDocker("berth-env_a"), Log: quiet(), HostAddrs: hosts})
	noRoot.Init(ctx)
	if noRoot.SandboxIsolation() {
		t.Fatal("SandboxIsolation must be false when Isolator is nil")
	}

	// With isolator, partial LAN still enables BERTH-SBX-* isolation.
	fe := &fakeExec{}
	m := New(Config{
		Docker:    newFakeDocker("berth-env_a"),
		Isolator:  &Isolator{Exec: fe},
		Log:       quiet(),
		HostAddrs: hosts,
		Partial:   "backend range unknown",
	})
	// C3: Seed surviving allowlist sandbox IPs (IPv4 + IPv6) BEFORE Init() so initial rules are fail-closed!
	m.SeedSandboxBlockedFwdIPs("sbx_surviving", []netip.Addr{
		netip.MustParseAddr("172.30.0.99"),
		netip.MustParseAddr("fd00:30::99"),
	})
	m.Init(ctx)
	if !m.SandboxIsolation() {
		t.Fatal("SandboxIsolation should be true once BERTH-SBX-* applied")
	}
	if !strings.Contains(string(fe.stdin["iptables-restore"]), "-A BERTH-SBX-FWD -i bsx-+ -s 172.30.0.99/32 -j DROP") {
		t.Fatalf("seeded IPv4 allowlist sandbox missing on Init:\n%s", fe.stdin["iptables-restore"])
	}
	if !strings.Contains(string(fe.stdin["ip6tables-restore"]), "-A BERTH-SBX-FWD -i bsx-+ -s fd00:30::99/128 -j DROP") {
		t.Fatalf("seeded IPv6 allowlist sandbox missing on Init:\n%s", fe.stdin["ip6tables-restore"])
	}

	gw := netip.MustParseAddr("172.30.0.1")
	if err := m.SetSandboxProxy(ctx, 41234, gw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fe.stdin["iptables-restore"]), "-A BERTH-SBX-IN -i bsx-egress -d 172.30.0.1/32 -p tcp --dport 41234 -j ACCEPT") {
		t.Fatalf("proxy rule not applied:\n%s", fe.stdin["iptables-restore"])
	}
	ip := netip.MustParseAddr("172.30.0.5")
	ip6 := netip.MustParseAddr("fd00:30::5")
	if err := m.SetSandboxBlockedFwdIPs(ctx, "sbx_1", []netip.Addr{ip, ip6}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fe.stdin["iptables-restore"]), "-A BERTH-SBX-FWD -i bsx-+ -s 172.30.0.5/32 -j DROP") {
		t.Fatalf("blocked fwd IPv4 rule not applied:\n%s", fe.stdin["iptables-restore"])
	}
	if !strings.Contains(string(fe.stdin["ip6tables-restore"]), "-A BERTH-SBX-FWD -i bsx-+ -s fd00:30::5/128 -j DROP") {
		t.Fatalf("blocked fwd IPv6 rule not applied:\n%s", fe.stdin["ip6tables-restore"])
	}
	// H4: ClearSandboxBlockedIPsByAddr clears stale reused IP without needing sandboxID.
	if err := m.ClearSandboxBlockedIPsByAddr(ctx, []netip.Addr{netip.MustParseAddr("172.30.0.99")}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fe.stdin["iptables-restore"]), "172.30.0.99") {
		t.Fatalf("reused IP not cleared:\n%s", fe.stdin["iptables-restore"])
	}
	if err := m.ClearSandboxBlockedFwdIP(ctx, "sbx_1"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetSandboxProxy(ctx, 0, netip.Addr{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fe.stdin["iptables-restore"]), "41234") || strings.Contains(string(fe.stdin["iptables-restore"]), "172.30.0.5") {
		t.Fatalf("cleared sandbox rules lingered:\n%s", fe.stdin["iptables-restore"])
	}
}

func TestManagerSandboxIPv6BridgeFailureDisablesSandboxIsolation(t *testing.T) {
	// H2: When a sandbox bridge (berth-sandbox / bsx-*) has IPv6 enabled and ip6tables fails,
	// SandboxIsolation MUST report false!
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fd.nets = append(fd.nets, NetInfo{Name: SandboxNetworkName, Bridge: SandboxBridgeName, IPv6: true, Sandbox: true})
	fe6Fail := &fakeExec{fail: func(c string) bool { return strings.HasPrefix(c, "ip6tables-restore") }}
	m := New(Config{
		Docker:    fd,
		Isolator:  &Isolator{Exec: fe6Fail},
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m.Init(ctx)
	if m.SandboxIsolation() {
		t.Fatal("SandboxIsolation must be false when sandbox bridge has IPv6 and ip6tables fails")
	}
	// Tenant isolation (IPv4-only berth-env_a) still stayed separate, and bsx-egress never entered BERTH-ISO-*.
	if strings.Contains(string(fe6Fail.stdin["iptables-restore"]), "-i bsx-egress -j BERTH-ISO-") {
		t.Fatalf("sandbox bridge entered tenant BERTH-ISO-*:\n%s", fe6Fail.stdin["iptables-restore"])
	}
}

func TestIsolatorSkipsUnchangedRulesAndInvalidatesOnError(t *testing.T) {
	ctx := context.Background()
	fe := &fakeExec{}
	iso := &Isolator{Exec: fe}
	in := ruleInput()

	if v6err, err := iso.Apply(ctx, in); err != nil || v6err != nil {
		t.Fatalf("first Apply: err=%v v6err=%v", err, v6err)
	}
	firstCalls := len(fe.calls)
	if firstCalls == 0 {
		t.Fatal("expected iptables calls on first Apply")
	}

	// Second Apply with identical input must spawn zero subprocesses.
	fe.calls = nil
	if v6err, err := iso.Apply(ctx, in); err != nil || v6err != nil {
		t.Fatalf("second Apply: err=%v v6err=%v", err, v6err)
	}
	if len(fe.calls) != 0 {
		t.Fatalf("expected 0 subprocesses on unchanged Apply, got %d: %v", len(fe.calls), fe.calls)
	}

	// IPv4-only change must apply IPv4 and skip IPv6.
	in.SandboxBlockedFwdIPs = []netip.Addr{netip.MustParseAddr("172.30.0.10")}
	fe.calls = nil
	if v6err, err := iso.Apply(ctx, in); err != nil || v6err != nil {
		t.Fatalf("v4-only Apply: err=%v v6err=%v", err, v6err)
	}
	for _, c := range fe.calls {
		if strings.HasPrefix(c, "ip6tables") {
			t.Fatalf("unexpected ip6tables call on IPv4-only change: %s", c)
		}
	}
	if len(fe.calls) == 0 {
		t.Fatal("expected iptables calls on IPv4 change")
	}

	// Failure invalidates cache so retrying the same changed ruleset runs again.
	in.SandboxBlockedFwdIPs = append(in.SandboxBlockedFwdIPs, netip.MustParseAddr("172.30.0.11"))
	fe.fail = func(c string) bool { return strings.HasPrefix(c, "iptables-restore") }
	fe.calls = nil
	if _, err := iso.Apply(ctx, in); err == nil {
		t.Fatal("expected failure when iptables-restore fails")
	}
	fe.fail = nil
	fe.calls = nil
	if v6err, err := iso.Apply(ctx, in); err != nil || v6err != nil {
		t.Fatalf("retry Apply: err=%v v6err=%v", err, v6err)
	}
	if len(fe.calls) == 0 {
		t.Fatal("expected iptables calls on retry after failure")
	}

	// Invalidate forces re-apply even when rules are unchanged.
	iso.Invalidate()
	fe.calls = nil
	if v6err, err := iso.Apply(ctx, in); err != nil || v6err != nil {
		t.Fatalf("post-Invalidate Apply: err=%v v6err=%v", err, v6err)
	}
	if len(fe.calls) != firstCalls {
		t.Fatalf("post-Invalidate calls = %d, want %d", len(fe.calls), firstCalls)
	}
}

func TestSandboxFirewallUpdateUsesRulesOnlyNotFullReconcile(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fe := &fakeExec{}
	m := New(Config{
		Docker:    fd,
		Isolator:  &Isolator{Exec: fe},
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m.Init(ctx)
	fd.takeOps()
	fd.mu.Lock()
	fd.listN = 0
	fd.listHook = func(call int) error { return nil }
	fd.mu.Unlock()

	if err := m.SetSandboxBlockedFwdIPs(ctx, "sbx_fast", []netip.Addr{netip.MustParseAddr("172.30.0.42")}); err != nil {
		t.Fatal(err)
	}
	// rulesLocked calls ListProxies once (inside isolateLocked), unlike reconcileLocked (twice).
	fd.mu.Lock()
	calls := fd.listN
	fd.mu.Unlock()
	if calls != 1 {
		t.Fatalf("ListProxies calls = %d, want 1 (rules-only path)", calls)
	}
	if ops := fd.takeOps(); ops != "" {
		t.Fatalf("unexpected container ops on sandbox IP update: %s", ops)
	}
	if !strings.Contains(string(fe.stdin["iptables-restore"]), "-A BERTH-SBX-FWD -i bsx-+ -s 172.30.0.42/32 -j DROP") {
		t.Fatalf("sandbox IP rule not written:\n%s", fe.stdin["iptables-restore"])
	}
}

func TestProbeIngressRunsConcurrentlyBounded(t *testing.T) {
	ctx := context.Background()
	h, _ := ingressHarness(t)
	cert, key := ingressCert(t, "acme.db.example.com", time.Now().Add(time.Hour))

	var listeners []*agentpb.DBIngressListener
	for i := range 12 {
		listeners = append(listeners, pgListener(fmt.Sprintf("svc_%02d", i), int32(25500+i), cert, key))
	}
	var cur, peak atomic.Int32
	h.m.mu.Lock()
	h.m.ingress.probeFn = func(ctx context.Context, _ string, _ *agentpb.DBIngressListener) error {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		cur.Add(-1)
		return nil
	}
	h.m.mu.Unlock()

	if _, err := h.m.ApplyDBIngress(ctx, &agentpb.ApplyDBIngress{Version: "1", Listeners: listeners}); err != nil {
		t.Fatal(err)
	}
	h.m.ProbeIngress(ctx)

	if p := peak.Load(); p < 2 || p > maxIngressProbeConcurrency {
		t.Fatalf("peak concurrency = %d, want in [2, %d]", p, maxIngressProbeConcurrency)
	}
	st := h.m.DBIngressStatus()
	if len(st.GetListeners()) != 12 {
		t.Fatalf("status listeners = %d, want 12", len(st.GetListeners()))
	}
	for _, l := range st.GetListeners() {
		if l.GetState() != IngressServing {
			t.Fatalf("listener %s state = %s, want %s", l.GetId(), l.GetState(), IngressServing)
		}
	}
}

func TestManagerRunInvalidatesIsolatorHashOnPeriodicTick(t *testing.T) {
	ctx := context.Background()
	fd := newFakeDocker("berth-env_a")
	fe := &fakeExec{}
	iso := &Isolator{Exec: fe}
	m := New(Config{
		Docker:    fd,
		Isolator:  iso,
		Log:       quiet(),
		HostAddrs: hosts,
	})
	m.Init(ctx)

	// Event-driven Refresh with unchanged state still skips iptables subprocesses via cached hash.
	fe.mu.Lock()
	fe.calls = nil
	fe.mu.Unlock()
	if err := m.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	fe.mu.Lock()
	refreshCalls := len(fe.calls)
	fe.mu.Unlock()
	if refreshCalls != 0 {
		t.Fatalf("Refresh with unchanged rules spawned %d iptables calls, want 0", refreshCalls)
	}

	// Periodic Manager.Run tick must invalidate the isolator hash and re-apply iptables rules
	// so external firewall flushes / Docker restarts always self-heal.
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(runCtx, 5*time.Millisecond)
	}()

	deadline := time.Now().Add(2 * time.Second)
	var gotV4, gotV6 bool
	for time.Now().Before(deadline) {
		fe.mu.Lock()
		for _, c := range fe.calls {
			if strings.HasPrefix(c, "iptables-restore") {
				gotV4 = true
			}
			if strings.HasPrefix(c, "ip6tables-restore") {
				gotV6 = true
			}
		}
		fe.mu.Unlock()
		if gotV4 && gotV6 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if !gotV4 || !gotV6 {
		fe.mu.Lock()
		calls := append([]string(nil), fe.calls...)
		fe.mu.Unlock()
		t.Fatalf("periodic Run tick did not re-apply iptables (v4=%t v6=%t): calls=%v", gotV4, gotV6, calls)
	}
}
