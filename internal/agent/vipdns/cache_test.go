package vipdns

import (
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestExternalCachePositiveNegativeAndVIPIsolation(t *testing.T) {
	var upstreamHits atomic.Int64
	up := fakeUpstream(t, func(w dns.ResponseWriter, r *dns.Msg) {
		upstreamHits.Add(1)
		m := new(dns.Msg)
		m.SetReply(r)
		q := r.Question[0]
		switch q.Name {
		case "api.example.com.":
			m.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 600}, // clamped to 300s
				A:   net.IPv4(1, 2, 3, 4).To4(),
			}}
		case "missing.example.com.":
			m.Rcode = dns.RcodeNameError
			m.Ns = []dns.RR{&dns.SOA{
				Hdr:    dns.RR_Header{Name: "example.com.", Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 600},
				Ns:     "ns1.example.com.",
				Mbox:   "hostmaster.example.com.",
				Minttl: 600, // clamped to 30s
			}}
		case "shared-name.":
			m.Answer = []dns.RR{&dns.A{
				Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
				A:   net.IPv4(9, 9, 9, 9).To4(),
			}}
		default:
			m.Rcode = dns.RcodeNameError
		}
		_ = w.WriteMsg(m)
	})

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	port := freePort(t)
	s := New(Config{
		Port:           port,
		Upstreams:      func() []string { return []string{up} },
		ForwardTimeout: 2 * time.Second,
		Log:            quietLog(),
	})
	s.cache.now = clock
	defer s.Close()

	srvA := "127.0.0.1:" + strconv.Itoa(port)
	srvB := secondGateway(t, s)
	vipA := netip.MustParseAddr("10.200.1.1")
	if err := s.Apply(map[string]Network{
		"env-a": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}, Names: map[string]netip.Addr{"shared-name": vipA}},
		"env-b": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.2")}},
	}); err != nil {
		t.Fatal(err)
	}

	ask := func(server, qname string, qtype uint16) *dns.Msg {
		q := new(dns.Msg)
		q.SetQuestion(qname, qtype)
		r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(q, server)
		if err != nil {
			t.Fatalf("query %s on %s: %v", qname, server, err)
		}
		return r
	}

	// 1. Positive external cache: second hit served from cache with decremented TTL.
	r1 := ask(srvA, "api.example.com.", dns.TypeA)
	if r1.Rcode != dns.RcodeSuccess || len(r1.Answer) != 1 || upstreamHits.Load() != 1 {
		t.Fatalf("first query rcode=%d answers=%d hits=%d", r1.Rcode, len(r1.Answer), upstreamHits.Load())
	}
	advance(10 * time.Second)
	r2 := ask(srvB, "API.EXAMPLE.COM.", dns.TypeA)
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected cache hit across networks for external name, got %d upstream hits", upstreamHits.Load())
	}
	if r2.Question[0].Name != "API.EXAMPLE.COM." {
		t.Fatalf("question case not preserved: %q", r2.Question[0].Name)
	}
	if ttl := r2.Answer[0].Header().Ttl; ttl != 590 {
		t.Fatalf("cached TTL = %d, want 590 after 10s", ttl)
	}
	// Clamped max positive TTL is 300s: advancing another 295s (total 305s) must expire it.
	advance(295 * time.Second)
	_ = ask(srvA, "api.example.com.", dns.TypeA)
	if upstreamHits.Load() != 2 {
		t.Fatalf("expected positive cache expiry after 300s clamp, upstreamHits=%d", upstreamHits.Load())
	}

	// 2. Negative NXDOMAIN cache clamped to 30s.
	before := upstreamHits.Load()
	nx1 := ask(srvA, "missing.example.com.", dns.TypeA)
	nx2 := ask(srvA, "missing.example.com.", dns.TypeA)
	if nx1.Rcode != dns.RcodeNameError || nx2.Rcode != dns.RcodeNameError || upstreamHits.Load() != before+1 {
		t.Fatalf("negative cache miss: hits=%d want %d", upstreamHits.Load(), before+1)
	}
	advance(31 * time.Second)
	_ = ask(srvA, "missing.example.com.", dns.TypeA)
	if upstreamHits.Load() != before+2 {
		t.Fatalf("expected negative cache expiry after 30s clamp, hits=%d", upstreamHits.Load())
	}

	// 3. Per-environment VIP isolation MUST NOT be broken by external cache!
	// Querying "shared-name." on env-b populates the external cache with 9.9.9.9,
	// yet env-a MUST STILL answer its own VIP 10.200.1.1 authoritatively.
	rb := ask(srvB, "shared-name.", dns.TypeA)
	if len(rb.Answer) != 1 || !rb.Answer[0].(*dns.A).A.Equal(net.IPv4(9, 9, 9, 9).To4()) {
		t.Fatalf("env-b got %v, want external 9.9.9.9", rb.Answer)
	}
	ra := ask(srvA, "shared-name.", dns.TypeA)
	if len(ra.Answer) != 1 || !ra.Answer[0].(*dns.A).A.Equal(vipA.AsSlice()) || !ra.Authoritative {
		t.Fatalf("env-a VIP overridden by external cache! got %v aa=%v", ra.Answer, ra.Authoritative)
	}
}

