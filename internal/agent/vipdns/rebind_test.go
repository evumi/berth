package vipdns

import (
	"fmt"
	"net/netip"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
)

// fakeKernel stands in for SO_BINDTODEVICE: interface indexes by name, and the index each
// socket was bound to, so that a bridge recreated under its name can be simulated anywhere.
type fakeKernel struct {
	mu      sync.Mutex
	index   map[string]int
	bound   map[uintptr]int
	binds   int
	lookups int
	failed  bool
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
	oldBind, oldBound, oldIndices := bindDevice, socketIfIndex, deviceIndices
	t.Cleanup(func() { bindDevice, socketIfIndex, deviceIndices = oldBind, oldBound, oldIndices })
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
	deviceIndices = func() (map[string]int, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.lookups++
		out := make(map[string]int, len(k.index))
		for name, idx := range k.index {
			out[name] = idx
		}
		return out, nil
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
	port := freePort(t)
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
	port := freePort(t)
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

// Apply must snapshot interface indices at most once per call regardless of how many distinct
// bridges exist (avoiding O(N^2) Linux netlink RTM_GETLINK dumps), while still detecting and
// rebinding recreated bridges in place.
func TestApplySnapshotsInterfacesOnceForManyBridges(t *testing.T) {
	const numBridges = 40
	index := make(map[string]int, numBridges)
	for i := range numBridges {
		index[fmt.Sprintf("br-env-%02d", i)] = 100 + i
	}
	k := installFakeKernel(t, index)

	s := New(Config{Port: 5353, Log: quietLog()})
	defer s.Close()

	nets := make(map[string]Network, numBridges)
	for i := range numBridges {
		dev := fmt.Sprintf("br-env-%02d", i)
		netName := fmt.Sprintf("env-%02d", i)
		gw := netip.AddrFrom4([4]byte{10, 9, byte(i), 1})
		ap := netip.AddrPortFrom(gw, 5353)
		// Open real loopback sockets on an ephemeral port and register them under the synthetic
		// gateway key so Apply exercises the existing-listener movedTo path without dialing.
		local := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(freePort(t)))
		l, err := s.open(local, dev, netName, map[string]netip.Addr{"svc": netip.AddrFrom4([4]byte{10, 200, 0, byte(i + 1)})})
		if err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		s.listeners[ap] = l
		s.mu.Unlock()
		nets[netName] = Network{
			Gateways: []netip.Addr{gw},
			Device:   dev,
			Names:    map[string]netip.Addr{"svc": netip.AddrFrom4([4]byte{10, 200, 0, byte(i + 1)})},
		}
	}

	// Pass 1: all 40 distinct bridges unchanged -> exactly 1 interface snapshot, 0 rebinds.
	bindsBefore := k.binds
	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	if k.lookups != 1 {
		t.Fatalf("lookups after first Apply over %d bridges = %d, want 1", numBridges, k.lookups)
	}
	if k.binds != bindsBefore {
		t.Fatalf("unexpected rebinds on unchanged bridges: %d -> %d", bindsBefore, k.binds)
	}

	// Pass 2: recreate 5 bridges and remove 3 bridges -> still only 1 additional snapshot, and
	// only the 5 recreated bridges are rebound (UDP + TCP = 10 bind calls).
	k.mu.Lock()
	for i := range 5 {
		k.index[fmt.Sprintf("br-env-%02d", i)] = 500 + i
	}
	for i := 5; i < 8; i++ {
		delete(k.index, fmt.Sprintf("br-env-%02d", i))
	}
	k.mu.Unlock()

	if err := s.Apply(nets); err != nil {
		t.Fatal(err)
	}
	if k.lookups != 2 {
		t.Fatalf("lookups after second Apply = %d, want 2 (1 per Apply)", k.lookups)
	}
	if gotBinds := k.binds - bindsBefore; gotBinds != 10 {
		t.Fatalf("rebind count = %d, want 10 (5 recreated bridges x 2 sockets)", gotBinds)
	}
	for i := range 5 {
		ap := netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 9, byte(i), 1}), 5353)
		if u, tc := k.boundTo(t, s, ap); u != 500+i || tc != 500+i {
			t.Fatalf("bridge %d bound to %d/%d, want %d", i, u, tc, 500+i)
		}
	}
}
