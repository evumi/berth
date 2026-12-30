package agent

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agentpb"
)

// lateLoopback is an edge bind on a host whose loopback has no address yet: the kernel answers
// EADDRNOTAVAIL until up is set, as it did on a node whose agent started before 127.0.0.1 was
// configured.
type lateLoopback struct {
	up    atomic.Bool
	calls atomic.Int32
}

func (l *lateLoopback) listen(e *edge.Server) (net.Listener, error) {
	l.calls.Add(1)
	if !l.up.Load() {
		addr, _ := net.ResolveTCPAddr("tcp", strings.TrimPrefix(e.URL(), "http://"))
		return nil, &net.OpError{Op: "listen", Net: "tcp", Addr: addr, Err: os.NewSyscallError("bind", syscall.EADDRNOTAVAIL)}
	}
	return e.Listen()
}

func dials(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// A running agent whose edge address could not be bound at startup binds it as soon as the
// address is there: no restart. Hello and the heartbeats before that report the bind error;
// the heartbeats after it report a running edge and no error, and the next route document is
// applied against the live edge (its table installed, Traefik pointed at it).
func TestEdgeListensOnceLoopbackIsThere(t *testing.T) {
	ca := newTestCA(t)
	p := &fakePanel{
		t: t, ca: ca, lifetime: [2]time.Duration{-time.Hour, 24 * time.Hour},
		hellos: make(chan *agentpb.Hello, 10), sessions: make(chan *panelSession, 10),
	}
	addr := startPanel(t, p)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	if err := Enroll(ctx, addr, "join-123", fingerprint(ca.cert.Raw), dir, "h1"); err != nil {
		t.Fatal(err)
	}
	edgeAddr := unusedLocalAddr(t)
	lo := &lateLoopback{}
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			PanelAddr: addr, DataDir: dir, Version: "test", EdgeAddr: edgeAddr, PanelRelayAddr: "off",
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
			HeartbeatInterval: 20 * time.Millisecond,
			ReconnectMin:      20 * time.Millisecond, ReconnectMax: 100 * time.Millisecond,
		}, Deps{Runtime: &fakeRuntime{}, Builder: fakeBuilder{}, MeshExec: noTailscale{}, EdgeListen: lo.listen,
			EdgeListenRetry: edgeListenRetry{min: 10 * time.Millisecond, max: 20 * time.Millisecond}})
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the agent did not stop")
		}
	}()

	refused := syscall.EADDRNOTAVAIL.Error() // "cannot assign requested address" on Linux
	var hello *agentpb.Hello
	select {
	case hello = <-p.hellos:
	case err := <-done:
		t.Fatalf("Run returned: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no Hello")
	}
	if st := hello.GetEdge(); st == nil || st.GetRunning() || !strings.Contains(st.GetError(), refused) {
		t.Fatalf("Hello reports the edge as %v, want the bind error", st)
	}
	s := <-p.sessions
	// Still down several retries later, and still saying why.
	for retried := time.Now().Add(10 * time.Second); lo.calls.Load() < 4; {
		if time.Now().After(retried) {
			t.Fatalf("the edge bind was attempted %d time(s): it is not retried", lo.calls.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := s.waitHeartbeat(t).GetEdge(); st.GetRunning() || !strings.Contains(st.GetError(), refused) {
		t.Fatalf("heartbeat before loopback is there: edge %v", st)
	}
	if dials(edgeAddr) {
		t.Fatal("something listens on the edge address before the bind succeeded")
	}

	lo.up.Store(true)
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := s.waitHeartbeat(t).GetEdge()
		if st.GetRunning() && st.GetError() == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the edge never came up without a restart: %v", st)
		}
	}
	if !dials(edgeAddr) {
		t.Fatal("heartbeat reports a running edge, but nothing listens on its address")
	}
	if len(p.hellos) != 0 {
		t.Fatal("the agent reconnected: the edge must come up in the running process")
	}

	// The route document that follows uses the edge: Traefik is pointed at it instead of the
	// closed port, and the host table reached the edge (a dropped table is applied as an error
	// by nobody; an edge that has it answers for the host).
	routes := &agentpb.PanelMessage{RequestId: "routes-1", Cmd: &agentpb.PanelMessage_Routes{Routes: &agentpb.ApplyRoutes{
		Version:     "0000000000000002-a",
		TraefikYaml: []byte("http:\n  services:\n    edge:\n      loadBalancer:\n        servers:\n          - url: " + traefik.EdgeURLToken + "\n"),
		Edge:        &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "app.example.com", Protected: true}}},
	}}}
	if err := s.stream.Send(routes); err != nil {
		t.Fatal(err)
	}
	if r := s.waitResult(t, "routes-1"); !r.GetOk() {
		t.Fatalf("routes: %v", r)
	}
	doc, err := os.ReadFile(filepath.Join(dir, "traefik", "dynamic", "berth.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), "http://"+edgeAddr) || strings.Contains(string(doc), traefik.EdgeClosedURL) {
		t.Fatalf("the route document does not point at the live edge:\n%s", doc)
	}
}

// The reason an edge is down follows the latest attempt (a heartbeat must not repeat an error
// that no longer holds), and an address the edge refuses to use is not retried.
func TestEdgeListenRetryReportsLatestError(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	var busy atomic.Bool
	addr := unusedLocalAddr(t)
	listen := func(e *edge.Server) (net.Listener, error) {
		errno := syscall.EADDRNOTAVAIL
		if busy.Load() {
			errno = syscall.EADDRINUSE
		}
		return nil, &net.OpError{Op: "listen", Net: "tcp", Err: os.NewSyscallError("bind", errno)}
	}
	routes := &traefik.Writer{Dir: t.TempDir()}
	r := startEdgeWith(ctx, Config{EdgeAddr: addr, Logger: log, DataDir: t.TempDir()}, "n1", true, routes, listen,
		edgeListenRetry{min: 5 * time.Millisecond, max: 10 * time.Millisecond})
	defer r.close()
	defer cancel()
	if st := r.status(); st.GetRunning() || !strings.Contains(st.GetError(), syscall.EADDRNOTAVAIL.Error()) {
		t.Fatalf("first status: %v", st)
	}
	busy.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(r.status().GetError(), syscall.EADDRINUSE.Error()) {
		if time.Now().After(deadline) {
			t.Fatalf("the reported error is still the first one: %v", r.status())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if routes.EdgeURL != "" {
		t.Fatalf("Traefik pointed at an edge that is not listening: %q", routes.EdgeURL)
	}

	// Not a loopback address: nothing the operating system can change later.
	var calls atomic.Int32
	r2 := startEdgeWith(ctx, Config{EdgeAddr: "192.0.2.1:18090", Logger: log, DataDir: t.TempDir()}, "n1", true, &traefik.Writer{Dir: t.TempDir()},
		func(e *edge.Server) (net.Listener, error) { calls.Add(1); return e.Listen() },
		edgeListenRetry{min: time.Millisecond, max: time.Millisecond})
	defer r2.close()
	time.Sleep(30 * time.Millisecond)
	if calls.Load() != 1 || r2.status().GetRunning() || r2.status().GetError() == "" {
		t.Fatalf("invalid address: %d attempts, status %v", calls.Load(), r2.status())
	}
}
