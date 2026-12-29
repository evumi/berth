package vipdns

import (
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func addressQuery(name string) *dns.Msg {
	m := new(dns.Msg)
	m.SetQuestion(name, dns.TypeA)
	return m
}

func addressReply(r *dns.Msg, ip string) *dns.Msg {
	m := new(dns.Msg)
	m.SetReply(r)
	m.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: net.ParseIP(ip).To4()}}
	return m
}

// What one network asks, and how, must not decide what another network is answered.
func TestForwardKeepsNetworksApart(t *testing.T) {
	up := fakeUpstream(t, func(w dns.ResponseWriter, r *dns.Msg) {
		ip := "192.0.2.1"
		if o := r.IsEdns0(); o != nil && len(o.Option) > 0 {
			ip = "198.51.100.1" // the answer for the client subnet the query names
		}
		m := addressReply(r, ip)
		if !r.RecursionDesired {
			m.Answer = nil // a resolver only refers a query like this to other servers
		}
		_ = w.WriteMsg(m)
	})
	for name, change := range map[string]func(*dns.Msg){
		"no recursion": func(m *dns.Msg) { m.RecursionDesired = false },
		"client subnet": func(m *dns.Msg) {
			m.SetEdns0(1232, false)
			m.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_SUBNET{Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: 24, Address: net.IPv4(203, 0, 113, 0).To4()}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := New(Config{Upstreams: func() []string { return []string{up} }, Log: quietLog()})
			defer s.Close()
			q := addressQuery("api.example.com.")
			change(q)
			s.forward(q, false, "net-a")
			got := s.forward(addressQuery("api.example.com."), false, "net-b")
			if len(got.Answer) != 1 || got.Answer[0].(*dns.A).A.String() != "192.0.2.1" {
				t.Fatalf("net-b was answered with what net-a asked for: %v", got.Answer)
			}
		})
	}
}

func TestForwardConcurrentLookupsSurviveDeadResolver(t *testing.T) {
	dead := fakeUpstream(t, func(dns.ResponseWriter, *dns.Msg) {})
	up := fakeUpstream(t, func(w dns.ResponseWriter, r *dns.Msg) { _ = w.WriteMsg(addressReply(r, "192.0.2.1")) })
	s := New(Config{Upstreams: func() []string { return []string{dead, up} }, ForwardTimeout: 500 * time.Millisecond, Log: quietLog()})
	defer s.Close()
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if r := s.forward(addressQuery("api.example.com."), false, "net-a"); len(r.Answer) != 1 {
				t.Errorf("rcode %s although the second resolver answers", dns.RcodeToString[r.Rcode])
			}
		})
	}
	wg.Wait()
}

// The source port is half of what an off-path attacker has to guess to forge an answer.
func TestForwardUsesFreshSourcePorts(t *testing.T) {
	var mu sync.Mutex
	ports := map[string]bool{}
	up := fakeUpstream(t, func(w dns.ResponseWriter, r *dns.Msg) {
		mu.Lock()
		ports[w.RemoteAddr().String()] = true
		mu.Unlock()
		_ = w.WriteMsg(addressReply(r, "192.0.2.1"))
	})
	s := New(Config{Upstreams: func() []string { return []string{up} }, Log: quietLog()})
	defer s.Close()
	for i := range 30 {
		s.forward(addressQuery("n"+strconv.Itoa(i)+".example.com."), false, "net-a")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ports) < 20 { // the system may hand out a port twice
		t.Fatalf("30 lookups used %d source ports", len(ports))
	}
}
