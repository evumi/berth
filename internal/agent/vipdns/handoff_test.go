package vipdns

import (
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func aQuery(name string) *dns.Msg {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), dns.TypeA)
	return m
}

func answerIP(t *testing.T, resp *dns.Msg) string {
	t.Helper()
	if resp == nil || len(resp.Answer) != 1 {
		t.Fatalf("answer: %v", resp)
	}
	return resp.Answer[0].(*dns.A).A.String()
}

// Queries sent while the agent restarts wait in the kernel queues and are answered by the
// restored server, with the names it had.
func TestHandoffRestore(t *testing.T) {
	port := freePort(t)
	gw := netip.MustParseAddr("127.0.0.1")
	addr := netip.AddrPortFrom(gw, uint16(port)).String()
	s := New(Config{Port: port})
	nets := map[string]Network{"envnet": {Gateways: []netip.Addr{gw}, Names: map[string]netip.Addr{"redis": netip.MustParseAddr("10.1.0.5")}}}
	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	udp := &dns.Client{Net: "udp", Timeout: 2 * time.Second}
	tcp := &dns.Client{Net: "tcp", Timeout: 2 * time.Second}
	if r, _, err := udp.Exchange(aQuery("redis"), addr); err != nil || answerIP(t, r) != "10.1.0.5" {
		t.Fatalf("before: %v", err)
	}

	files, state, err := s.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || !strings.Contains(string(state), "envnet") {
		t.Fatalf("handoff: %d files, %s", len(files), state)
	}
	if err := s.Apply(nets); err == nil {
		t.Fatal("a handed-off server still applies")
	}
	_ = s.Close()

	// Nobody serves now: a datagram and a TCP query are queued.
	uc, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()
	pending := &dns.Conn{Conn: uc}
	q := aQuery("redis.")
	if err := pending.WriteMsg(q); err != nil {
		t.Fatal(err)
	}
	tc, err := tcp.Dial(addr)
	if err != nil {
		t.Fatalf("tcp dial during handoff: %v", err)
	}
	defer tc.Close()
	tq := aQuery("redis")
	if err := tc.WriteMsg(tq); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	r2, err := Restore(Config{Port: port}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	_ = uc.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err := pending.ReadMsg()
	if err != nil || resp.Id != q.Id || answerIP(t, resp) != "10.1.0.5" {
		t.Fatalf("queued datagram: %v %v", resp, err)
	}
	_ = tc.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err = tc.ReadMsg()
	if err != nil || resp.Id != tq.Id || answerIP(t, resp) != "10.1.0.5" {
		t.Fatalf("queued tcp query: %v %v", resp, err)
	}
	// Apply keeps the inherited sockets and swaps the names.
	nets["envnet"].Names["redis"] = netip.MustParseAddr("10.1.0.6")
	if err := r2.Apply(nets); err != nil {
		t.Fatal(err)
	}
	if r, _, err := udp.Exchange(aQuery("redis"), addr); err != nil || answerIP(t, r) != "10.1.0.6" {
		t.Fatalf("after apply: %v", err)
	}
	// Removing the network closes the inherited sockets.
	if err := r2.Apply(nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := tcp.Exchange(aQuery("redis"), addr); err == nil {
		t.Fatal("removed listener still answers")
	}
}

func TestRestoreRejectsMismatchedSockets(t *testing.T) {
	port := freePort(t)
	gw := netip.MustParseAddr("127.0.0.1")
	s := New(Config{Port: port})
	if err := s.Apply(map[string]Network{"n": {Gateways: []netip.Addr{gw}}}); err != nil {
		t.Fatal(err)
	}
	files, state, err := s.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	// The state claims another address: the sockets are closed, not served.
	state = []byte(strings.ReplaceAll(string(state), "127.0.0.1", "127.0.0.2"))
	r, err := Restore(Config{Port: port}, files, state)
	if err == nil {
		t.Fatal("mismatched sockets accepted")
	}
	defer r.Close()
	for _, f := range files {
		if _, err := f.Stat(); err == nil {
			t.Fatal("file left open")
		}
	}
	r3, err := Restore(Config{}, nil, []byte("nope"))
	if err == nil {
		t.Fatal("malformed state accepted")
	}
	_ = r3.Close()
}
