package agent

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	grpcbackoff "google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"

	"github.com/evumi/berth/internal/agentpb"
)

// servePanelOn serves p on ln until the returned stop is called.
func servePanelOn(t *testing.T, p *fakePanel, ln net.Listener) (stop func()) {
	t.Helper()
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(p.ca.serverTLS(t))))
	agentpb.RegisterEnrollServiceServer(srv, p)
	agentpb.RegisterAgentServiceServer(srv, p)
	go func() { _ = srv.Serve(ln) }()
	var once sync.Once
	stop = func() { once.Do(srv.Stop) }
	t.Cleanup(stop)
	return stop
}

// enrolledAgent enrolls against p at addr and starts Run with cfg's tuning; it returns when Run
// does or the test ends.
func enrolledAgent(t *testing.T, p *fakePanel, addr string, cfg Config, pushed []string, opts ...grpc.DialOption) {
	t.Helper()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	if err := Enroll(ctx, addr, "join-123", fingerprint(p.ca.cert.Raw), dir, "h1"); err != nil {
		t.Fatal(err)
	}
	if pushed != nil {
		ep, err := openPanelEndpoints(dir, addr)
		if err != nil {
			t.Fatal(err)
		}
		if err := ep.set(pushed, ""); err != nil {
			t.Fatal(err)
		}
	}
	cfg.PanelAddr, cfg.DataDir, cfg.Version = addr, dir, "test"
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	cfg.HeartbeatInterval = time.Hour
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run(ctx, cfg, Deps{Runtime: &fakeRuntime{events: make(chan *agentpb.ContainerEvent)}, Builder: fakeBuilder{}, MeshExec: noTailscale{}, DialOptions: opts})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func newReconnectPanel(t *testing.T) *fakePanel {
	return &fakePanel{
		t: t, ca: newTestCA(t), lifetime: [2]time.Duration{-time.Minute, 30 * 24 * time.Hour},
		hellos: make(chan *agentpb.Hello, 10), sessions: make(chan *panelSession, 10),
	}
}

func waitHello(t *testing.T, p *fakePanel, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	select {
	case <-p.hellos:
		return time.Since(start)
	case <-time.After(within):
		t.Fatalf("no Hello within %v", within)
		return 0
	}
}

// Field report (control-node migration): the panel came back on the same address, yet the
// agent took ~100s to reconnect and kept logging "connection refused" for an address that was
// already serving. Its cached connection sat in gRPC's reconnect backoff, failing every call
// with the old dial error. Here that backoff is grown to 30s: the agent must still reach the
// restarted panel within its dial budget, not gRPC's backoff or ReconnectMax.
func TestReconnectsToPanelRestartedOnSameAddress(t *testing.T) {
	p := newReconnectPanel(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	stop := servePanelOn(t, p, ln)
	enrolledAgent(t, p, addr, Config{ReconnectMin: 20 * time.Millisecond, ReconnectMax: time.Minute, DialBudget: 300 * time.Millisecond}, nil,
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: grpcbackoff.Config{BaseDelay: 30 * time.Second, Multiplier: 1.6, MaxDelay: 2 * time.Minute}, MinConnectTimeout: 20 * time.Second}))
	waitHello(t, p, 10*time.Second)
	<-p.sessions

	stop()
	// Down long enough for several failed dials, so the connection is in backoff.
	time.Sleep(time.Second)
	ln, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	servePanelOn(t, p, ln)
	// One pause between rounds (at most the dial budget) plus the handshake.
	if d := waitHello(t, p, 3*time.Second); d > 2*time.Second {
		t.Fatalf("reconnect took %v", d)
	}
	<-p.sessions
	select {
	case <-p.sessions:
		t.Fatal("a second stream was opened")
	case <-time.After(200 * time.Millisecond):
	}
}

// A dead address ahead of a live one in the list does not hold the agent back: neither one
// that refuses connections nor one that accepts TCP and never finishes the TLS handshake (a
// stopped panel behind a proxy, a blackholed route).
func TestDeadPanelAddressDoesNotDelayLiveOne(t *testing.T) {
	refused := unusedLocalAddr(t)
	hole, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var held sync.WaitGroup
	t.Cleanup(func() { hole.Close(); held.Wait() })
	held.Go(func() {
		var conns []net.Conn
		defer func() {
			for _, c := range conns {
				c.Close()
			}
		}()
		for {
			c, err := hole.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
		}
	})

	p := newReconnectPanel(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	servePanelOn(t, p, ln)
	enrolledAgent(t, p, addr, Config{ReconnectMin: 20 * time.Millisecond, ReconnectMax: time.Minute, DialBudget: 10 * time.Second},
		[]string{hole.Addr().String(), refused, addr})
	if d := waitHello(t, p, 5*time.Second); d > 3*time.Second {
		t.Fatalf("live panel reached after %v", d)
	}
	<-p.sessions
	select {
	case <-p.sessions:
		t.Fatal("a second stream was opened")
	case <-time.After(200 * time.Millisecond):
	}
}
