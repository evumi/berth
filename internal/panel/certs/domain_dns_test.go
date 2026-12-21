package certs

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/evumi/berth/internal/core"
)

type dnsTestNodes []core.Node

func (n dnsTestNodes) ListNodes(context.Context) ([]core.Node, error) { return n, nil }

// fakeResolver answers "host|A" / "host|AAAA" from a table; a missing entry is an empty
// positive answer (no records), which is what a real resolver returns for NOERROR/NODATA.
type fakeResolver struct {
	answers map[string]DNSAnswer
	errs    map[string]error
}

func (r fakeResolver) Resolve(_ context.Context, host, family string) (DNSAnswer, error) {
	k := strings.ToLower(host) + "|" + family
	if err := r.errs[k]; err != nil {
		return DNSAnswer{}, err
	}
	return r.answers[k], nil
}

// fakeProber returns a result per address family and records what it was asked to dial.
type fakeProber struct {
	v4, v6 ProbeResult
	mu     sync.Mutex
	calls  [][]netip.Addr
}

func (p *fakeProber) Probe(_ context.Context, _ string, ips []netip.Addr) ProbeResult {
	p.mu.Lock()
	p.calls = append(p.calls, ips)
	p.mu.Unlock()
	if ips[0].Is4() {
		return p.v4
	}
	return p.v6
}

func addrs(s ...string) []netip.Addr {
	out := make([]netip.Addr, len(s))
	for i, v := range s {
		out[i] = netip.MustParseAddr(v)
	}
	return out
}

var (
	proven  = ProbeResult{OK: true, Status: 200}
	refused = ProbeResult{Reason: probeUnreachable}
)

