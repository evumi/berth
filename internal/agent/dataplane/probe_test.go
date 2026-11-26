package dataplane

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/vipdns"
)

// lateAddress is a start-up probe on a node whose loopback has no address yet: it fails with
// EADDRNOTAVAIL until up is set.
type lateAddress struct {
	up    atomic.Bool
	calls atomic.Int32
}

func (l *lateAddress) probe() (bool, error) {
	l.calls.Add(1)
	if l.up.Load() {
		return false, nil
	}
	return true, fmt.Errorf("DNS on port 53: %w", syscall.EADDRNOTAVAIL)
}

func waitHello(t *testing.T, c *Client, ok func(Hello) bool) Hello {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, err := c.Connect(context.Background())
		if err == nil && ok(h) {
			return h
		}
		if time.Now().After(deadline) {
			t.Fatalf("hello %+v (%v)", h, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A dataplane that started before its probe address was there turns ready when the address
// is: no restart. Until then it says why, says that it is still checking, and refuses
// configuration; afterwards it takes it.
func TestProbeRepeatsUntilTheAddressIsThere(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	lo := &lateAddress{}
	srv := NewServer(ServerConfig{Version: "test", Timing: fast, DNS: vipdns.Config{Port: int(freeAddr(t).Port())},
		Probe: lo.probe, ProbeEvery: 10 * time.Millisecond})
	serveRig(t, sock, srv)
	c := NewClient(ClientConfig{Socket: sock})
	defer c.Close()
	h, err := c.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if h.Ready || !h.Retrying || !strings.Contains(h.Reason, syscall.EADDRNOTAVAIL.Error()) {
		t.Fatalf("hello before the address is there: %+v", h)
	}
	if err := c.ApplyRoutes(nil); err == nil {
		t.Fatal("configuration accepted by a dataplane that is not ready")
	}
	for lo.calls.Load() < 4 { // still failing several probes later, still not ready
		time.Sleep(5 * time.Millisecond)
	}
	if h, _ := c.Connect(context.Background()); h.Ready || !h.Retrying {
		t.Fatalf("hello while the probe keeps failing: %+v", h)
	}

	lo.up.Store(true)
	h = waitHello(t, c, func(h Hello) bool { return h.Ready })
	if h.Retrying || h.Reason != "" || h.PID != srv.hello().PID {
		t.Fatalf("hello once ready: %+v", h)
	}
	if err := c.ApplyRoutes(nil); err != nil {
		t.Fatalf("configuration refused by a dataplane that turned ready: %v", err)
	}
	// Ready is final: the probe (which needs port 53 to itself) never runs again.
	n := lo.calls.Load()
	time.Sleep(60 * time.Millisecond)
	if lo.calls.Load() != n {
		t.Fatalf("the probe ran again after it passed: %d -> %d", n, lo.calls.Load())
	}
}

// A failure that does not pass on its own (another resolver on port 53) is not repeated, as
// before; one that turns into such a failure stops being repeated.
func TestProbeFailureThatStaysIsNotRepeated(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	var calls atomic.Int32
	srv := NewServer(ServerConfig{Version: "test", ProbeEvery: 5 * time.Millisecond,
		Probe: func() (bool, error) { calls.Add(1); return false, errors.New("DNS on port 53: address already in use") }})
	serveRig(t, sock, srv)
	c := NewClient(ClientConfig{Socket: sock})
	defer c.Close()
	time.Sleep(50 * time.Millisecond)
	h, err := c.Connect(context.Background())
	if err != nil || h.Ready || h.Retrying || !strings.Contains(h.Reason, "already in use") || calls.Load() != 1 {
		t.Fatalf("hello %+v (%v) after %d probe(s)", h, err, calls.Load())
	}

	var busy atomic.Bool
	sock2 := filepath.Join(shortDir(t), SocketName)
	srv2 := NewServer(ServerConfig{Version: "test", ProbeEvery: 5 * time.Millisecond, Probe: func() (bool, error) {
		if busy.Load() {
			return false, errors.New("DNS on port 53: address already in use")
		}
		return true, fmt.Errorf("DNS on port 53: %w", syscall.EADDRNOTAVAIL)
	}})
	serveRig(t, sock2, srv2)
	c2 := NewClient(ClientConfig{Socket: sock2})
	defer c2.Close()
	busy.Store(true)
	h = waitHello(t, c2, func(h Hello) bool { return !h.Retrying })
	if h.Ready || !strings.Contains(h.Reason, "already in use") {
		t.Fatalf("hello after the failure changed: %+v", h)
	}
}

// The agent's start-up wait covers a dataplane that is still checking: within the wait it gets
// the ready Hello; past it, the last one, not ready, and no error. A dataplane that is not
// ready for good answers at once.
func TestWaitReadyWaitsOutARetryingDataplane(t *testing.T) {
	sock := filepath.Join(shortDir(t), SocketName)
	lo := &lateAddress{}
	serveRig(t, sock, NewServer(ServerConfig{Version: "test", Probe: lo.probe, ProbeEvery: 10 * time.Millisecond}))
	c := NewClient(ClientConfig{Socket: sock})
	defer c.Close()
	start := time.Now()
	h, err := c.WaitReady(context.Background(), 400*time.Millisecond)
	if err != nil || h.Ready || !h.Retrying || time.Since(start) < 350*time.Millisecond {
		t.Fatalf("wait past its limit: %+v (%v) after %v", h, err, time.Since(start))
	}
	time.AfterFunc(300*time.Millisecond, func() { lo.up.Store(true) })
	if h, err := c.WaitReady(context.Background(), 10*time.Second); err != nil || !h.Ready {
		t.Fatalf("wait for a dataplane that turns ready: %+v (%v)", h, err)
	}

	sock2 := filepath.Join(shortDir(t), SocketName)
	serveRig(t, sock2, NewServer(ServerConfig{Version: "test", NotReady: "no root"}))
	c2 := NewClient(ClientConfig{Socket: sock2})
	defer c2.Close()
	start = time.Now()
	if h, err := c2.WaitReady(context.Background(), 10*time.Second); err != nil || h.Ready || h.Retrying || time.Since(start) > 2*time.Second {
		t.Fatalf("wait on a dataplane that is not ready for good: %+v (%v) after %v", h, err, time.Since(start))
	}
}

// The real probe tells an address that is not configured (repeat) from a port that is taken
// (do not), and passes on a free one.
func TestDNSProbeTellsALateAddressFromATakenPort(t *testing.T) {
	old := dnsProbeAddr
	defer func() { dnsProbeAddr = old }()
	port := int(freeAddr(t).Port())
	cfg := vipdns.Config{Port: port}

	dnsProbeAddr = netip.MustParseAddr("127.0.0.2")
	if again, err := dnsProbe(cfg); err != nil || again {
		t.Fatalf("free address: again=%v err=%v", again, err)
	}
	pc, err := net.ListenPacket("udp4", netip.AddrPortFrom(dnsProbeAddr, uint16(port)).String())
	if err != nil {
		t.Fatal(err)
	}
	again, err := dnsProbe(cfg)
	pc.Close()
	if err == nil || again || !strings.HasPrefix(err.Error(), "DNS on port 53: ") {
		t.Fatalf("taken port: again=%v err=%v", again, err)
	}

	dnsProbeAddr = netip.MustParseAddr("192.0.2.1") // TEST-NET-1: on no interface
	again, err = dnsProbe(cfg)
	if err == nil {
		t.Skip("this host binds addresses it does not have (ip_nonlocal_bind)")
	}
	if !again || !errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Fatalf("address that is not configured: again=%v err=%v", again, err)
	}
}
