package netfwd

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

func TestProxyProtocolV2WireFormat(t *testing.T) {
	// IPv4: 16 byte header + 12 byte address block = 28 bytes.
	src4 := netip.MustParseAddrPort("203.0.113.42:54321")
	dst4 := netip.MustParseAddrPort("198.51.100.7:25565")
	hdr4 := EncodeProxyV2(src4, dst4)
	if len(hdr4) != 28 {
		t.Fatalf("IPv4 header len = %d, want 28", len(hdr4))
	}
	if !bytes.Equal(hdr4[:12], proxyV2Sig[:]) {
		t.Fatalf("bad signature: %x", hdr4[:12])
	}
	if hdr4[12] != 0x21 || hdr4[13] != 0x11 || binary.BigEndian.Uint16(hdr4[14:16]) != 12 {
		t.Fatalf("bad ver/cmd/fam/len: %x", hdr4[12:16])
	}
	if !bytes.Equal(hdr4[16:20], []byte{203, 0, 113, 42}) || !bytes.Equal(hdr4[20:24], []byte{198, 51, 100, 7}) {
		t.Fatalf("bad IPv4 addrs: %x", hdr4[16:24])
	}
	if binary.BigEndian.Uint16(hdr4[24:26]) != 54321 || binary.BigEndian.Uint16(hdr4[26:28]) != 25565 {
		t.Fatalf("bad ports: %x", hdr4[24:28])
	}

	// IPv4-mapped IPv6 unmaps cleanly to IPv4 format.
	mappedSrc := netip.MustParseAddrPort("[::ffff:203.0.113.42]:54321")
	mappedDst := netip.MustParseAddrPort("[::ffff:198.51.100.7]:25565")
	if !bytes.Equal(EncodeProxyV2(mappedSrc, mappedDst), hdr4) {
		t.Fatal("IPv4-in-IPv6 did not unmap to IPv4 header")
	}

	// IPv6: 16 byte header + 36 byte address block = 52 bytes.
	src6 := netip.MustParseAddrPort("[2001:db8::1]:12345")
	dst6 := netip.MustParseAddrPort("[2001:db8::2]:1883")
	hdr6 := EncodeProxyV2(src6, dst6)
	if len(hdr6) != 52 {
		t.Fatalf("IPv6 header len = %d, want 52", len(hdr6))
	}
	if hdr6[12] != 0x21 || hdr6[13] != 0x21 || binary.BigEndian.Uint16(hdr6[14:16]) != 36 {
		t.Fatalf("bad IPv6 ver/cmd/fam/len: %x", hdr6[12:16])
	}
	if binary.BigEndian.Uint16(hdr6[48:50]) != 12345 || binary.BigEndian.Uint16(hdr6[50:52]) != 1883 {
		t.Fatalf("bad IPv6 ports: %x", hdr6[48:52])
	}
}

