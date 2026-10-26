package eastwest

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
)

func ruleInput() RuleInput {
	return RuleInput{
		Bridges: []string{"br-0123456789ab", "bth-aaaaaaaaaaa", "br-0123456789ab"},
		HostAddrs: []netip.Addr{
			netip.MustParseAddr("10.0.0.5"), netip.MustParseAddr("100.64.0.1"), netip.MustParseAddr("127.0.0.1"),
			netip.MustParseAddr("172.18.0.1"), netip.MustParseAddr("fd7a:115c:a1e0::1"), netip.MustParseAddr("2001:db8::5"),
			netip.MustParseAddr("fe80::1"),
		},
		Proxies: []ProxyRule{
			{Bridge: "bth-bbbbbbbbbbb", IP: netip.MustParseAddr("172.20.0.9"), Backends: []netip.AddrPort{
				netip.MustParseAddrPort("100.64.0.3:32001"), netip.MustParseAddrPort("100.64.0.2:32005"),
			}},
			{Bridge: "br-0123456789ab", IP: netip.MustParseAddr("172.19.0.4"), Backends: []netip.AddrPort{
				netip.MustParseAddrPort("100.64.0.2:32100"),
			}},
		},
		External: []ExternalRule{
			{Bridge: "bth-ccccccccccc", HostPort: 20001, ContainerPort: 5432, Allow: []netip.Prefix{
				netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8:1::/48"), netip.MustParsePrefix("198.51.100.7/32"),
			}},
			{Bridge: "bth-ccccccccccc", HostPort: 20002, ContainerPort: 6379}, // open to every address
			{Bridge: "br-0123456789ab", HostPort: 25000, ContainerPort: 27017, Allow: []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}},
		},
	}
}

func TestRenderGolden(t *testing.T) {
	for _, fam := range []int{4, 6} {
		got, err := Render(ruleInput(), fam)
		if err != nil {
			t.Fatal(err)
		}
		golden(t, map[int]string{4: "rules-v4", 6: "rules-v6"}[fam], got)
	}
	empty, err := Render(RuleInput{}, 4)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "rules-empty-v4", empty)
}

// The properties the golden file encodes, spelled out.
func TestRenderProperties(t *testing.T) {
	doc, _ := Render(ruleInput(), 4)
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
	allow := idx("-i bth-bbbbbbbbbbb -s 172.20.0.9/32 -p tcp -m conntrack --ctorigdst 100.64.0.3/32 --ctorigdstport 32001 -j RETURN")
	meshDrop := idx("-A BERTH-ISO-FWD -m conntrack --ctorigdst 100.64.0.0/10 -j DROP")
	hostDrop := idx("-A BERTH-ISO-FWD -m conntrack --ctorigdst 10.0.0.5/32 -j DROP")
	if !(allow < meshDrop && meshDrop < hostDrop) {
		t.Fatal("proxy allowlist must come before the mesh drop, the mesh drop before host drops")
	}
	last := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "-A BERTH-ISO-IN ") {
			last = i
		}
	}
	if idx("-A BERTH-ISO-IN -j DROP") != last {
		t.Fatal("INPUT chain must end in DROP")
	}
	idx("-A BERTH-ISO-FWD -m conntrack --ctorigdst 169.254.0.0/16 -j DROP")
	idx("-A BERTH-ISOLATION -i bth-+ -j BERTH-ISO-FWD")
	idx("-A BERTH-ISOLATION -i br-0123456789ab -j BERTH-ISO-FWD")
	if strings.Count(string(doc), "-A BERTH-ISOLATION -i br-0123456789ab") != 1 {
		t.Fatal("duplicate bridge rule")
	}
	if strings.Contains(string(doc), "127.0.0.1") {
		t.Fatal("loopback must not be listed")
	}
	// The proxy on one bridge may not use another proxy's allowlist entry.
	if strings.Contains(string(doc), "-i bth-bbbbbbbbbbb -s 172.19.0.4") {
		t.Fatal("allow rule bound to the wrong bridge")
	}
	// Direct routing into a Berth bridge (not DNAT'd, not from the bridge itself) is dropped, for
	// the wildcard and every listed bridge, before anything else in the chain.
	direct := idx("-A BERTH-ISOLATION -o bth-+ ! -i bth-+ -m conntrack --ctstate NEW -m conntrack ! --ctstate DNAT -j DROP")
	idx("-A BERTH-ISOLATION -o br-0123456789ab ! -i br-0123456789ab -m conntrack --ctstate NEW -m conntrack ! --ctstate DNAT -j DROP")
	if direct > idx("-A BERTH-ISOLATION -i bth-+ -j BERTH-ISO-FWD") {
		t.Fatal("the direct-routing drop must come first")
	}
	// Cloud metadata outside link-local is dropped, after the DNS exception (Azure's resolver
	// is the WireServer address).
	wire := idx("-A BERTH-ISO-FWD -m conntrack --ctorigdst 168.63.129.16/32 -j DROP")
	if dns := idx("-A BERTH-ISO-FWD -p udp -m conntrack --ctorigdstport 53 -j RETURN"); dns > wire {
		t.Fatal("DNS must stay allowed in front of the metadata drops")
	}
	v6, _ := Render(ruleInput(), 6)
	if !strings.Contains(string(v6), "-A BERTH-ISO-FWD -m conntrack --ctorigdst fd00:ec2::254/128 -j DROP\n") ||
		!strings.Contains(string(v6), "-A BERTH-ISOLATION -o bth-+ ! -i bth-+ -m conntrack --ctstate NEW -m conntrack ! --ctstate DNAT -j DROP\n") {
		t.Fatalf("IPv6 document lacks the metadata or direct-routing drop:\n%s", v6)
	}
	if strings.Contains(string(doc), "fd00:ec2") || strings.Contains(string(v6), "168.63.129.16") {
		t.Fatal("prefix of the other family rendered")
	}
}

