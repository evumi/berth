package vipdns

import (
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// blockingUpstream answers "fast." at once and holds every other name until release is closed.
func blockingUpstream(t *testing.T, release <-chan struct{}) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &dns.Server{PacketConn: pc, MsgAcceptFunc: acceptAll, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		if !strings.HasPrefix(r.Question[0].Name, "fast.") {
			<-release
		}
		m := new(dns.Msg)
		m.SetReply(r)
		m.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 1}, A: markerIP}}
		_ = w.WriteMsg(m)
	})}
	started := make(chan struct{})
	srv.NotifyStartedFunc = func() { close(started) }
	go func() { _ = srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() { _ = srv.Shutdown() })
	return pc.LocalAddr().String()
}

// Eight environments with the per-network limit of slow lookups each used the whole pool of
// 512, and a ninth got SERVFAIL for every name. The pool follows the number of networks.
func TestForwardPoolGrowsWithTheNetworks(t *testing.T) {
	release := make(chan struct{})
	up := blockingUpstream(t, release)
	s := New(Config{Port: loopbackPort(t), Log: quietLog(), ForwardTimeout: 10 * time.Second, Upstreams: func() []string { return []string{up} }})
	defer s.Close()
	nets := map[string]Network{}
	for i := range 9 {
		nets["env"+strconv.Itoa(i)] = Network{} // no gateways: only the forward slots are of interest
	}
	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	q := func(name string) *dns.Msg {
		m := new(dns.Msg)
		m.SetQuestion(name, dns.TypeA)
		return m
	}
	var wg sync.WaitGroup
	for i := range 8 {
		for j := range 64 {
			wg.Go(func() {
				s.forward(q("slow"+strconv.Itoa(i)+"-"+strconv.Itoa(j)+".example.com."), false, "env"+strconv.Itoa(i))
			})
		}
	}
	defer func() {
		close(release)
		wg.Wait()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for s.active.Load() < 512 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := s.active.Load(); got != 512 {
		t.Fatalf("%d forwards in flight, want 512", got)
	}
	if r := s.forward(q("fast.example.com."), false, "env8"); r.Rcode != dns.RcodeSuccess {
		t.Fatalf("a ninth network got rcode %s while the others were busy", dns.RcodeToString[r.Rcode])
	}
	// A network that is gone gives its share back, and an explicit limit stays fixed.
	if err := s.Apply(map[string]Network{"env0": {}}); err != nil {
		t.Fatal(err)
	}
	if got := s.limit.Load(); got != defaultInflight {
		t.Fatalf("limit after the networks went = %d, want %d", got, defaultInflight)
	}
	fixed := New(Config{Port: loopbackPort(t), Log: quietLog(), MaxInflight: 3})
	defer fixed.Close()
	if err := fixed.Apply(nets); err != nil {
		t.Fatal(err)
	}
	if got := fixed.limit.Load(); got != 3 {
		t.Fatalf("explicit limit changed to %d", got)
	}
}

func TestForwardPoolIsBounded(t *testing.T) {
	s := New(Config{Port: loopbackPort(t), Log: quietLog()})
	defer s.Close()
	nets := map[string]Network{}
	for i := range 500 {
		nets["env"+strconv.Itoa(i)] = Network{}
	}
	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	if got := s.limit.Load(); got != maxPooledInflight {
		t.Fatalf("limit = %d, want %d", got, maxPooledInflight)
	}
}
