package eastwest

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/netfwd"
)

func TestParseProcListeners(t *testing.T) {
	const tcp = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0000000000000000 100 0 0 10 0
   1: 0100007F:1B58 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 2 1 0000000000000000 100 0 0 10 0
   2: 070412C6:8F00 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 3 1 0000000000000000 100 0 0 10 0
   3: 0100007F:1B58 0100007F:D2F0 01 00000000:00000000 00:00000000 00000000     0        0 4 1 0000000000000000 100 0 0 10 0
`
	const tcp6 = `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:0016 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 5 1 0000000000000000 100 0 0 10 0
   1: 0000000000000000FFFF00000100007F:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 6 1 0000000000000000 100 0 0 10 0
`
	got4, err := parseProcListeners(strings.NewReader(tcp))
	if err != nil {
		t.Fatal(err)
	}
	got6, err := parseProcListeners(strings.NewReader(tcp6))
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, a := range append(got4, got6...) {
		s = append(s, a.String())
	}
	want := "0.0.0.0:80 127.0.0.1:7000 198.18.4.7:36608 [::]:22 127.0.0.1:8080"
	if strings.Join(s, " ") != want {
		t.Fatalf("listeners = %q, want %q", strings.Join(s, " "), want)
	}
}

func TestListenPortsPick(t *testing.T) {
	ip := netip.MustParseAddr("198.18.4.7")
	other := netip.MustParseAddr("198.18.4.8")
	// Stable: the same key gets the same port in a new process; the port is in the range and
	// never the service port's wildcard listener's.
	a := newListenPorts(nil, nil).pick("env|db|5432", ip, 5432)
	b := newListenPorts(nil, nil).pick("env|db|5432", ip, 5432)
	if a != b || !vipPortInRange(a) {
		t.Fatalf("pick = %d, %d", a, b)
	}
	// A host service holding that port on the wildcard address: the next one.
	if c := newListenPorts([]netip.AddrPort{netip.AddrPortFrom(netip.IPv4Unspecified(), a)}, nil).pick("env|db|5432", ip, 5432); c == a || !vipPortInRange(c) {
		t.Fatalf("pick past a wildcard listener = %d (taken %d)", c, a)
	}
	if c := newListenPorts([]netip.AddrPort{netip.AddrPortFrom(netip.IPv6Unspecified(), a)}, nil).pick("env|db|5432", ip, 5432); c == a {
		t.Fatal("an IPv6 wildcard listener is a conflict too")
	}
	// Two ports of one VIP never share a listener port; another VIP may use the same one.
	lp := newListenPorts(nil, nil)
	p1 := lp.pick("k1", ip, 1)
	lp.prev = map[string]netfwd.RouteSpec{"k2": {Listen: netip.AddrPortFrom(ip, p1)}} // would keep p1
	if p2 := lp.pick("k2", ip, 2); p2 == p1 {
		t.Fatal("two routes of one VIP share a port")
	}
	if p3 := lp.pick("k1", other, 1); p3 != p1 {
		t.Fatalf("another VIP: %d, want %d", p3, p1)
	}
	// A route keeps the port its listener has, in the range or one it found bound...
	prev := map[string]netfwd.RouteSpec{"k": {Listen: netip.AddrPortFrom(ip, 40001)}, "old": {Listen: netip.AddrPortFrom(ip, 6379)}}
	lp = newListenPorts([]netip.AddrPort{netip.AddrPortFrom(ip, 6379)}, prev)
	if p := lp.pick("k", ip, 5432); p != 40001 {
		t.Fatalf("kept %d, want 40001", p)
	}
	if p := lp.pick("old", ip, 6379); p != 6379 {
		t.Fatalf("an untranslated listener that is bound moved to %d", p)
	}
	// ...but not an untranslated one that never listened (the nat table was missing before).
	lp = newListenPorts(nil, map[string]netfwd.RouteSpec{"old": {Listen: netip.AddrPortFrom(ip, 6379)}})
	if p := lp.pick("old", ip, 6379); p == 6379 {
		t.Fatal("kept a service port nothing listens on")
	}
	// The first reconcile of a process keeps an untranslated listener handed over to it.
	lp = newListenPorts([]netip.AddrPort{netip.AddrPortFrom(ip, 6379)}, nil)
	if p := lp.pick("new", ip, 6379); p != 6379 {
		t.Fatalf("handed-over listener moved to %d", p)
	}
}

// Without the nat table (dockerd --iptables=false, no iptables): the service port itself, as
// before.
func TestForwarderWithoutNATListensOnServicePorts(t *testing.T) {
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	h.fe.fail = func(c string) bool { return strings.Contains(c, "-t nat") }
	h.m.Init(context.Background())
	h.apply(t, "1", env("env_a", svc("db", 5432, "100.64.0.2:32001")))
	if r := h.routes.byKey()["env_a|db|5432"]; r.Listen.Port() != 5432 {
		t.Fatalf("listen %s", r.Listen)
	}
	rules := string(h.fe.stdin["iptables-restore"])
	if strings.Contains(rules, "*nat") || strings.Contains(rules, "ctorigdstport 5432") {
		t.Fatalf("nat rules without a nat table:\n%s", rules)
	}
	if !strings.Contains(rules, "--dport 5432 -j ACCEPT") {
		t.Fatalf("no ACCEPT for the listener:\n%s", rules)
	}
}

// With it: no listener binds a service port (it would exclude a host service on that port's
// wildcard address, and the other way round), a host service's wildcard port is skipped, and
// PREROUTING jumps to the DNAT chain first.
func TestForwarderListenersAvoidServicePorts(t *testing.T) {
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	var host []netip.AddrPort
	h.m.cfg.Forward.HostListeners = func() ([]netip.AddrPort, error) { return host, nil }
	h.m.Init(context.Background())
	h.apply(t, "1", env("env_a", svc("web", 443, "100.64.0.2:32001")))
	r := h.routes.byKey()["env_a|web|443"]
	if r.Listen.Port() == 443 || !vipPortInRange(r.Listen.Port()) {
		t.Fatalf("listen %s", r.Listen)
	}
	rules := string(h.fe.stdin["iptables-restore"])
	if !strings.Contains(rules, "-A BERTH-VIP-DNAT -i bth-00000000000 -d "+r.Listen.Addr().String()+"/32 -p tcp --dport 443 -j DNAT --to-destination "+r.Listen.String()) {
		t.Fatalf("no DNAT:\n%s", rules)
	}
	calls := strings.Join(h.fe.calls, "\n")
	if !strings.Contains(calls, "iptables -w 5 -t nat -C PREROUTING -j BERTH-VIP-DNAT") {
		t.Fatalf("no PREROUTING jump check:\n%s", calls)
	}
	// A host service took the listener's port meanwhile (the dataplane was down): another one.
	host = []netip.AddrPort{netip.AddrPortFrom(netip.IPv4Unspecified(), r.Listen.Port())}
	h.apply(t, "2", env("env_a", svc("web", 443, "100.64.0.2:32001")))
	if r2 := h.routes.byKey()["env_a|web|443"]; r2.Listen == r.Listen || r2.Listen.Port() == 443 {
		t.Fatalf("listen %s after a host service took %s", r2.Listen, r.Listen)
	}
}

func TestRenderNAT(t *testing.T) {
	in := ruleInput()
	in.VIPRange = netip.MustParsePrefix("198.18.0.0/15")
	in.VIPRoutes = []BridgePort{
		{Bridge: "bth-bbbbbbbbbbb", Addr: netip.MustParseAddr("198.18.9.1"), Port: 5432, Listen: 40001},
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("198.18.4.7"), Port: 6379, Listen: 50002},
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("198.18.4.7"), Port: 80},              // untranslated
		{Bridge: "bth-aaaaaaaaaaa", Addr: netip.MustParseAddr("10.1.2.3"), Port: 81, Listen: 40003}, // outside the range
	}
	if doc, _ := RenderNAT(in); doc != nil {
		t.Fatalf("nat document without VIPNAT:\n%s", doc)
	}
	in.VIPNAT = true
	doc, err := RenderNAT(in)
	if err != nil {
		t.Fatal(err)
	}
	want := "*nat\n:BERTH-VIP-DNAT - [0:0]\n" +
		"-A BERTH-VIP-DNAT -i bth-aaaaaaaaaaa -d 198.18.4.7/32 -p tcp --dport 6379 -j DNAT --to-destination 198.18.4.7:50002\n" +
		"-A BERTH-VIP-DNAT -i bth-bbbbbbbbbbb -d 198.18.9.1/32 -p tcp --dport 5432 -j DNAT --to-destination 198.18.9.1:40001\n" +
		"COMMIT\n"
	if string(doc) != want {
		t.Fatalf("nat =\n%s\nwant\n%s", doc, want)
	}
	filter, err := Render(in, 4)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 198.18.4.7/32 -p tcp --dport 80 -j ACCEPT",
		"-A BERTH-ISO-IN -i bth-aaaaaaaaaaa -d 198.18.4.7/32 -p tcp --dport 50002 -m conntrack --ctorigdstport 6379 -j ACCEPT",
		"-A BERTH-ISO-IN -i bth-bbbbbbbbbbb -d 198.18.9.1/32 -p tcp --dport 40001 -m conntrack --ctorigdstport 5432 -j ACCEPT",
	} {
		if !strings.Contains(string(filter), r+"\n") {
			t.Fatalf("missing %q in\n%s", r, filter)
		}
	}
	// One restore for both tables, then the PREROUTING jump (inserted first when missing).
	fe := &fakeExec{fail: func(c string) bool { return strings.HasPrefix(c, "iptables -w 5 -t nat -C") }}
	if _, err := (&Isolator{Exec: fe}).Apply(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if got := string(fe.stdin["iptables-restore"]); !strings.HasSuffix(got, want) || !strings.HasPrefix(got, "*filter") {
		t.Fatalf("restore input:\n%s", got)
	}
	calls := strings.Join(fe.calls, "\n")
	if !strings.Contains(calls, "iptables -w 5 -t nat -C PREROUTING -j BERTH-VIP-DNAT\niptables -w 5 -t nat -I PREROUTING 1 -j BERTH-VIP-DNAT") {
		t.Fatalf("calls:\n%s", calls)
	}
	if strings.Contains(string(fe.stdin["ip6tables-restore"]), "*nat") {
		t.Fatal("IPv6 nat document")
	}
}
