package vipdns

import (
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// loopbackPort is a port free for UDP and TCP on 127.0.0.1.
func loopbackPort(t *testing.T) int {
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

// fakeKernel stands in for SO_BINDTODEVICE: interface indexes by name, and the index each
// socket was bound to, so that a bridge recreated under its name can be simulated anywhere.
type fakeKernel struct {
	mu     sync.Mutex
	index  map[string]int
	bound  map[uintptr]int
	binds  int
	failed bool
}

func fdOf(t *testing.T, c syscall.RawConn) uintptr {
	t.Helper()
	var fd uintptr
	if err := c.Control(func(f uintptr) { fd = f }); err != nil {
		t.Fatal(err)
	}
	return fd
}

func installFakeKernel(t *testing.T, index map[string]int) *fakeKernel {
	t.Helper()
	k := &fakeKernel{index: index, bound: map[uintptr]int{}}
	oldBind, oldBound, oldIndex := bindDevice, socketIfIndex, deviceIndex
	t.Cleanup(func() { bindDevice, socketIfIndex, deviceIndex = oldBind, oldBound, oldIndex })
	bindDevice = func(c syscall.RawConn, dev string) error {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.binds++
		idx, ok := k.index[dev]
		if !ok {
			return syscall.ENODEV
		}
		k.bound[fdOf(t, c)] = idx
		return nil
	}
	socketIfIndex = func(c syscall.RawConn) (int, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		return k.bound[fdOf(t, c)], nil
	}
	deviceIndex = func(name string) (int, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		if idx, ok := k.index[name]; ok {
			return idx, nil
		}
		return 0, syscall.ENODEV
	}
	return k
}

func (k *fakeKernel) boundTo(t *testing.T, s *Server, ap netip.AddrPort) (udp, tcp int) {
	t.Helper()
	s.mu.Lock()
	l := s.listeners[ap]
	s.mu.Unlock()
	if l == nil {
		t.Fatalf("no listener on %s", ap)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	rawOf := func(c any) syscall.RawConn {
		raw, err := c.(syscall.Conn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	var ufd, tfd uintptr
	_ = rawOf(l.pc).Control(func(f uintptr) { ufd = f })
	_ = rawOf(l.tl).Control(func(f uintptr) { tfd = f })
	return k.bound[ufd], k.bound[tfd]
}

// A bridge removed and recreated under the same name and gateway gets a new interface index.
// The listener's sockets, bound to the old one, never see a packet again until Apply binds them
// to the new one, in place.
func TestApplyRebindsListenerToARecreatedBridge(t *testing.T) {
	k := installFakeKernel(t, map[string]int{"br-env": 5})
	port := loopbackPort(t)
	gw := netip.MustParseAddr("127.0.0.1")
	ap := netip.AddrPortFrom(gw, uint16(port))
	s := New(Config{Port: port, Log: quietLog()})
	defer s.Close()
	nets := map[string]Network{"env": {Gateways: []netip.Addr{gw}, Device: "br-env", Names: map[string]netip.Addr{"redis": netip.MustParseAddr("192.0.2.5")}}}
	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	if u, tc := k.boundTo(t, s, ap); u != 5 || tc != 5 {
		t.Fatalf("bound to %d/%d, want 5", u, tc)
	}
	s.mu.Lock()
	before := s.listeners[ap]
	s.mu.Unlock()

	// Nothing changed: the sockets are left alone.
	binds := k.binds
	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	if k.binds != binds {
		t.Fatalf("an unchanged network was bound again (%d -> %d)", binds, k.binds)
	}

	k.mu.Lock()
	k.index["br-env"] = 9
	k.mu.Unlock()
	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	if u, tc := k.boundTo(t, s, ap); u != 9 || tc != 9 {
		t.Fatalf("after the bridge was recreated: bound to %d/%d, want 9", u, tc)
	}
	s.mu.Lock()
	after := s.listeners[ap]
	s.mu.Unlock()
	if after != before {
		t.Fatal("the listener was replaced instead of rebound in place")
	}
	if r, _, err := (&dns.Client{Timeout: 2 * time.Second}).Exchange(aQuery("redis"), ap.String()); err != nil || answerIP(t, r) != "192.0.2.5" {
		t.Fatalf("query after the rebind: %v", err)
	}

	// The bridge is gone for a moment: nothing to bind to, and no error for it.
	k.mu.Lock()
	delete(k.index, "br-env")
	k.mu.Unlock()
	if err := s.Apply(nets); err != nil {
		t.Fatalf("apply while the bridge is missing: %v", err)
	}
}

// Kernels before 5.8 cannot say what a socket is bound to; binding again is harmless, so an
// unreadable binding must not leave a recreated bridge unserved.
func TestApplyRebindsWhenTheBindingCannotBeRead(t *testing.T) {
	k := installFakeKernel(t, map[string]int{"br-env": 5})
	socketIfIndex = func(syscall.RawConn) (int, error) { return 0, syscall.ENOPROTOOPT }
	port := loopbackPort(t)
	gw := netip.MustParseAddr("127.0.0.1")
	ap := netip.AddrPortFrom(gw, uint16(port))
	s := New(Config{Port: port, Log: quietLog()})
	defer s.Close()
	nets := map[string]Network{"env": {Gateways: []netip.Addr{gw}, Device: "br-env"}}
	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	k.index["br-env"] = 9
	k.mu.Unlock()
	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	if u, tc := k.boundTo(t, s, ap); u != 9 || tc != 9 {
		t.Fatalf("bound to %d/%d, want 9", u, tc)
	}
}
