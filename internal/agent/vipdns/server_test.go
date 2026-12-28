package vipdns

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// freePort is a port free for UDP and TCP on 127.0.0.1.
func freePort(t *testing.T) int {
	t.Helper()
	for range 50 {
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := pc.LocalAddr().(*net.UDPAddr).Port
		pc.Close()
		l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			l.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

// A second bridge needs another IPv4 socket pair. Where 127.0.0.2 is not
// configured, give Apply an existing listener on a second port of 127.0.0.1.
func secondGateway(t *testing.T, s *Server) string {
	t.Helper()
	ap := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.2"), uint16(s.cfg.Port))
	probe, err := net.ListenPacket("udp4", "127.0.0.2:0")
	if err == nil {
		probe.Close()
		return ap.String()
	}
	if !errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Fatal(err)
	}
	port := freePort(t)
	for port == s.cfg.Port {
		port = freePort(t)
	}
	local := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
	l, err := s.open(local, "", "pending", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.listeners[ap] = l
	return local.String()
}

// fakeUpstream runs a miekg/dns server on UDP and TCP at the same loopback port.
func fakeUpstream(t *testing.T, h func(w dns.ResponseWriter, r *dns.Msg)) string {
	t.Helper()
	addr := "127.0.0.1:" + strconv.Itoa(freePort(t))
	pc, err := net.ListenPacket("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	for _, srv := range []*dns.Server{
		{PacketConn: pc, Handler: dns.HandlerFunc(h), MsgAcceptFunc: acceptAll},
		{Listener: l, Handler: dns.HandlerFunc(h), MsgAcceptFunc: acceptAll},
	} {
		started := make(chan struct{})
		srv.NotifyStartedFunc = func() { close(started) }
		go func() { _ = srv.ActivateAndServe() }()
		<-started
		t.Cleanup(func() { _ = srv.Shutdown() })
	}
	return addr
}

func acceptAll(dns.Header) dns.MsgAcceptAction { return dns.MsgAccept }

var markerIP = net.IPv4(9, 9, 9, 9).To4()

// marker answers "elsewhere." and "big." (truncated over UDP), NXDOMAIN otherwise.
func markerHandler(w dns.ResponseWriter, r *dns.Msg) {
	m := new(dns.Msg)
	m.SetReply(r)
	q := r.Question[0]
	_, isTCP := w.RemoteAddr().(*net.TCPAddr)
	switch {
	case q.Name == "big." && !isTCP:
		m.Truncated = true
	case q.Name == "elsewhere." || q.Name == "big.":
		m.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: markerIP}}
	default:
		m.Rcode = dns.RcodeNameError
	}
	if opt := r.IsEdns0(); opt != nil {
		m.SetEdns0(opt.UDPSize(), opt.Do())
	}
	_ = w.WriteMsg(m)
}