// A node an admin took out of service leaves the targets once its move is done, so automatic
// DNS takes its address out of the domains; one that only lost its connection, or whose move
// is still running or failed, stays.
func TestTargetsLeaveOutAnIngressTakenOutOfService(t *testing.T) {
	nodes := dnsTestNodes{
		{Name: "us", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.1"},
		{Name: "retired", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.9", OfflineState: core.NodeOfflineDone},
		{Name: "moving", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.10", OfflineState: core.NodeOfflineMoving},
		{Name: "failed", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.11", OfflineState: core.NodeOfflineFailed},
		{Name: "away", Ingress: true, Status: core.NodeOffline, PublicIP: "203.0.113.12"},
	}
	got, err := (DomainDNSChecker{Nodes: nodes}).Targets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var values []string
	for _, r := range got {
		values = append(values, r.Node+"="+r.Value)
	}
	want := []string{"us=203.0.113.1", "moving=203.0.113.10", "failed=203.0.113.11", "away=203.0.113.12"}
	slices.Sort(values)
	slices.Sort(want)
	if !slices.Equal(values, want) {
		t.Fatalf("targets %v, want %v", values, want)
	}
}

// testIngress is a fleet with every kind of address the checker has to recognize.
var testIngress = dnsTestNodes{
	{Name: "us", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.1"},
	{Name: "hk", Ingress: true, Status: core.NodeOnline, PublicIP: "203.0.113.2", PublicAddress: "2001:db8::1"},
	{Name: "down", Ingress: true, Status: core.NodeOffline, PublicIP: "203.0.113.4"},
	{Name: "named", Ingress: true, Status: core.NodeOnline, PublicAddress: "edge.berth-host.net"},
	{Name: "worker", Status: core.NodeOnline, PublicIP: "203.0.113.3"},
	{Name: "mesh", Ingress: true, Status: core.NodeOnline, PublicIP: "10.0.0.5"},
	{Name: "tailnet", Ingress: true, Status: core.NodeOnline, PublicIP: "100.64.0.7"},
}

func isCloudflare(ip netip.Addr) bool { return netip.MustParsePrefix("104.16.0.0/13").Contains(ip) }

func TestDomainDNSCheckClassification(t *testing.T) {
	const host = "app.shop.example.org"
	A, AAAA := host+"|A", host+"|AAAA"
	servfail := errors.New("SERVFAIL")
	tests := []struct {
		name      string
		answers   map[string]DNSAnswer
		errs      map[string]error
		v4, v6    ProbeResult
		noIngress bool
		status    string
		reason    string
		verif     string
		warnings  []string
		probes    int
	}{
		{name: "A match", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.1")}}, status: core.DomainDNSValid, verif: "direct"},
		{name: "AAAA only", answers: map[string]DNSAnswer{AAAA: {Addrs: addrs("2001:db8::1")}}, status: core.DomainDNSValid, verif: "direct"},
		{name: "dual stack", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.2")}, AAAA: {Addrs: addrs("2001:db8::1")}}, status: core.DomainDNSValid, verif: "direct"},
		{name: "offline ingress still counts", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.4")}}, status: core.DomainDNSValid, verif: "direct"},
		{name: "NAT extra address", answers: map[string]DNSAnswer{A: {Addrs: addrs("192.0.2.50")}}, status: core.DomainDNSValid, verif: "direct"},
		{name: "node public address is a hostname", answers: map[string]DNSAnswer{A: {Addrs: addrs("198.51.100.7")}}, status: core.DomainDNSValid, verif: "direct"},
		{name: "worker address does not count, probe fails", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.3")}}, v4: refused, status: core.DomainDNSInvalid, reason: "mismatch", probes: 1},
		{name: "worker address does not count, probe proves", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.3")}}, v4: proven, status: core.DomainDNSValid, verif: "http_probe", probes: 1},
		{name: "CNAME to target with unknown addresses", answers: map[string]DNSAnswer{A: {CNAMEs: []string{"ingress.berth.example"}, Addrs: addrs("192.0.2.99")}}, status: core.DomainDNSValid, verif: "cname"},
		{name: "CNAME chain to ingress", answers: map[string]DNSAnswer{A: {CNAMEs: []string{"a.cdn.example", "b.cdn.example"}, Addrs: addrs("203.0.113.1")}}, status: core.DomainDNSValid, verif: "direct"},
		{name: "dangling CNAME", answers: map[string]DNSAnswer{A: {CNAMEs: []string{"gone.example.net"}}, AAAA: {CNAMEs: []string{"gone.example.net"}}}, status: core.DomainDNSNotFound, reason: "cname_dangling"},
		{name: "Cloudflare proof", answers: map[string]DNSAnswer{A: {Addrs: addrs("104.21.1.1", "104.16.2.2")}}, v4: proven, status: core.DomainDNSProxied, verif: "proxy", probes: 1},
		{name: "Cloudflare 403", answers: map[string]DNSAnswer{A: {Addrs: addrs("104.21.1.1")}}, v4: ProbeResult{Reason: probeBlocked, Status: 403}, status: core.DomainDNSProxyBlocked, reason: "challenge_blocked", probes: 1},
		{name: "Cloudflare HTTPS redirect", answers: map[string]DNSAnswer{A: {Addrs: addrs("104.21.1.1")}}, v4: ProbeResult{Reason: probeHTTPSRedirect, Redirected: true}, status: core.DomainDNSProxyBlocked, reason: "https_redirect", probes: 1},
		{name: "Cloudflare mixed with unknown is not proxied", answers: map[string]DNSAnswer{A: {Addrs: addrs("104.21.1.1", "192.0.2.99")}}, v4: proven, status: core.DomainDNSValid, verif: "http_probe", probes: 1},
		{name: "unknown address proven", answers: map[string]DNSAnswer{A: {Addrs: addrs("192.0.2.99")}}, v4: proven, status: core.DomainDNSValid, verif: "http_probe", probes: 1},
		{name: "proven through redirect", answers: map[string]DNSAnswer{A: {Addrs: addrs("192.0.2.99")}}, v4: ProbeResult{OK: true, Redirected: true}, status: core.DomainDNSValid, verif: "http_probe", warnings: []string{"https_redirect"}, probes: 1},
		{name: "unknown address not proven", answers: map[string]DNSAnswer{A: {Addrs: addrs("192.0.2.99")}}, v4: ProbeResult{Reason: probeWrongResponse, Status: 404}, status: core.DomainDNSInvalid, reason: "mismatch", probes: 1},
		{name: "stale extra A next to ingress", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.1", "192.0.2.99")}}, v4: refused, status: core.DomainDNSInvalid, reason: "mismatch", probes: 1},
		{name: "no ingress at all", noIngress: true, answers: map[string]DNSAnswer{A: {Addrs: addrs("192.0.2.99")}}, v4: refused, status: core.DomainDNSInvalid, reason: "no_ingress", probes: 1},
		{name: "no ingress but proven", noIngress: true, answers: map[string]DNSAnswer{A: {Addrs: addrs("192.0.2.99")}}, v4: proven, status: core.DomainDNSValid, verif: "http_probe", probes: 1},
		{name: "AAAA SERVFAIL, A matches", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.1")}}, errs: map[string]error{AAAA: servfail}, status: core.DomainDNSValid, verif: "direct", warnings: []string{"aaaa_lookup_failed"}},
		{name: "A SERVFAIL, AAAA empty", errs: map[string]error{A: servfail}, status: core.DomainDNSError, reason: "lookup_failed"},
		{name: "both families fail", errs: map[string]error{A: servfail, AAAA: servfail}, status: core.DomainDNSError, reason: "lookup_failed"},
		{name: "NXDOMAIN", answers: map[string]DNSAnswer{A: {NXDomain: true}, AAAA: {NXDomain: true}}, status: core.DomainDNSNotFound, reason: "nxdomain"},
		{name: "no records", status: core.DomainDNSNotFound, reason: "no_records"},
		{name: "IPv6 unreachable while IPv4 proves", answers: map[string]DNSAnswer{A: {Addrs: addrs("192.0.2.99")}, AAAA: {Addrs: addrs("2001:db8::99")}}, v4: proven, v6: refused, status: core.DomainDNSValid, verif: "http_probe", warnings: []string{"ipv6_unverified"}, probes: 2},
		{name: "IPv6 answers wrong while IPv4 proves", answers: map[string]DNSAnswer{A: {Addrs: addrs("192.0.2.99")}, AAAA: {Addrs: addrs("2001:db8::99")}}, v4: proven, v6: ProbeResult{Reason: probeWrongResponse}, status: core.DomainDNSInvalid, reason: "mismatch", probes: 2},
		{name: "A at the ingress, unknown AAAA unreachable", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.1")}, AAAA: {Addrs: addrs("2001:db8::99")}}, v6: refused, status: core.DomainDNSValid, verif: "direct", warnings: []string{"ipv6_unverified"}, probes: 1},
		{name: "A at the ingress, unknown AAAA proven", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.1")}, AAAA: {Addrs: addrs("2001:db8::99")}}, v6: proven, status: core.DomainDNSValid, verif: "http_probe", probes: 1},
		{name: "A at the ingress, unknown AAAA answers wrong", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.1")}, AAAA: {Addrs: addrs("2001:db8::99")}}, v6: ProbeResult{Reason: probeWrongResponse}, status: core.DomainDNSInvalid, reason: "mismatch", probes: 1},
		{name: "mesh (CGNAT) ingress address is not a target", answers: map[string]DNSAnswer{A: {Addrs: addrs("100.64.0.7")}}, v4: refused, status: core.DomainDNSInvalid, reason: "mismatch", probes: 1},
		{name: "system resolver fallback is a warning", answers: map[string]DNSAnswer{A: {Addrs: addrs("203.0.113.1"), Fallback: true}}, status: core.DomainDNSValid, verif: "direct", warnings: []string{"system_resolver"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			answers := map[string]DNSAnswer{"edge.berth-host.net|A": {Addrs: addrs("198.51.100.7")}}
			maps.Copy(answers, tt.answers)
			prober := &fakeProber{v4: tt.v4, v6: tt.v6}
			c := DomainDNSChecker{Nodes: testIngress, Resolver: fakeResolver{answers: answers, errs: tt.errs}, Prober: prober,
				ProxyAddress: isCloudflare, ExtraAddresses: []string{"192.0.2.50"}, CNAMETarget: "Ingress.Berth.Example."}
			if tt.noIngress {
				c.Nodes, c.ExtraAddresses = nil, nil
			}
			got := c.Check(context.Background(), "App.Shop.Example.org.")
			var warns []string
			for _, w := range got.Warnings {
				warns = append(warns, w.Code)
			}
			if got.Status != tt.status || got.Reason != tt.reason || got.Verification != tt.verif || !slices.Equal(warns, tt.warnings) || len(prober.calls) != tt.probes {
				t.Fatalf("got status=%s reason=%s verification=%s warnings=%v probes=%d (%s)\nwant status=%s reason=%s verification=%s warnings=%v probes=%d",
					got.Status, got.Reason, got.Verification, warns, len(prober.calls), got.Message, tt.status, tt.reason, tt.verif, tt.warnings, tt.probes)
			}
			if got.Message == "" || got.Found == nil || got.Expected == nil {
				t.Fatalf("incomplete result %+v", got)
			}
			// Probes go to the unknown answers only, one family at a time.
			for _, call := range prober.calls {
				for _, ip := range call {
					if ip.Is4() != call[0].Is4() || ip.String() == "203.0.113.1" {
						t.Fatalf("probe dialed %v", call)
					}
				}
			}
		})
	}
}

func TestDomainDNSCheckFoundRecords(t *testing.T) {
	r := fakeResolver{answers: map[string]DNSAnswer{
		"www.example.org|A":    {CNAMEs: []string{"a.cdn.example", "b.cdn.example"}, Addrs: addrs("203.0.113.1")},
		"www.example.org|AAAA": {CNAMEs: []string{"a.cdn.example"}},
	}}
	got := DomainDNSChecker{Nodes: testIngress[:1], Resolver: r}.Check(context.Background(), "www.example.org")
	want := []core.DomainDNSRecord{
		{Type: "CNAME", Name: "www", Value: "a.cdn.example"},
		{Type: "CNAME", Name: "a.cdn.example", Value: "b.cdn.example"},
		{Type: "A", Name: "www", Value: "203.0.113.1"},
	}
	if !slices.Equal(got.Found, want) {
		t.Fatalf("found = %+v", got.Found)
	}
}

func TestDomainDNSExpectedRecords(t *testing.T) {
	r := fakeResolver{answers: map[string]DNSAnswer{
		"edge.berth-host.net|A":    {Addrs: addrs("198.51.100.7", "203.0.113.1")}, // duplicate of "us"
		"edge.berth-host.net|AAAA": {Addrs: addrs("2001:db8::7")},
	}}
	base := DomainDNSChecker{Nodes: testIngress, Resolver: r, ExtraAddresses: []string{"192.0.2.50", "127.0.0.1", " "}}
	ips := []core.DomainDNSRecord{
		{Type: "A", Value: "192.0.2.50"}, {Type: "A", Value: "198.51.100.7", Node: "named"},
		{Type: "A", Value: "203.0.113.1", Node: "us"}, {Type: "A", Value: "203.0.113.2", Node: "hk"},
		{Type: "A", Value: "203.0.113.4", Node: "down"},
		{Type: "AAAA", Value: "2001:db8::1", Node: "hk"}, {Type: "AAAA", Value: "2001:db8::7", Node: "named"},
	}
	named := func(name string, rs []core.DomainDNSRecord) []core.DomainDNSRecord {
		out := []core.DomainDNSRecord{}
		for _, r := range rs {
			r.Name = name
			out = append(out, r)
		}
		return out
	}
	tests := []struct {
		name   string
		host   string
		target string
		apex   bool
		want   []core.DomainDNSRecord
	}{
		{"subdomain offered a CNAME", "app.shop.example.org", "ingress.berth.example",
			false, append([]core.DomainDNSRecord{{Type: "CNAME", Name: "app.shop", Value: "ingress.berth.example"}}, named("app.shop", ips)...)},
		{"apex never gets a CNAME", "example.org", "ingress.berth.example", true, named("@", ips)},
		{"multi-label public suffix apex", "example.co.uk", "ingress.berth.example", true, named("@", ips)},
		{"multi-label public suffix subdomain", "www.shop.example.co.uk", "ingress.berth.example",
			false, append([]core.DomainDNSRecord{{Type: "CNAME", Name: "www.shop", Value: "ingress.berth.example"}}, named("www.shop", ips)...)},
		{"no target: A/AAAA only", "app.example.org", "", false, named("app", ips)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base
			c.CNAMETarget = tt.target
			got, apex, err := c.Expected(context.Background(), tt.host)
			if err != nil || apex != tt.apex || !slices.Equal(got, tt.want) {
				t.Fatalf("apex=%v err=%v\n got %+v\nwant %+v", apex, err, got, tt.want)
			}
		})
	}
}

// ---- resolvers ----

// dnsZone is what one test DNS server answers: records by owner name, or a fixed rcode.
type dnsZone struct {
	rcode   int
	records []string // zone-file lines, all returned in the answer section
}

func startDNSServer(t *testing.T, z dnsZone) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	srv := &dns.Server{PacketConn: pc, NotifyStartedFunc: func() { close(started) }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetRcode(req, z.rcode)
		for _, line := range z.records {
			rr, err := dns.NewRR(line)
			if err != nil {
				panic(err)
			}
			if rr.Header().Rrtype == dns.TypeCNAME || rr.Header().Rrtype == req.Question[0].Qtype {
				m.Answer = append(m.Answer, rr)
			}
		}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() { _ = srv.Shutdown() })
	return pc.LocalAddr().String()
}

// deadServer is a UDP port nothing listens on.
func deadServer(t *testing.T) string {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	pc.Close()
	return addr
}

func TestPublicResolver(t *testing.T) {
	chain := dnsZone{records: []string{
		"www.example.org. 60 IN CNAME a.example.net.",
		"a.example.net. 60 IN CNAME b.example.net.",
		"b.example.net. 60 IN A 203.0.113.5",
		"b.example.net. 60 IN AAAA 2001:db8::5",
		// Unrelated records a hostile or sloppy resolver adds never count.
		"other.example.org. 60 IN CNAME evil.example.net.",
		"evil.example.net. 60 IN A 198.51.100.66",
		"www.example.org. 60 IN A 198.51.100.67", // owner is not the end of the chain
	}}
	nx := dnsZone{rcode: dns.RcodeNameError}
	present := dnsZone{records: []string{"new.example.org. 60 IN A 203.0.113.9"}}
	tests := []struct {
		name    string
		servers []dnsZone // nil zone: dead server
		dead    int       // dead servers placed first
		host    string
		family  string
		want    DNSAnswer
		wantErr bool
	}{
		{name: "CNAME chain from the queried name", servers: []dnsZone{chain}, host: "www.example.org", family: "A",
			want: DNSAnswer{CNAMEs: []string{"a.example.net", "b.example.net"}, Addrs: addrs("203.0.113.5")}},
		{name: "AAAA through the chain", servers: []dnsZone{chain}, host: "WWW.Example.org", family: "AAAA",
			want: DNSAnswer{CNAMEs: []string{"a.example.net", "b.example.net"}, Addrs: addrs("2001:db8::5")}},
		{name: "NXDOMAIN", servers: []dnsZone{nx}, host: "new.example.org", family: "A", want: DNSAnswer{NXDomain: true}},
		{name: "cached NXDOMAIN loses to a positive answer", servers: []dnsZone{nx, present}, host: "new.example.org", family: "A",
			want: DNSAnswer{Addrs: addrs("203.0.113.9")}},
		{name: "SERVFAIL is an error", servers: []dnsZone{{rcode: dns.RcodeServerFailure}}, host: "new.example.org", family: "A", wantErr: true},
		{name: "SERVFAIL then answer", servers: []dnsZone{{rcode: dns.RcodeServerFailure}, present}, host: "new.example.org", family: "A",
			want: DNSAnswer{Addrs: addrs("203.0.113.9")}},
		{name: "dead server skipped", dead: 1, servers: []dnsZone{present}, host: "new.example.org", family: "A",
			want: DNSAnswer{Addrs: addrs("203.0.113.9")}},
		{name: "all servers down", dead: 2, host: "new.example.org", family: "A", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var servers []string
			for range tt.dead {
				servers = append(servers, deadServer(t))
			}
			for _, z := range tt.servers {
				servers = append(servers, startDNSServer(t, z))
			}
			got, err := PublicResolver{Servers: servers, Timeout: 500 * time.Millisecond}.Resolve(context.Background(), tt.host, tt.family)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("want error, got %+v", got)
				}
				return
			}
			if err != nil || !slices.Equal(got.CNAMEs, tt.want.CNAMEs) || !slices.Equal(got.Addrs, tt.want.Addrs) || got.NXDomain != tt.want.NXDomain || got.Fallback {
				t.Fatalf("got %+v err %v, want %+v", got, err, tt.want)
			}
		})
	}
}

type stubResolver struct {
	ans   DNSAnswer
	err   error
	calls int
}

func (s *stubResolver) Resolve(context.Context, string, string) (DNSAnswer, error) {
	s.calls++
	return s.ans, s.err
}

func TestFallbackResolver(t *testing.T) {
	down := errors.New("no DNS resolver answered")
	tests := []struct {
		name          string
		primary       *stubResolver
		fallback      *stubResolver
		want          DNSAnswer
		wantErr       error
		fallbackCalls int
	}{
		{"primary answers", &stubResolver{ans: DNSAnswer{Addrs: addrs("203.0.113.1")}}, &stubResolver{}, DNSAnswer{Addrs: addrs("203.0.113.1")}, nil, 0},
		{"primary negative answer is final", &stubResolver{ans: DNSAnswer{NXDomain: true}}, &stubResolver{ans: DNSAnswer{Addrs: addrs("10.1.1.1")}}, DNSAnswer{NXDomain: true}, nil, 0},
		{"primary fails", &stubResolver{err: down}, &stubResolver{ans: DNSAnswer{Addrs: addrs("203.0.113.1")}}, DNSAnswer{Addrs: addrs("203.0.113.1"), Fallback: true}, nil, 1},
		{"both fail: primary error", &stubResolver{err: down}, &stubResolver{err: errors.New("other")}, DNSAnswer{}, down, 1},
		{"an error answer is final", &stubResolver{err: rcodeError{"192.0.2.53:53", "SERVFAIL"}}, &stubResolver{ans: DNSAnswer{Addrs: addrs("203.0.113.1")}}, DNSAnswer{}, ErrDNSAnswered, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FallbackResolver{Primary: tt.primary, Fallback: tt.fallback}.Resolve(context.Background(), "x.example.org", "A")
			if !errors.Is(err, tt.wantErr) || tt.fallback.calls != tt.fallbackCalls || got.Fallback != tt.want.Fallback || got.NXDomain != tt.want.NXDomain || !slices.Equal(got.Addrs, tt.want.Addrs) {
				t.Fatalf("got %+v err %v fallback calls %d", got, err, tt.fallback.calls)
			}
		})
	}
}

// blackholeServer receives queries and never answers, like a firewall that drops port 53.
func blackholeServer(t *testing.T) string {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			if _, _, err := pc.ReadFrom(buf); err != nil {
				return
			}
		}
	}()
	return pc.LocalAddr().String()
}

// Silently dropped public resolvers must leave the system resolver time to answer within the
// check's lookup budget, for both families.
func TestFallbackResolverBlackholedPrimary(t *testing.T) {
	servers := []string{blackholeServer(t), blackholeServer(t), blackholeServer(t)}
	sys := fakeResolver{answers: map[string]DNSAnswer{
		"www.example.org|A":    {Addrs: addrs("203.0.113.10")},
		"www.example.org|AAAA": {},
	}}
	r := FallbackResolver{Primary: PublicResolver{Servers: servers, Timeout: 400 * time.Millisecond}, Fallback: sys}
	c := DomainDNSChecker{Nodes: testIngress, Resolver: r, Timeout: 900 * time.Millisecond}
	start := time.Now()
	got := c.Check(context.Background(), "www.example.org")
	if got.Status == core.DomainDNSError {
		t.Fatalf("status %s reason %s: the fallback never ran", got.Status, got.Reason)
	}
	if !slices.ContainsFunc(got.Warnings, func(w core.DomainDNSWarning) bool { return w.Code == "system_resolver" }) {
		t.Fatalf("warnings %+v", got.Warnings)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("took %s", el)
	}
}

// Public resolvers that answer SERVFAIL (broken DNSSEC, a lame delegation) are reachable: the
// panel host's resolver, which may not validate or may be split-horizon, must not pass the
// check the CA would fail.
func TestFallbackResolverServfailIsFinal(t *testing.T) {
	sf := dnsZone{rcode: dns.RcodeServerFailure}
	servers := []string{startDNSServer(t, sf), startDNSServer(t, sf), startDNSServer(t, sf)}
	sys := &countingResolver{fakeResolver: fakeResolver{answers: map[string]DNSAnswer{
		"www.example.org|A": {Addrs: addrs("203.0.113.10")}, "www.example.org|AAAA": {},
	}}}
	r := FallbackResolver{Primary: PublicResolver{Servers: servers, Timeout: 400 * time.Millisecond}, Fallback: sys}
	got := DomainDNSChecker{Nodes: testIngress, Resolver: r, Timeout: 2 * time.Second}.Check(context.Background(), "www.example.org")
	if got.Status != core.DomainDNSError || got.Reason != "lookup_failed" || sys.calls.Load() != 0 {
		t.Fatalf("status %s reason %s, fallback calls %d", got.Status, got.Reason, sys.calls.Load())
	}
}

type countingResolver struct {
	fakeResolver
	calls atomic.Int32
}

func (c *countingResolver) Resolve(ctx context.Context, host, family string) (DNSAnswer, error) {
	c.calls.Add(1)
	return c.fakeResolver.Resolve(ctx, host, family)
}

// The default never asks the panel host's resolver first: a split-horizon /etc/resolv.conf
// would otherwise "verify" internal answers the CA never sees.
func TestResolverFromSpec(t *testing.T) {
	r, err := ResolverFromSpec("")
	if err != nil {
		t.Fatal(err)
	}
	fb, isFallback := r.(FallbackResolver)
	pub, isPublic := fb.Primary.(PublicResolver)
	if _, sys := fb.Fallback.(SystemResolver); !isFallback || !isPublic || !sys || !slices.Equal(pub.Servers, DefaultDNSServers) {
		t.Fatalf("default resolver = %#v", r)
	}
	if r, err := ResolverFromSpec(" System "); err != nil {
		t.Fatal(err)
	} else if _, ok := r.(SystemResolver); !ok {
		t.Fatalf("system = %#v", r)
	}
	r, err = ResolverFromSpec("192.0.2.53, [2001:db8::53]:5353,198.51.100.53:53")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.(FallbackResolver).Primary.(PublicResolver).Servers; !slices.Equal(got, []string{"192.0.2.53:53", "[2001:db8::53]:5353", "198.51.100.53:53"}) {
		t.Fatalf("servers = %v", got)
	}
	for _, bad := range []string{"dns.google", "1.1.1.1,resolver.example:53", ",", " , "} {
		if _, err := ResolverFromSpec(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// The public resolvers are asked at the same time, so a list of many costs one timeout, not
// one each; and their answers can be joined, for the question where a client may still be
// sent: a changed record is still the old one at some resolvers.
func TestPublicResolversAreAskedTogetherAndCanBeJoined(t *testing.T) {
	old := dnsZone{records: []string{"mesh.example.org. 60 IN A 203.0.113.1"}}
	moved := dnsZone{records: []string{"mesh.example.org. 60 IN A 203.0.113.2"}}
	nx := dnsZone{rcode: dns.RcodeNameError}
	// Four dead servers first: asked in order they would cost four timeouts before an answer.
	servers := []string{"127.0.0.1:1", "127.0.0.1:2", "127.0.0.1:3", "127.0.0.1:4", startDNSServer(t, nx), startDNSServer(t, moved), startDNSServer(t, old)}
	r := PublicResolver{Servers: servers, Timeout: 400 * time.Millisecond}

	start := time.Now()
	ans, err := r.Resolve(context.Background(), "mesh.example.org", "A")
	if err != nil || len(ans.Addrs) != 1 {
		t.Fatalf("resolve: %+v %v", ans, err)
	}
	every, err := r.ResolveEvery(context.Background(), "mesh.example.org", "A")
	if err != nil || !slices.Equal(every.Addrs, addrs("203.0.113.2", "203.0.113.1")) {
		t.Fatalf("joined: %+v %v", every, err)
	}
	if took := time.Since(start); took > 1200*time.Millisecond {
		t.Fatalf("two lookups over seven servers, four of them dead, took %v: they are not asked together", took)
	}
	// Through the fallback wrapper the panel uses, joined too, and not marked as a fallback.
	f := FallbackResolver{Primary: r, Fallback: SystemResolver{}}
	if got, err := f.ResolveEvery(context.Background(), "mesh.example.org", "A"); err != nil || len(got.Addrs) != 2 || got.Fallback {
		t.Fatalf("through the fallback: %+v %v", got, err)
	}
	// Nobody has the name: negative, not an error.
	if got, err := (PublicResolver{Servers: servers[:5], Timeout: 400 * time.Millisecond}).ResolveEvery(context.Background(), "mesh.example.org", "A"); err != nil || len(got.Addrs) != 0 || !got.NXDomain {
		t.Fatalf("negative: %+v %v", got, err)
	}
	// The default list names several operators.
	if len(DefaultDNSServers) < 6 {
		t.Fatalf("default resolvers: %v", DefaultDNSServers)
	}
}