// External port rules: allowed sources return before the port's drop, per family; an empty
// allowlist writes nothing (open); a v6-only list drops every IPv4 source; the forward rule is
// bound to the container's bridge, port and the DNAT'd original port.
func TestRenderExternal(t *testing.T) {
	v4, _ := Render(ruleInput(), 4)
	v6, _ := Render(ruleInput(), 6)
	has := func(doc []byte, line string) bool { return strings.Contains(string(doc), line+"\n") }
	pos := func(doc []byte, line string) int {
		i := strings.Index(string(doc), line+"\n")
		if i < 0 {
			t.Fatalf("missing %q in\n%s", line, doc)
		}
		return i
	}
	allowed := func(rule, src string) string {
		chain, rest, _ := strings.Cut(rule[len("-A "):], " ")
		return "-A " + chain + " -s " + src + " " + rest + " -j RETURN"
	}
	fwd := "-A BERTH-EXTERNAL -o bth-ccccccccccc -p tcp -m conntrack --ctstate DNAT --ctorigdstport 20001 --ctreplsrcport 5432"
	in := "-A BERTH-EXTERNAL-INPUT ! -i lo -p tcp --dport 20001"
	for _, src := range []string{"198.51.100.7/32", "203.0.113.0/24"} {
		if pos(v4, "-A BERTH-EXTERNAL -s "+src+fwd[len("-A BERTH-EXTERNAL"):]+" -j RETURN") > pos(v4, fwd+" -j DROP") || pos(v4, "-A BERTH-EXTERNAL-INPUT -s "+src+in[len("-A BERTH-EXTERNAL-INPUT"):]+" -j RETURN") > pos(v4, in+" -j DROP") {
			t.Fatal("allow rules must come before the drop")
		}
	}
	if has(v4, allowed(fwd, "2001:db8:1::/48")) || !has(v6, allowed(fwd, "2001:db8:1::/48")) || has(v6, allowed(fwd, "203.0.113.0/24")) {
		t.Fatal("allow rules must be per family")
	}
	pos(v6, fwd+" -j DROP")
	if strings.Contains(string(v4)+string(v6), "20002") || strings.Contains(string(v4)+string(v6), "6379") {
		t.Fatal("an empty allowlist means no rule at all")
	}
	mongo := "-A BERTH-EXTERNAL -o br-0123456789ab -p tcp -m conntrack --ctstate DNAT --ctorigdstport 25000 --ctreplsrcport 27017"
	pos(v4, mongo+" -j DROP")
	if strings.Contains(string(v4), "-s ") && strings.Contains(string(v4), "--ctreplsrcport 27017 -j RETURN") {
		t.Fatal("a v6-only allowlist must drop every IPv4 source")
	}
	pos(v6, allowed(mongo, "2001:db8::/32"))
	// Both chains are declared (flushed) even with no external port, so a removed port's rules go.
	empty, _ := Render(RuleInput{}, 4)
	for _, c := range []string{":BERTH-EXTERNAL - [0:0]", ":BERTH-EXTERNAL-INPUT - [0:0]"} {
		if !has(empty, c) {
			t.Fatalf("missing %s", c)
		}
	}
	// Tenant containers still cannot reach the host's addresses (and so not the external port
	// through them): the isolation drop on the original destination stays in place.
	pos(v4, "-A BERTH-ISO-FWD -m conntrack --ctorigdst 10.0.0.5/32 -j DROP")
	if _, err := Render(RuleInput{External: []ExternalRule{{Bridge: "x -j ACCEPT", HostPort: 1, ContainerPort: 1}}}, 4); err == nil {
		t.Fatal("expected an error for a bad bridge")
	}
}