func servfailHandler(w dns.ResponseWriter, r *dns.Msg) {
	m := new(dns.Msg)
	m.SetRcode(r, dns.RcodeServerFailure)
	_ = w.WriteMsg(m)
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestServer(t *testing.T) {
	marker := fakeUpstream(t, markerHandler)
	failing := fakeUpstream(t, servfailHandler)
	dead := "127.0.0.1:" + strconv.Itoa(freePort(t))

	var upstreams atomic.Pointer[[]string]
	port := freePort(t)
	s := New(Config{
		Port:           port,
		Upstreams:      func() []string { return *upstreams.Load() },
		ForwardTimeout: 500 * time.Millisecond,
		Log:            quietLog(),
	})
	t.Cleanup(func() { _ = s.Close() })

	srvB := secondGateway(t, s)
	vip1 := netip.MustParseAddr("10.200.0.1")
	vip2 := netip.MustParseAddr("10.200.0.2")
	err := s.Apply(map[string]Network{
		"env-a": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1")},
			Names: map[string]netip.Addr{"redis": vip1, "redis.prod.berth.internal": vip1}},
		"env-b": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.2")},
			Names: map[string]netip.Addr{"only-b": vip2, "Mixed.Case.": vip2}},
	})
	if err != nil {
		t.Fatal(err)
	}

	srvA := "127.0.0.1:" + strconv.Itoa(port)

	tests := []struct {
		name      string
		server    string
		net       string
		qname     string
		qtype     uint16
		edns      bool
		upstreams []string
		rcode     int
		answer    net.IP // nil: no answers
		aa        bool
	}{
		{name: "known A", server: srvA, qname: "redis.", qtype: dns.TypeA, rcode: dns.RcodeSuccess, answer: vip1.AsSlice(), aa: true},
		{name: "search slug", server: srvA, qname: "redis." + SearchDomain + ".", qtype: dns.TypeA, rcode: dns.RcodeSuccess, answer: vip1.AsSlice(), aa: true},
		{name: "search service FQDN", server: srvA, qname: "redis.prod.berth.internal." + SearchDomain + ".", qtype: dns.TypeA, rcode: dns.RcodeSuccess, answer: vip1.AsSlice(), aa: true},
		{name: "search AAAA", server: srvA, qname: "redis." + SearchDomain + ".", qtype: dns.TypeAAAA, rcode: dns.RcodeSuccess, aa: true},
		{name: "search TCP", server: srvA, net: "tcp", qname: "redis." + SearchDomain + ".", qtype: dns.TypeA, rcode: dns.RcodeSuccess, answer: vip1.AsSlice(), aa: true},
		{name: "search public name falls back without upstream", server: srvA, qname: "elsewhere." + SearchDomain + ".", qtype: dns.TypeA, upstreams: []string{marker}, rcode: dns.RcodeNameError, aa: true},
		{name: "search cannot cross environments", server: srvA, qname: "only-b." + SearchDomain + ".", qtype: dns.TypeA, upstreams: []string{marker}, rcode: dns.RcodeNameError, aa: true},
		{name: "known A fqdn-ish", server: srvA, qname: "redis.prod.berth.internal.", qtype: dns.TypeA, rcode: dns.RcodeSuccess, answer: vip1.AsSlice(), aa: true},
		{name: "known AAAA nodata", server: srvA, qname: "redis.", qtype: dns.TypeAAAA, upstreams: []string{marker}, rcode: dns.RcodeSuccess, aa: true},
		{name: "known MX nodata", server: srvA, qname: "redis.", qtype: dns.TypeMX, upstreams: []string{marker}, rcode: dns.RcodeSuccess, aa: true},
		{name: "case insensitive", server: srvA, qname: "ReDiS.", qtype: dns.TypeA, rcode: dns.RcodeSuccess, answer: vip1.AsSlice(), aa: true},
		{name: "configured name with case and dot", server: srvB, qname: "mixed.CASE.", qtype: dns.TypeA, rcode: dns.RcodeSuccess, answer: vip2.AsSlice(), aa: true},
		{name: "known over TCP", server: srvB, net: "tcp", qname: "only-b.", qtype: dns.TypeA, rcode: dns.RcodeSuccess, answer: vip2.AsSlice(), aa: true},
		{name: "EDNS0 echoed", server: srvA, qname: "redis.", qtype: dns.TypeA, edns: true, rcode: dns.RcodeSuccess, answer: vip1.AsSlice(), aa: true},
		{name: "other network name forwarded", server: srvA, qname: "only-b.", qtype: dns.TypeA, upstreams: []string{marker}, rcode: dns.RcodeNameError},
		{name: "other network name forwarded reverse", server: srvB, qname: "redis.", qtype: dns.TypeA, upstreams: []string{marker}, rcode: dns.RcodeNameError},
		{name: "unknown forwarded", server: srvA, qname: "elsewhere.", qtype: dns.TypeA, upstreams: []string{marker}, rcode: dns.RcodeSuccess, answer: markerIP},
		{name: "unknown forwarded EDNS0", server: srvA, qname: "elsewhere.", qtype: dns.TypeA, edns: true, upstreams: []string{marker}, rcode: dns.RcodeSuccess, answer: markerIP},
		{name: "servfail then ok", server: srvA, qname: "elsewhere.", qtype: dns.TypeA, upstreams: []string{failing, marker}, rcode: dns.RcodeSuccess, answer: markerIP},
		{name: "dead then ok", server: srvA, qname: "elsewhere.", qtype: dns.TypeA, upstreams: []string{dead, marker}, rcode: dns.RcodeSuccess, answer: markerIP},
		{name: "all upstreams fail", server: srvA, qname: "elsewhere.", qtype: dns.TypeA, upstreams: []string{dead, failing}, rcode: dns.RcodeServerFailure},
		{name: "no upstreams", server: srvA, qname: "elsewhere.", qtype: dns.TypeA, rcode: dns.RcodeServerFailure},
		{name: "forward over TCP", server: srvA, net: "tcp", qname: "elsewhere.", qtype: dns.TypeA, upstreams: []string{marker}, rcode: dns.RcodeSuccess, answer: markerIP},
		{name: "truncated UDP retried over TCP", server: srvA, qname: "big.", qtype: dns.TypeA, upstreams: []string{marker}, rcode: dns.RcodeSuccess, answer: markerIP},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ups := tc.upstreams
			upstreams.Store(&ups)
			q := new(dns.Msg)
			q.SetQuestion(tc.qname, tc.qtype)
			if tc.edns {
				q.SetEdns0(1232, true)
			}
			c := &dns.Client{Net: tc.net, Timeout: 3 * time.Second}
			if c.Net == "" {
				c.Net = "udp"
			}
			r, _, err := c.Exchange(q, tc.server)
			if err != nil {
				t.Fatal(err)
			}
			if r.Id != q.Id {
				t.Errorf("id = %d, want %d", r.Id, q.Id)
			}
			if r.Rcode != tc.rcode {
				t.Errorf("rcode = %s, want %s", dns.RcodeToString[r.Rcode], dns.RcodeToString[tc.rcode])
			}
			if r.Authoritative != tc.aa {
				t.Errorf("aa = %v, want %v", r.Authoritative, tc.aa)
			}
			if len(r.Question) != 1 || r.Question[0].Name != tc.qname {
				t.Errorf("question = %v, want echo of %s", r.Question, tc.qname)
			}
			if tc.aa && !r.RecursionAvailable {
				t.Error("RA not set")
			}
			if tc.answer == nil {
				if len(r.Answer) != 0 {
					t.Errorf("answers = %v, want none", r.Answer)
				}
			} else {
				if len(r.Answer) != 1 {
					t.Fatalf("answers = %v, want one", r.Answer)
				}
				a, ok := r.Answer[0].(*dns.A)
				if !ok || !a.A.Equal(tc.answer) {
					t.Errorf("answer = %v, want %v", r.Answer[0], tc.answer)
				}
				if tc.aa && a.Hdr.Ttl != defaultTTL {
					t.Errorf("ttl = %d, want %d", a.Hdr.Ttl, defaultTTL)
				}
			}
			if gotEDNS := r.IsEdns0() != nil; gotEDNS != tc.edns {
				t.Errorf("edns in reply = %v, want %v", gotEDNS, tc.edns)
			}
		})
	}

	t.Run("apply removing a network closes its listener", func(t *testing.T) {
		err := s.Apply(map[string]Network{
			"env-a": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")},
				Names: map[string]netip.Addr{"redis": vip2}},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Kept listener sees the swapped table.
		q := new(dns.Msg)
		q.SetQuestion("redis.", dns.TypeA)
		r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(q, srvA)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Answer) != 1 || !r.Answer[0].(*dns.A).A.Equal(vip2.AsSlice()) {
			t.Errorf("after swap answer = %v, want %s", r.Answer, vip2)
		}
		// Removed listener's port is free again for both protocols.
		pc, err := net.ListenPacket("udp4", srvB)
		if err != nil {
			t.Fatalf("udp %s still bound: %v", srvB, err)
		}
		pc.Close()
		l, err := net.Listen("tcp4", srvB)
		if err != nil {
			t.Fatalf("tcp %s still bound: %v", srvB, err)
		}
		l.Close()
	})
}