func TestSingleflightCoalescesConcurrentQueries(t *testing.T) {
	var upstreamHits atomic.Int64
	gate := make(chan struct{})
	firstArrived := make(chan struct{}, 1)
	up := fakeUpstream(t, func(w dns.ResponseWriter, r *dns.Msg) {
		upstreamHits.Add(1)
		select {
		case firstArrived <- struct{}{}:
		default:
		}
		<-gate
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
			A:   net.IPv4(8, 8, 4, 4).To4(),
		}}
		_ = w.WriteMsg(m)
	})

	port := freePort(t)
	s := New(Config{
		Port:           port,
		Upstreams:      func() []string { return []string{up} },
		ForwardTimeout: 3 * time.Second,
		Log:            quietLog(),
	})
	defer s.Close()
	if err := s.Apply(map[string]Network{"a": {Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}); err != nil {
		t.Fatal(err)
	}
	addr := "127.0.0.1:" + strconv.Itoa(port)

	const callers = 32
	var wg sync.WaitGroup
	var okCount atomic.Int64
	for range callers {
		wg.Go(func() {
			q := new(dns.Msg)
			q.SetQuestion("coalesce.example.com.", dns.TypeA)
			r, _, err := (&dns.Client{Timeout: 3 * time.Second}).Exchange(q, addr)
			if err == nil && r != nil && r.Rcode == dns.RcodeSuccess && len(r.Answer) == 1 {
				okCount.Add(1)
			}
		})
	}
	<-firstArrived
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()

	if okCount.Load() != callers {
		t.Fatalf("okCount = %d, want %d", okCount.Load(), callers)
	}
	if hits := upstreamHits.Load(); hits != 1 {
		t.Fatalf("upstreamHits = %d, want 1 (singleflight coalescing)", hits)
	}
}

func TestCanonicalZeroAllocLowercase(t *testing.T) {
	if got := canonical("api.example.com."); got != "api.example.com" {
		t.Fatalf("canonical = %q", got)
	}
	if got := canonical("API.Example.COM."); got != "api.example.com" {
		t.Fatalf("canonical upper = %q", got)
	}
	allocs := testing.AllocsPerRun(100, func() {
		_ = canonical("service.prod.berth.internal.")
	})
	if allocs != 0 {
		t.Fatalf("canonical allocated %.1f times for lowercase input, want 0", allocs)
	}
}

func BenchmarkVIPDNSExternalCacheHit(b *testing.B) {
	s := New(Config{
		Port:      0,
		Upstreams: func() []string { return []string{"1.1.1.1:53"} },
		Log:       quietLog(),
	})
	defer s.Close()
	upstreams := []string{"1.1.1.1:53"}
	key := dnsCacheKey{qname: "api.github.com", qtype: dns.TypeA, qclass: dns.ClassINET, upstreamsFP: fingerprintUpstreams(upstreams)}
	resp := new(dns.Msg)
	resp.SetQuestion("api.github.com.", dns.TypeA)
	resp.Response = true
	resp.Answer = []dns.RR{&dns.A{
		Hdr: dns.RR_Header{Name: "api.github.com.", Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
		A:   net.IPv4(140, 82, 121, 6).To4(),
	}}
	s.cache.put(key, resp)
	req := new(dns.Msg)
	req.SetQuestion("api.github.com.", dns.TypeA)
	l := &listener{}
	netName := "env-bench"
	empty := map[string]netip.Addr{}
	l.network.Store(&netName)
	l.names.Store(&empty)

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			r := s.resolve(l, req, false)
			if r == nil || len(r.Answer) != 1 {
				b.Fatal("unexpected miss")
			}
		}
	})
}
