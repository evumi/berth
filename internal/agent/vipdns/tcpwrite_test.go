package vipdns

import (
	"encoding/binary"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// bigTCPUpstream answers every query over TCP with about 60 KB of TXT data.
func bigTCPUpstream(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &dns.Server{Listener: l, MsgAcceptFunc: acceptAll, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		for range 220 {
			m.Answer = append(m.Answer, &dns.TXT{Hdr: dns.RR_Header{Name: r.Question[0].Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 1}, Txt: []string{strings.Repeat("x", 250)}})
		}
		_ = w.WriteMsg(m)
	})}
	started := make(chan struct{})
	srv.NotifyStartedFunc = func() { close(started) }
	go func() { _ = srv.ActivateAndServe() }()
	<-started
	t.Cleanup(func() { _ = srv.Shutdown() })
	return l.Addr().String()
}

// A TCP client that sends queries and never reads the answers kept its slot (of 64) for good:
// the server had no write deadline, so its handler sat in Write out of reach of the read deadline.
func TestTCPClientThatNeverReadsReleasesItsSlot(t *testing.T) {
	old := tcpWriteTimeout
	tcpWriteTimeout = 300 * time.Millisecond
	t.Cleanup(func() { tcpWriteTimeout = old })
	up := bigTCPUpstream(t)
	port := loopbackPort(t)
	gw := netip.MustParseAddr("127.0.0.1")
	s := New(Config{Port: port, Log: quietLog(), ForwardTimeout: 2 * time.Second, Upstreams: func() []string { return []string{up} }})
	defer s.Close()
	if err := s.Apply(map[string]Network{"env": {Gateways: []netip.Addr{gw}}}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	sem := s.listeners[netip.AddrPortFrom(gw, uint16(port))].tcp.Listener.(*limitListener).sem
	s.mu.Unlock()

	c, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var batch []byte
	for i := range 400 {
		m := new(dns.Msg)
		m.SetQuestion("big"+strconv.Itoa(i)+".example.com.", dns.TypeTXT)
		raw, err := m.Pack()
		if err != nil {
			t.Fatal(err)
		}
		batch = binary.BigEndian.AppendUint16(batch, uint16(len(raw)))
		batch = append(batch, raw...)
	}
	go func() { _, _ = c.Write(batch) }()

	deadline := time.Now().Add(3 * time.Second)
	for len(sem) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(sem) != 1 {
		t.Fatal("the connection was never accepted")
	}
	// Far less than the 10 s connection limit: the write deadline ends it.
	deadline = time.Now().Add(5 * time.Second)
	for len(sem) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if len(sem) != 0 {
		t.Fatal("a client that never reads kept its connection slot")
	}
}

func TestLimitConnWriteDeadline(t *testing.T) {
	old := tcpWriteTimeout
	tcpWriteTimeout = 100 * time.Millisecond
	t.Cleanup(func() { tcpWriteTimeout = old })
	a, b := net.Pipe() // writes block until the peer reads
	defer b.Close()
	released := make(chan struct{})
	c := &limitConn{Conn: a, release: func() { close(released) }, deadline: time.Now().Add(time.Minute)}
	errc := make(chan error, 1)
	go func() { _, err := c.Write([]byte("answer")); errc <- err }()
	select {
	case err := <-errc:
		if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
			t.Fatalf("err = %v, want a timeout", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a write to a peer that never reads did not time out")
	}
	select {
	case <-released:
	default:
		t.Fatal("a failed write left the connection open")
	}
	// The connection's own deadline still bounds a write.
	a2, b2 := net.Pipe()
	defer b2.Close()
	tcpWriteTimeout = time.Minute
	c2 := &limitConn{Conn: a2, release: func() {}, deadline: time.Now().Add(100 * time.Millisecond)}
	start := time.Now()
	if _, err := c2.Write([]byte("answer")); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("write past the connection deadline: %v after %v", err, time.Since(start))
	}
}