func TestApplyReportsFailedListener(t *testing.T) {
	port := freePort(t)
	busy, err := net.ListenPacket("udp4", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	s := New(Config{Port: port, Log: quietLog()})
	defer s.Close()
	healthy := secondGateway(t, s)
	err = s.Apply(map[string]Network{
		"ok":   {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.2")}, Names: map[string]netip.Addr{"x": netip.MustParseAddr("10.0.0.1")}},
		"busy": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
	})
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("want error for busy listener, got %v", err)
	}
	q := new(dns.Msg)
	q.SetQuestion("x.", dns.TypeA)
	r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(q, healthy)
	if err != nil || len(r.Answer) != 1 {
		t.Fatalf("healthy listener not serving: %v %v", r, err)
	}
}

func TestForwardLimit(t *testing.T) {
	release := make(chan struct{})
	slow := fakeUpstream(t, func(w dns.ResponseWriter, r *dns.Msg) {
		<-release
		markerHandler(w, r)
	})
	port := freePort(t)
	s := New(Config{Port: port, MaxInflight: 1, ForwardTimeout: 3 * time.Second,
		Upstreams: func() []string { return []string{slow} }, Log: quietLog()})
	defer s.Close()
	if err := s.Apply(map[string]Network{"a": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}); err != nil {
		t.Fatal(err)
	}
	addr := "127.0.0.1:" + strconv.Itoa(port)
	first := make(chan *dns.Msg, 1)
	go func() {
		q := new(dns.Msg)
		q.SetQuestion("elsewhere.", dns.TypeA)
		r, _, _ := (&dns.Client{Timeout: 5 * time.Second}).Exchange(q, addr)
		first <- r
	}()
	// Wait until the first forward holds the only slot.
	deadline := time.Now().Add(2 * time.Second)
	for s.active.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	q := new(dns.Msg)
	q.SetQuestion("other.", dns.TypeA)
	r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(q, addr)
	if err != nil {
		t.Fatal(err)
	}
	if r.Rcode != dns.RcodeServerFailure {
		t.Errorf("over limit rcode = %s, want SERVFAIL", dns.RcodeToString[r.Rcode])
	}
	close(release)
	if r := <-first; r == nil || r.Rcode != dns.RcodeSuccess {
		t.Errorf("first forward = %v", r)
	}
}

// Only plain queries with one question are answered or relayed: a message with several
// questions or another opcode (UPDATE, NOTIFY) gets an error and never reaches the upstream.
func TestOnlyPlainQueriesRelayed(t *testing.T) {
	var got atomic.Int32
	up := fakeUpstream(t, func(w dns.ResponseWriter, r *dns.Msg) {
		got.Add(1)
		m := new(dns.Msg)
		m.SetReply(r)
		_ = w.WriteMsg(m)
	})
	port := freePort(t)
	s := New(Config{Port: port, Upstreams: func() []string { return []string{up} }, Log: quietLog()})
	defer s.Close()
	if err := s.Apply(map[string]Network{"a": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		Names: map[string]netip.Addr{"redis": netip.MustParseAddr("10.0.0.1")}}}); err != nil {
		t.Fatal(err)
	}
	addr := "127.0.0.1:" + strconv.Itoa(port)
	two := new(dns.Msg)
	two.SetQuestion("redis.", dns.TypeA)
	two.Question = append(two.Question, dns.Question{Name: "elsewhere.", Qtype: dns.TypeAAAA, Qclass: dns.ClassINET})
	upd := new(dns.Msg)
	upd.SetUpdate("example.")
	notify := new(dns.Msg)
	notify.SetNotify("example.")
	for _, c := range []struct {
		name  string
		msg   *dns.Msg
		rcode int
	}{{"two questions", two, dns.RcodeFormatError}, {"update", upd, dns.RcodeNotImplemented}, {"notify", notify, dns.RcodeNotImplemented}} {
		r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(c.msg, addr)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if r.Rcode != c.rcode || len(r.Answer) != 0 {
			t.Errorf("%s: rcode=%s answers=%d", c.name, dns.RcodeToString[r.Rcode], len(r.Answer))
		}
	}
	if got.Load() != 0 {
		t.Fatalf("%d messages relayed to the upstream", got.Load())
	}
	// An ordinary query still is.
	q := new(dns.Msg)
	q.SetQuestion("elsewhere.", dns.TypeA)
	if _, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(q, addr); err != nil || got.Load() != 1 {
		t.Fatalf("plain query: %v, relayed %d", err, got.Load())
	}
}