func startTaggedEcho(t *testing.T, tag string) (netip.AddrPort, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				defer conn.Close()
				buf := make([]byte, 1024)
				for {
					n, err := conn.Read(buf)
					if n > 0 {
						_, _ = conn.Write(append([]byte(tag+":"), buf[:n]...))
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	ap := ln.Addr().(*net.TCPAddr).AddrPort()
	return ap, func() {
		_ = ln.Close()
	}
}

func freeTCPAddr(t *testing.T) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ap := ln.Addr().(*net.TCPAddr).AddrPort()
	_ = ln.Close()
	return ap
}

func TestLeastConnBalancingAndZeroDowntimeSwitch(t *testing.T) {
	b1, stop1 := startTaggedEcho(t, "B1")
	defer stop1()
	b2, stop2 := startTaggedEcho(t, "B2")
	defer stop2()
	b3, stop3 := startTaggedEcho(t, "B3")
	defer stop3()

	listen := freeTCPAddr(t)
	f := New(Config{})
	defer f.Close()

	if err := f.Apply([]RouteSpec{{
		Key:      "pubtcp|pp_1",
		Listen:   listen,
		Backends: []netip.AddrPort{b1, b2},
		Balance:  "least_conn",
	}}); err != nil {
		t.Fatal(err)
	}

	exchange := func(c net.Conn, msg string) string {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 64)
		n, err := c.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		return string(buf[:n])
	}

	// Open 1st connection -> lands on one backend (say B1), keep it open.
	c1, err := net.Dial("tcp", listen.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	r1 := exchange(c1, "hi1")

	// Open 2nd connection while c1 is still active -> least_conn MUST choose the OTHER backend!
	c2, err := net.Dial("tcp", listen.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	r2 := exchange(c2, "hi2")
	if r1[:2] == r2[:2] {
		t.Fatalf("least_conn sent both active connections to same backend: %q and %q", r1, r2)
	}

	// Zero-downtime deployment switch: replace [b1, b2] with [b3] while c1 & c2 stay open!
	if err := f.Apply([]RouteSpec{{
		Key:      "pubtcp|pp_1",
		Listen:   listen,
		Backends: []netip.AddrPort{b3},
		Balance:  "least_conn",
	}}); err != nil {
		t.Fatal(err)
	}

	// Existing connections c1 and c2 MUST continue talking to their original backends!
	if got := exchange(c1, "still-alive"); got[:2] != r1[:2] {
		t.Fatalf("c1 broke or switched mid-stream: got %q, want prefix %q", got, r1[:2])
	}
	if got := exchange(c2, "still-alive"); got[:2] != r2[:2] {
		t.Fatalf("c2 broke or switched mid-stream: got %q, want prefix %q", got, r2[:2])
	}

	// New connection MUST route to new backend B3!
	c3, err := net.Dial("tcp", listen.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()
	if got := exchange(c3, "new"); got != "B3:new" {
		t.Fatalf("new connection after switch got %q, want B3:new", got)
	}
}

func TestProxyProtocolV2EndToEndAndMaxConns(t *testing.T) {
	// Backend reads the exact 28-byte PROXY v2 header + "hello" payload.
	gotCh := make(chan []byte, 4)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 28+5)
				if _, err := io.ReadFull(conn, buf); err == nil {
					gotCh <- buf
				}
				// Hold open briefly to test MaxConns.
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()
	backend := ln.Addr().(*net.TCPAddr).AddrPort()
	listen := freeTCPAddr(t)

	f := New(Config{})
	defer f.Close()
	if err := f.Apply([]RouteSpec{{
		Key:             "pubtcp|pp_v2",
		Listen:          listen,
		Backends:        []netip.AddrPort{backend},
		Balance:         "least_conn",
		ProxyProtocolV2: true,
		MaxConns:        1,
	}}); err != nil {
		t.Fatal(err)
	}

	c1, err := net.Dial("tcp", listen.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	clientAP := c1.LocalAddr().(*net.TCPAddr).AddrPort()
	if _, err := c1.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}

	select {
	case raw := <-gotCh:
		if !bytes.Equal(raw[:12], proxyV2Sig[:]) {
			t.Fatalf("missing PROXY v2 sig: %x", raw[:12])
		}
		if binary.BigEndian.Uint16(raw[24:26]) != clientAP.Port() {
			t.Fatalf("PROXY v2 client port = %d, want %d", binary.BigEndian.Uint16(raw[24:26]), clientAP.Port())
		}
		if binary.BigEndian.Uint16(raw[26:28]) != listen.Port() {
			t.Fatalf("PROXY v2 dst port = %d, want %d", binary.BigEndian.Uint16(raw[26:28]), listen.Port())
		}
		if string(raw[28:]) != "hello" {
			t.Fatalf("payload after PROXY v2 = %q, want hello", string(raw[28:]))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PROXY v2 header")
	}

	// Second concurrent connection must be refused by MaxConns: 1.
	c2, err := net.Dial("tcp", listen.String())
	if err == nil {
		_ = c2.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		buf := make([]byte, 1)
		if _, err := c2.Read(buf); err == nil {
			t.Fatal("expected second connection to be closed by MaxConns=1")
		}
		_ = c2.Close()
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if st := f.Stats(); len(st) == 1 && st[0].Refused >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected Refused >= 1, got %+v", f.Stats())
}

// P0-3: A public TCP route with CloseSessionsOnRemove=true must keep existing plaintext
// sessions alive during a rolling backend swap, and immediately close them when removed.
func TestCloseSessionsOnRemoveVsZeroDowntimeSwap(t *testing.T) {
	b1, stop1 := startTaggedEcho(t, "B1")
	defer stop1()
	b2, stop2 := startTaggedEcho(t, "B2")
	defer stop2()

	listen := freeTCPAddr(t)
	f := New(Config{})
	defer f.Close()

	if err := f.Apply([]RouteSpec{{
		Key:                   "pubtcp|pp_close",
		Listen:                listen,
		Backends:              []netip.AddrPort{b1},
		Balance:               "least_conn",
		CloseSessionsOnRemove: true,
	}}); err != nil {
		t.Fatal(err)
	}

	c1, err := net.Dial("tcp", listen.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	_ = c1.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c1.Write([]byte("one")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	n, err := c1.Read(buf)
	if err != nil || string(buf[:n]) != "B1:one" {
		t.Fatalf("initial echo = %q, %v", string(buf[:n]), err)
	}

	// Swap backend from b1 -> b2: existing session c1 stays alive on B1 (zero-downtime drain).
	if err := f.Apply([]RouteSpec{{
		Key:                   "pubtcp|pp_close",
		Listen:                listen,
		Backends:              []netip.AddrPort{b2},
		Balance:               "least_conn",
		CloseSessionsOnRemove: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c1.Write([]byte("two")); err != nil {
		t.Fatalf("write after backend swap: %v", err)
	}
	n, err = c1.Read(buf)
	if err != nil || string(buf[:n]) != "B1:two" {
		t.Fatalf("after backend swap got %q, %v; want B1:two", string(buf[:n]), err)
	}

	// Remove the route completely: c1 MUST be closed immediately!
	if err := f.Apply(nil); err != nil {
		t.Fatal(err)
	}
	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := c1.Read(buf); err == nil {
		t.Fatalf("expected existing session closed on route removal, read %q", string(buf[:n]))
	}
}

// P2-22: Handoff/Restore preserves session.backend (for least_conn) and enforces per-route MaxConns.
func TestHandoffPreservesLeastConnBackendAndPerRouteMaxConns(t *testing.T) {
	b1, stop1 := startTaggedEcho(t, "B1")
	defer stop1()
	b2, stop2 := startTaggedEcho(t, "B2")
	defer stop2()

	listen := freeTCPAddr(t)
	f1 := New(Config{MaxConns: 100})
	if err := f1.Apply([]RouteSpec{{
		Key:                   "pubtcp|pp_ho",
		Listen:                listen,
		Backends:              []netip.AddrPort{b1, b2},
		Balance:               "least_conn",
		MaxConns:              2,
		CloseSessionsOnRemove: true,
	}}); err != nil {
		t.Fatal(err)
	}

	exchange := func(c net.Conn, msg string) string {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 32)
		n, err := c.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		return string(buf[:n])
	}

	c1, err := net.Dial("tcp", listen.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	r1 := exchange(c1, "pre")

	files, state, err := f1.Handoff()
	if err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	f2, err := Restore(Config{MaxConns: 100}, files, state)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	defer f2.Close()

	// c1 still talks to its original backend after handoff.
	if got := exchange(c1, "post"); got[:2] != r1[:2] {
		t.Fatalf("post-handoff c1 = %q, want %q", got, r1[:2])
	}
	// New c2 MUST go to the OTHER backend because restored c1 kept its least_conn backend count!
	c2, err := net.Dial("tcp", listen.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	r2 := exchange(c2, "second")
	if r2[:2] == r1[:2] {
		t.Fatalf("after handoff least_conn sent c2 to same busy backend: c1=%q c2=%q", r1, r2)
	}
}
