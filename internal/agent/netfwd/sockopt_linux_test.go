//go:build linux

package netfwd

import (
	"net"
	"net/netip"
	"testing"
)

func checkSockopts(t *testing.T, c *net.TCPConn, tm Timing) {
	t.Helper()
	raw, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	on, idle, intvl, cnt, err := keepAlive(raw)
	if err != nil || !on || idle != tm.KeepAliveIdle || intvl != tm.KeepAliveInterval || cnt != tm.KeepAliveCount {
		t.Fatalf("keepalive on=%v idle=%s intvl=%s cnt=%d err=%v, want %s/%s/%d", on, idle, intvl, cnt, err, tm.KeepAliveIdle, tm.KeepAliveInterval, tm.KeepAliveCount)
	}
	ut, err := userTimeout(raw)
	if err != nil || ut != tm.UserTimeout {
		t.Fatalf("TCP_USER_TIMEOUT %s (%v), want %s", ut, err, tm.UserTimeout)
	}
	nd, err := noDelay(raw)
	if err != nil || !nd {
		t.Fatalf("TCP_NODELAY %v (%v)", nd, err)
	}
}

// A bridge recreated under the same name has a new index: the listener bound to the old one
// would never see a packet again, so a changed index reopens it; the same index keeps it.
func TestListenerReopenedWhenTheDeviceIndexChanges(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip("no lo")
	}
	f := New(Config{Timing: fast})
	defer f.Close()
	be := newFakeRedis(t, "master", "")
	spec := RouteSpec{Key: "k", Listen: freeAddr(t), Device: "lo", DeviceIndex: lo.Index, Backends: []netip.AddrPort{be.addr()}}
	ln := func() net.Listener {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.routes["k"].ln
	}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	first := ln()
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	if ln() != first {
		t.Fatal("same device index: the listener was reopened")
	}
	// Index unknown (an older agent): nothing to compare, kept.
	old := spec
	old.DeviceIndex = 0
	if err := f.Apply([]RouteSpec{old}); err != nil || ln() != first {
		t.Fatalf("unknown index: reopened (%v)", err)
	}
	moved := spec
	moved.DeviceIndex = lo.Index + 1000 // what the agent sees after the bridge was recreated
	_ = f.Apply([]RouteSpec{moved})
	if ln() == first {
		t.Fatal("the listener bound to the old interface index was kept")
	}
}