func TestRenderRejectsBadBridge(t *testing.T) {
	if _, err := Render(RuleInput{Bridges: []string{"br-x -j ACCEPT"}}, 4); err == nil {
		t.Fatal("expected an error")
	}
	if _, err := Render(RuleInput{Proxies: []ProxyRule{{Bridge: "x\ny", IP: netip.MustParseAddr("1.2.3.4")}}}, 4); err == nil {
		t.Fatal("expected an error")
	}
}

// fakeExec records commands and fails the ones matching fail.
type fakeExec struct {
	mu    sync.Mutex
	calls []string
	stdin map[string][]byte
	fail  func(cmd string) bool
}

func (f *fakeExec) Run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, cmd)
	if stdin != nil {
		if f.stdin == nil {
			f.stdin = map[string][]byte{}
		}
		f.stdin[name] = stdin
	}
	if f.fail != nil && f.fail(cmd) {
		return []byte("Permission denied (you must be root)"), errors.New(name + ": exit status 4")
	}
	return nil, nil
}

func TestIsolatorApply(t *testing.T) {
	// The jumps exist already for IPv4 (-C succeeds) but not for IPv6.
	fe := &fakeExec{fail: func(c string) bool { return strings.HasPrefix(c, "ip6tables -w 5 -C") }}
	v6err, err := (&Isolator{Exec: fe}).Apply(context.Background(), ruleInput())
	if err != nil || v6err != nil {
		t.Fatal(err, v6err)
	}
	want := []string{
		"iptables -w 5 -n -L DOCKER-USER",
		"iptables-restore -w 5 --noflush",
		"iptables -w 5 -C DOCKER-USER -j BERTH-ISOLATION",
		"iptables -w 5 -C INPUT -j BERTH-ISOLATION-INPUT",
		"iptables -w 5 -C DOCKER-USER -j BERTH-EXTERNAL",
		"iptables -w 5 -C INPUT -j BERTH-EXTERNAL-INPUT",
		"ip6tables -w 5 -n -L DOCKER-USER",
		"ip6tables-restore -w 5 --noflush",
		"ip6tables -w 5 -C DOCKER-USER -j BERTH-ISOLATION",
		"ip6tables -w 5 -I DOCKER-USER 1 -j BERTH-ISOLATION",
		"ip6tables -w 5 -C INPUT -j BERTH-ISOLATION-INPUT",
		"ip6tables -w 5 -I INPUT 1 -j BERTH-ISOLATION-INPUT",
		"ip6tables -w 5 -C DOCKER-USER -j BERTH-EXTERNAL",
		"ip6tables -w 5 -I DOCKER-USER 1 -j BERTH-EXTERNAL",
		"ip6tables -w 5 -C INPUT -j BERTH-EXTERNAL-INPUT",
		"ip6tables -w 5 -I INPUT 1 -j BERTH-EXTERNAL-INPUT",
	}
	if strings.Join(fe.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", strings.Join(fe.calls, "\n"))
	}
	if !strings.Contains(string(fe.stdin["iptables-restore"]), ":BERTH-ISOLATION - [0:0]") {
		t.Fatal("restore input missing")
	}

	noUser := &fakeExec{fail: func(c string) bool { return strings.Contains(c, "-L DOCKER-USER") }}
	if _, err := (&Isolator{Exec: noUser}).Apply(context.Background(), ruleInput()); !errors.Is(err, ErrNoDockerUser) {
		t.Fatalf("err = %v", err)
	}
}