// One environment flooding its gateway uses its own forward slots, not the shared pool: another
// environment's queries are still relayed.
func TestForwardSlotsPerNetwork(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	up := fakeUpstream(t, func(w dns.ResponseWriter, r *dns.Msg) {
		if strings.HasPrefix(r.Question[0].Name, "slow") {
			started <- struct{}{}
			<-release
		}
		m := new(dns.Msg)
		m.SetReply(r)
		_ = w.WriteMsg(m)
	})
	port := freePort(t)
	s := New(Config{Port: port, Upstreams: func() []string { return []string{up} }, Log: quietLog(), ForwardTimeout: 5 * time.Second,
		MaxInflight: 8, MaxInflightPerNetwork: 2})
	defer s.Close()
	defer close(release)
	srvA := "127.0.0.1:" + strconv.Itoa(port)
	srvB := secondGateway(t, s)
	if err := s.Apply(map[string]Network{
		"a": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		"b": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.2")}},
	}); err != nil {
		t.Fatal(err)
	}
	ask := func(gw, name string) *dns.Msg {
		q := new(dns.Msg)
		q.SetQuestion(name, dns.TypeA)
		r, _, err := (&dns.Client{Timeout: 3 * time.Second}).Exchange(q, gw)
		if err != nil {
			return nil
		}
		return r
	}
	for i := range 2 {
		go ask(srvA, "slow"+strconv.Itoa(i)+".")
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("upstream did not receive both queries")
		}
	}
	if r := ask(srvA, "fast."); r == nil || r.Rcode != dns.RcodeServerFailure {
		t.Fatalf("network a over its limit: %v", r)
	}
	if r := ask(srvB, "fast."); r == nil || r.Rcode != dns.RcodeSuccess {
		t.Fatalf("network b starved by network a: %v", r)
	}
}

func TestCloseIdempotentAndApplyAfterClose(t *testing.T) {
	s := New(Config{Port: freePort(t), Log: quietLog()})
	if err := s.Apply(map[string]Network{"a": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(nil); err == nil {
		t.Error("apply after close should fail")
	}
}

// The per-network forward slots of a network that is gone are dropped.
func TestPerNetworkSlotsPruned(t *testing.T) {
	s := New(Config{Port: 0})
	defer s.Close()
	_ = s.netSlots("berth-env-a")
	_ = s.netSlots("berth-env-b")
	if err := s.Apply(map[string]Network{"berth-env-b": {}}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.netInflight["berth-env-a"]; ok || len(s.netInflight) != 1 {
		t.Fatalf("slots %v", len(s.netInflight))
	}
}
