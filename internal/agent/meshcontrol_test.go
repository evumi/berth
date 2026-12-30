package agent

// Control plane over the mesh, end to end in process: a real agentsrv panel with two listeners
// (the public entrance and the "mesh" address, a second loopback address the same gRPC server
// serves), a real agent with a fake tailscale CLI. What this cannot cover: a WireGuard tunnel,
// Headscale's ACL and tailscaled's peer state come from the fake (docs/CONTROL-PLANE-OVER-MESH.md).

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// meshCLI is a tailscale CLI whose peers the test controls.
type meshCLI struct {
	mu      sync.Mutex
	self    string
	peers   map[string]bool // tailnet IP -> online
	running bool
}

func (f *meshCLI) Run(_ context.Context, _ string, args []string, _ []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch args[0] {
	case "up":
		f.running = true
		return nil, nil
	case "status":
		if !f.running {
			return []byte(`{"BackendState":"NeedsLogin","Self":{}}`), nil
		}
		var peers []string
		for ip, online := range f.peers {
			peers = append(peers, fmt.Sprintf(`"%s":{"TailscaleIPs":["%s"],"Tags":["tag:berth-ingress"],"Online":%v}`, ip, ip, online))
		}
		return []byte(fmt.Sprintf(`{"BackendState":"Running","Self":{"TailscaleIPs":["%s"],"Tags":["tag:berth-worker"]},"Peer":{%s}}`,
			f.self, strings.Join(peers, ","))), nil
	case "ping":
		return []byte("pong from c (" + args[len(args)-1] + ") via 10.0.0.1:41641 in 1ms\n"), nil
	}
	return nil, errors.New("unexpected tailscale call")
}

func (f *meshCLI) setPeer(ip string, online bool) {
	f.mu.Lock()
	f.peers[ip] = online
	f.mu.Unlock()
}

// countingListener counts accepted connections.
type countingListener struct {
	net.Listener
	n atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

// meshPanel is an agentsrv panel reachable on a public and a mesh address.
type meshPanel struct {
	t      *testing.T
	st     *memstore.Store
	dir    string
	srv    *agentsrv.Server
	g      *grpc.Server
	cancel context.CancelFunc
	public *countingListener
	mesh   *countingListener
	addr   atomic.Value // the mesh control address announced, "" none
	hellos chan *agentpb.Hello
	gone   atomic.Int32 // OnDisconnect calls
}

// relisten reopens a listener's address after the server that served it stopped.
func relisten(t *testing.T, old *countingListener) *countingListener {
	t.Helper()
	var ln net.Listener
	var err error
	for range 50 {
		if ln, err = net.Listen("tcp", old.Addr().String()); err == nil {
			return &countingListener{Listener: ln}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("relisten %s: %v", old.Addr(), err)
	return nil
}

func listenLoopback(t *testing.T, ip string) *countingListener {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Skipf("cannot listen on %s: %v", ip, err)
	}
	return &countingListener{Listener: ln}
}

func newMeshPanel(t *testing.T, st *memstore.Store, dir string, public, mesh *countingListener) *meshPanel {
	t.Helper()
	srv, err := agentsrv.NewServer(agentsrv.Config{DataDir: dir, AdvertiseAddr: public.Addr().String(), PanelURL: "https://panel.example.com",
		HeartbeatTimeout: 2 * time.Second, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, st)
	if err != nil {
		t.Fatal(err)
	}
	p := &meshPanel{t: t, st: st, dir: dir, srv: srv, public: public, mesh: mesh, hellos: make(chan *agentpb.Hello, 16)}
	p.addr.Store("")
	srv.SetMeshControlAddr(func() string { return p.addr.Load().(string) })
	srv.SetHooks(agentsrv.Hooks{
		OnHello:      func(_ context.Context, _ core.Node, h *agentpb.Hello) { p.hellos <- h },
		OnDisconnect: func(string) { p.gone.Add(1) },
	})
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.g = srv.GRPCServer()
	go func() { _ = p.g.Serve(public) }()
	if mesh != nil {
		go func() { _ = p.g.Serve(mesh) }()
	}
	go srv.Run(ctx)
	t.Cleanup(p.stop)
	return p
}

func (p *meshPanel) stop() {
	p.cancel()
	p.g.Stop()
}

// announce makes addr the control plane's mesh address (certificate first, then the push).
func (p *meshPanel) announce(addr string) {
	p.addr.Store(addr)
	p.srv.RefreshMeshControl(context.Background())
}

func (p *meshPanel) control(nodeID string) agentsrv.ControlStatus {
	st, _ := p.srv.Registry().ControlStatus(nodeID)
	return st
}

func (p *meshPanel) waitControl(what string, nodeID string, ok func(agentsrv.ControlStatus) bool) agentsrv.ControlStatus {
	p.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if st, connected := p.srv.Registry().ControlStatus(nodeID); connected && ok(st) {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, _ := p.srv.Registry().ControlStatus(nodeID)
	p.t.Fatalf("timed out waiting for %s; control = %+v", what, st)
	return st
}

func (p *meshPanel) waitHello(within time.Duration) *agentpb.Hello {
	p.t.Helper()
	select {
	case h := <-p.hellos:
		return h
	case <-time.After(within):
		p.t.Fatal("no Hello")
		return nil
	}
}

func meshTestConfig() Config {
	return Config{
		Version: "test", HeartbeatInterval: 100 * time.Millisecond, MeshCheckInterval: time.Hour,
		ReconnectMin: 20 * time.Millisecond, ReconnectMax: 200 * time.Millisecond, DialBudget: 2 * time.Second,
		MeshProbeInitial: 100 * time.Millisecond, MeshProbeMin: 150 * time.Millisecond, MeshProbeMax: 500 * time.Millisecond,
		MeshPreferGrace: 500 * time.Millisecond, MeshVerifyTimeout: 300 * time.Millisecond, MeshTakeoverWindow: 3 * time.Second,
		EdgeAddr: "off", PanelRelayAddr: "off", ConfigPort: -1, TraefikMetrics: "off",
	}
}

// joinMesh sends the node the JoinMesh command the panel's mesh manager would.
func joinMesh(t *testing.T, p *meshPanel, nodeID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := p.srv.Registry().Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Mesh{Mesh: &agentpb.JoinMesh{
		LoginServer: "https://hs.example.com", AuthKey: "hskey-auth-secret-1",
	}}})
	if err != nil || !r.GetOk() {
		t.Fatalf("join: %v %v", r, err)
	}
}

// runMeshAgent enrolls (first time) and runs an agent from dir until the returned stop is called.
func runMeshAgent(t *testing.T, p *meshPanel, dir string, cli *meshCLI, rt *fakeRuntime) (nodeID string, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	public := p.public.Addr().String()
	if _, err := LoadIdentity(dir); err != nil {
		token, _, _, err := p.srv.CreateJoinToken(ctx, false, "usr_admin")
		if err != nil {
			t.Fatal(err)
		}
		if err := Enroll(ctx, public, token, p.srv.Fingerprint(), dir, "h1"); err != nil {
			t.Fatal(err)
		}
	}
	id, err := LoadIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := meshTestConfig()
	cfg.PanelAddr, cfg.DataDir = public, dir
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	if rt == nil {
		rt = &fakeRuntime{}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Run(ctx, cfg, Deps{Runtime: rt, Builder: fakeBuilder{}, MeshExec: cli})
	}()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return id.NodeID, stop
}

func joinedMesh(t *testing.T, dir, ip string) {
	t.Helper()
	if err := saveMeshState(dir, &meshState{LoginServer: "https://hs.example.com", MeshIP: ip, JoinedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
}

func TestMeshControlAcceptsSelfAndChecksPeers(t *testing.T) {
	for _, tt := range []struct {
		name    string
		self    string
		host    string
		running bool
		peers   map[string]bool
		wantErr string
	}{
		{name: "panel on this node", self: "100.64.0.1", host: "100.64.0.1", running: true},
		{name: "local IPv6", self: "fd7a:115c:a1e0::1", host: "fd7a:115c:a1e0::1", running: true},
		{name: "local backend stopped", self: "100.64.0.1", host: "100.64.0.1", wantErr: "tailscale is NeedsLogin"},
		{name: "remote online", self: "100.64.0.2", host: "100.64.0.1", running: true, peers: map[string]bool{"100.64.0.1": true}},
		{name: "remote offline", self: "100.64.0.2", host: "100.64.0.1", running: true, peers: map[string]bool{"100.64.0.1": false}, wantErr: "is offline"},
		{name: "remote absent", self: "100.64.0.2", host: "100.64.0.1", running: true, wantErr: "not a tailscale peer"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cli := &meshCLI{self: tt.self, running: tt.running, peers: tt.peers}
			a := &agent{mesh: &meshNode{joiner: &mesh.Joiner{Exec: cli}}}
			err := a.meshPeerOnline(context.Background(), tt.host)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestControlSwitchesToLocalMeshAddress(t *testing.T) {
	public, meshLn := listenLoopback(t, "127.0.0.1"), listenLoopback(t, "127.0.0.1")
	p := newMeshPanel(t, memstore.New(), t.TempDir(), public, meshLn)
	dir := t.TempDir()
	joinedMesh(t, dir, "127.0.0.1")
	// tailscaled reports the local address in Self, never in Peer; Self.Online is omitted.
	cli := &meshCLI{running: true, self: "127.0.0.1"}
	nodeID, _ := runMeshAgent(t, p, dir, cli, nil)
	p.waitHello(10 * time.Second)
	p.announce(meshLn.Addr().String())
	p.waitControl("switch to local mesh address", nodeID, func(st agentsrv.ControlStatus) bool {
		return st.DialAddr == meshLn.Addr().String() && st.SwitchError == ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if r, err := p.srv.Registry().Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Ping{Ping: &agentpb.Ping{}}}); err != nil || !r.GetOk() {
		t.Fatalf("ping over local mesh stream: %v %v", r, err)
	}
	if p.gone.Load() != 0 {
		t.Fatalf("node went offline %d times", p.gone.Load())
	}
}

// First enrollment over the public entrance, the mesh becomes ready, the panel announces its
// mesh address and the agent moves the stream there without the node ever going offline; a
// deployment command in flight across the switch completes once and is not duplicated.
func TestControlSwitchesToMeshAndKeepsCommandInFlight(t *testing.T) {
	public, meshLn := listenLoopback(t, "127.0.0.1"), listenLoopback(t, "127.0.0.2")
	meshAddr := meshLn.Addr().String()
	p := newMeshPanel(t, memstore.New(), t.TempDir(), public, meshLn)
	dir := t.TempDir()
	cli := &meshCLI{self: "100.64.0.9", peers: map[string]bool{"127.0.0.2": true}}
	rt := &fakeRuntime{runDelay: 1500 * time.Millisecond}
	nodeID, _ := runMeshAgent(t, p, dir, cli, rt)
	if h := p.waitHello(10 * time.Second); !h.GetMeshControlSupported() || h.GetControlDialAddr() != public.Addr().String() || h.GetMeshControlAddr() != "" {
		t.Fatalf("first hello: %+v", h)
	}
	if st := p.control(nodeID); st.Path != "public" || st.DialAddr != public.Addr().String() {
		t.Fatalf("control before the mesh: %+v", st)
	}

	// Not in the mesh yet: the announced address is stored but never dialed.
	p.announce(meshAddr)
	time.Sleep(600 * time.Millisecond)
	if n := meshLn.n.Load(); n != 0 {
		t.Fatalf("mesh address dialed before the node joined (%d)", n)
	}
	if got, _ := openPanelEndpoints(dir, "x:1"); got.meshAddr() != meshAddr {
		t.Fatalf("stored mesh control %q", got.meshAddr())
	}

	// The panel asks the node to join; a deployment starts on the public stream right after
	// and finishes after the switch.
	joinMesh(t, p, nodeID)
	res := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		r, err := p.srv.Registry().Send(ctx, nodeID, runMsg("deploy-1", "i1"))
		if err == nil && !r.GetOk() {
			err = errors.New(r.GetError())
		}
		res <- err
	}()
	st := p.waitControl("switch to the mesh", nodeID, func(st agentsrv.ControlStatus) bool { return st.DialAddr == meshAddr && st.SwitchError == "" })
	if meshLn.n.Load() == 0 {
		t.Fatalf("after the switch: %+v, mesh accepts %d", st, meshLn.n.Load())
	}
	if h := p.waitHello(5 * time.Second); h.GetControlDialAddr() != meshAddr || h.GetMeshControlAddr() != meshAddr {
		t.Fatalf("mesh hello: dialed %q has %q", h.GetControlDialAddr(), h.GetMeshControlAddr())
	}
	if err := <-res; err != nil {
		t.Fatalf("deployment across the switch: %v", err)
	}
	if n := rt.runs.Load(); n != 1 {
		t.Fatalf("RunContainer ran %d times", n)
	}
	if p.gone.Load() != 0 {
		t.Fatalf("the node went offline %d times during the switch", p.gone.Load())
	}
	n, _ := p.st.System().Node(context.Background(), nodeID)
	if n.Status != core.NodeOnline || n.BackendIP != "100.64.0.9" {
		t.Fatalf("node after the switch: %+v", n)
	}
	// The stream stays put and keeps serving.
	time.Sleep(400 * time.Millisecond)
	if st := p.control(nodeID); st.DialAddr != meshAddr {
		t.Fatalf("drifted off the mesh: %+v", st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if r, err := p.srv.Registry().Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Ping{Ping: &agentpb.Ping{}}}); err != nil || !r.GetOk() {
		t.Fatalf("ping over the mesh stream: %v %v", r, err)
	}
}

// Failures before the switch leave the public stream alone and name the reason: the control
// node not reachable in the mesh (routing/ACL), the certificate not covering the address.
func TestControlSwitchFailuresKeepPublicStream(t *testing.T) {
	public, meshLn := listenLoopback(t, "127.0.0.1"), listenLoopback(t, "127.0.0.2")
	meshAddr := meshLn.Addr().String()
	p := newMeshPanel(t, memstore.New(), t.TempDir(), public, meshLn)
	dir := t.TempDir()
	joinedMesh(t, dir, "100.64.0.9")
	cli := &meshCLI{running: true, self: "100.64.0.9", peers: map[string]bool{"127.0.0.2": false}}
	nodeID, _ := runMeshAgent(t, p, dir, cli, nil)
	p.waitHello(10 * time.Second)

	// Peer offline: routing says no.
	p.announce(meshAddr)
	st := p.waitControl("offline peer reported", nodeID, func(st agentsrv.ControlStatus) bool { return strings.Contains(st.SwitchError, "is offline") })
	if st.DialAddr != public.Addr().String() || meshLn.n.Load() != 0 {
		t.Fatalf("stream moved or mesh dialed: %+v %d", st, meshLn.n.Load())
	}
	// Unknown peer: the control node is not in this node's tailnet view.
	cli.mu.Lock()
	delete(cli.peers, "127.0.0.2")
	cli.mu.Unlock()
	p.waitControl("unknown peer reported", nodeID, func(st agentsrv.ControlStatus) bool { return strings.Contains(st.SwitchError, "not a tailscale peer") })

	// The ACL denies the flow (tailscaled drops it: the TCP connect never completes).
	// Not 127.0.0.2 yet: it is still the announced address, and a retry would switch to it.
	cli.setPeer("127.0.0.3", true)
	cli.setPeer("127.0.0.1", true)
	hole, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hole.Close()
	go func() {
		for {
			c, err := hole.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	p.announce(hole.Addr().String())
	st = p.waitControl("ACL timeout reported", nodeID, func(st agentsrv.ControlStatus) bool {
		return strings.Contains(st.SwitchError, "timed out (no mesh route, or the ACL denies it)")
	})
	if st.DialAddr != public.Addr().String() {
		t.Fatalf("stream moved: %+v", st)
	}
	// Nothing listens there.
	closed := unusedLocalAddr(t)
	p.announce(closed)
	st = p.waitControl("refused reported", nodeID, func(st agentsrv.ControlStatus) bool {
		return strings.Contains(st.SwitchError, closed) && strings.Contains(st.SwitchError, "tls")
	})

	// A host behind the mesh address with a panel-CA certificate that does not cover it (an
	// old panel's certificate, or something else entirely) is refused by the strict check.
	cert, err := p.srv.CA().IssueServerCert("impostor", []string{"10.9.9.9"}, time.Hour)
	_ = cert
	if err != nil {
		t.Fatal(err)
	}
	other, err := tls.Listen("tcp", "127.0.0.3:0", &tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: p.srv.CA().Pool()})
	if err != nil {
		t.Skipf("cannot listen on 127.0.0.3: %v", err)
	}
	defer other.Close()
	go func() {
		for {
			c, err := other.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); c.Close() }()
		}
	}()
	p.announce(other.Addr().String())
	st = p.waitControl("certificate mismatch reported", nodeID, func(st agentsrv.ControlStatus) bool {
		return strings.Contains(st.SwitchError, "does not cover 127.0.0.3")
	})
	if st.DialAddr != public.Addr().String() || p.gone.Load() != 0 {
		t.Fatalf("stream moved or node went offline: %+v %d", st, p.gone.Load())
	}
	// The public stream kept serving all along.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if r, err := p.srv.Registry().Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Ping{Ping: &agentpb.Ping{}}}); err != nil || !r.GetOk() {
		t.Fatalf("ping over the public stream: %v %v", r, err)
	}

	// The real address is announced again: the switch goes through and the error clears.
	cli.setPeer("127.0.0.2", true)
	p.announce(meshAddr)
	p.waitControl("switch", nodeID, func(st agentsrv.ControlStatus) bool { return st.DialAddr == meshAddr && st.SwitchError == "" })
}

// The takeover counts only on the panel's HelloAck. Here the public stream drops for an
// unrelated reason while the Hello on the mesh address is still pending, and that Hello is
// then refused: the agent must not keep the refused stream; it reconnects normally and, with
// the mesh held off after the refusal, lands on the public entrance.
func TestTakeoverIgnoresOldStreamClosingWithoutAck(t *testing.T) {
	public, meshLn := listenLoopback(t, "127.0.0.1"), listenLoopback(t, "127.0.0.2")
	meshAddr := meshLn.Addr().String()
	panelDir := t.TempDir()
	p := newMeshPanel(t, memstore.New(), panelDir, public, nil)
	// A second panel behind the mesh address: same CA (same data dir, so its certificate covers
	// the address the agent checks strictly), but it does not know the node, so every Hello is
	// refused once the gate opens.
	impostor, err := agentsrv.NewServer(agentsrv.Config{DataDir: panelDir, AdvertiseAddr: meshAddr, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, memstore.New())
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	g2 := impostor.GRPCServer(grpc.ChainStreamInterceptor(func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		select {
		case <-gate:
		case <-ss.Context().Done():
			return ss.Context().Err()
		}
		return h(srv, ss)
	}))
	go func() { _ = g2.Serve(meshLn) }()
	defer g2.Stop()
	// The real panel's certificate must cover the mesh address too (announce does that), but
	// its own listener is only the public one.
	dir := t.TempDir()
	joinedMesh(t, dir, "100.64.0.9")
	cli := &meshCLI{running: true, self: "100.64.0.9", peers: map[string]bool{"127.0.0.2": true}}
	nodeID, _ := runMeshAgent(t, p, dir, cli, nil)
	p.waitHello(10 * time.Second)
	p.announce(meshAddr)
	// The agent verified the address and sent its Hello on the mesh stream, which is held.
	deadline := time.Now().Add(10 * time.Second)
	for meshLn.n.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	// The public stream drops for another reason, then the mesh Hello is refused.
	p.srv.Registry().Disconnect(nodeID)
	for i := 0; i < 200 && p.srv.Registry().Connected(nodeID); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	close(gate)
	// A normal reconnect follows, on the public entrance, and reports why the mesh is held off.
	st := p.waitControl("public reconnect", nodeID, func(st agentsrv.ControlStatus) bool {
		return st.DialAddr == public.Addr().String() && st.SwitchError != ""
	})
	if !strings.Contains(st.SwitchError, "refused") && !strings.Contains(st.SwitchError, "mesh stream ended") {
		t.Fatalf("switch error %q", st.SwitchError)
	}
	// The refused stream was never kept as the control stream: the real panel saw no stream
	// on the mesh address (it has no listener there) and the agent keeps answering.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if r, err := p.srv.Registry().Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Ping{Ping: &agentpb.Ping{}}}); err != nil || !r.GetOk() {
		t.Fatalf("ping after the failed takeover: %v %v", r, err)
	}
	if code := status.Code(errors.New("")); code != codes.Unknown {
		t.Fatal(code)
	}
}

// A takeover whose mesh stream passes the checks but is never answered (no HelloAck, never
// adopted) must leave results on the public stream: the panel never resends what it cannot
// see was lost, since the public conn stays current.
func TestStalledTakeoverKeepsResultsOnCurrentStream(t *testing.T) {
	public, meshLn := listenLoopback(t, "127.0.0.1"), listenLoopback(t, "127.0.0.1")
	meshAddr := meshLn.Addr().String()
	panelDir := t.TempDir()
	p := newMeshPanel(t, memstore.New(), panelDir, public, nil)
	// Behind the mesh address a server with the panel's CA holds every stream unanswered.
	stalled, err := agentsrv.NewServer(agentsrv.Config{DataDir: panelDir, AdvertiseAddr: meshAddr, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, memstore.New())
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan struct{}, 1)
	g2 := stalled.GRPCServer(grpc.ChainStreamInterceptor(func(_ any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
		select {
		case held <- struct{}{}:
		default:
		}
		<-ss.Context().Done()
		return ss.Context().Err()
	}))
	go func() { _ = g2.Serve(meshLn) }()
	defer g2.Stop()
	dir := t.TempDir()
	joinedMesh(t, dir, "127.0.0.1")
	cli := &meshCLI{running: true, self: "127.0.0.1"}
	nodeID, _ := runMeshAgent(t, p, dir, cli, nil)
	p.waitHello(10 * time.Second)
	p.announce(meshAddr)
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the agent never opened the mesh stream")
	}
	time.Sleep(200 * time.Millisecond) // Hello sent; inside the 3 s takeover window
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if r, err := p.srv.Registry().Send(ctx, nodeID, &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Ping{Ping: &agentpb.Ping{}}}); err != nil || !r.GetOk() {
		t.Fatalf("result during the takeover window: %v %v", r, err)
	}
	st := p.waitControl("takeover given up", nodeID, func(st agentsrv.ControlStatus) bool { return st.SwitchError != "" })
	if st.DialAddr != public.Addr().String() || p.gone.Load() != 0 {
		t.Fatalf("stream moved or node went offline: %+v %d", st, p.gone.Load())
	}
}

// After a switch, an agent restart and a panel restart both come back over the mesh address,
// the control address can move, and with the public entrance closed the private reconnect
// still succeeds.
func TestControlPrefersMeshAcrossRestartsAndClosedPublicPort(t *testing.T) {
	public, meshLn := listenLoopback(t, "127.0.0.1"), listenLoopback(t, "127.0.0.2")
	meshAddr := meshLn.Addr().String()
	st := memstore.New()
	panelDir := t.TempDir()
	p := newMeshPanel(t, st, panelDir, public, meshLn)
	dir := t.TempDir()
	joinedMesh(t, dir, "100.64.0.9")
	cli := &meshCLI{running: true, self: "100.64.0.9", peers: map[string]bool{"127.0.0.2": true, "127.0.0.3": true}}
	nodeID, stop := runMeshAgent(t, p, dir, cli, nil)
	p.waitHello(10 * time.Second)
	p.announce(meshAddr)
	p.waitControl("switch", nodeID, func(c agentsrv.ControlStatus) bool { return c.DialAddr == meshAddr })
	for len(p.hellos) > 0 {
		<-p.hellos
	}

	// Agent restart: the first stream is on the mesh address.
	stop()
	for i := 0; i < 200 && p.srv.Registry().Connected(nodeID); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	_, stop = runMeshAgent(t, p, dir, cli, nil)
	if h := p.waitHello(10 * time.Second); h.GetControlDialAddr() != meshAddr {
		t.Fatalf("after agent restart dialed %q", h.GetControlDialAddr())
	}
	p.waitControl("mesh after agent restart", nodeID, func(c agentsrv.ControlStatus) bool { return c.DialAddr == meshAddr })

	// Panel restart (same data dir and store: the CA, the SAN and the stored address survive;
	// Stop closed the listeners, so they are reopened on the same addresses).
	p.stop()
	public, meshLn = relisten(t, public), relisten(t, meshLn)
	p2 := newMeshPanel(t, st, panelDir, public, meshLn)
	if p2.srv.MeshControlAddr() != meshAddr {
		t.Fatalf("restarted panel forgot the mesh address: %q", p2.srv.MeshControlAddr())
	}
	if h := p2.waitHello(15 * time.Second); h.GetControlDialAddr() != meshAddr {
		t.Fatalf("after panel restart dialed %q", h.GetControlDialAddr())
	}
	p2.waitControl("mesh after panel restart", nodeID, func(c agentsrv.ControlStatus) bool { return c.DialAddr == meshAddr })

	// The control address moves (a new control node in the mesh): the agent follows.
	mesh3 := listenLoopback(t, "127.0.0.3")
	go func() { _ = p2.g.Serve(mesh3) }()
	p2.announce(mesh3.Addr().String())
	p2.waitControl("moved control address", nodeID, func(c agentsrv.ControlStatus) bool { return c.DialAddr == mesh3.Addr().String() && c.SwitchError == "" })
	p2.announce(meshAddr)
	p2.waitControl("moved back", nodeID, func(c agentsrv.ControlStatus) bool { return c.DialAddr == meshAddr && c.SwitchError == "" })

	// Public 7001 closed: the stream drops, the reconnect uses the mesh only.
	public.Close()
	time.Sleep(300 * time.Millisecond) // let the last takeover's ack land before the drop
	for len(p2.hellos) > 0 {
		<-p2.hellos
	}
	p2.srv.Registry().Disconnect(nodeID)
	if h := p2.waitHello(15 * time.Second); h.GetControlDialAddr() != meshAddr {
		t.Fatalf("with public closed dialed %q", h.GetControlDialAddr())
	}
	// The gRPC connection to the mesh address is reused (no new TCP accept): the stream is
	// what moved, which the panel's view of the node shows.
	p2.waitControl("mesh-only reconnect", nodeID, func(c agentsrv.ControlStatus) bool { return c.DialAddr == meshAddr })
}

// A mesh stream that keeps dying is held off: the agent degrades to the public entrance for
// the backoff and tries the mesh again later.
func TestControlHoldOffAfterShortMeshSession(t *testing.T) {
	c := &controlState{min: time.Minute, max: 10 * time.Minute}
	now := time.Now()
	c.now = func() time.Time { return now }
	c.endedMeshSession(2*time.Hour, errors.New("x"))
	if c.heldOff() || c.attempts() != 0 {
		t.Fatal("a long session must not hold the mesh off")
	}
	c.endedMeshSession(3*time.Second, errors.New("reset by peer"))
	if c.heldOff() || c.attempts() != 1 {
		t.Fatalf("one short session (a panel restart): held %v attempts %d", c.heldOff(), c.attempts())
	}
	if _, msg := c.snapshot(); !strings.Contains(msg, "mesh stream ended after 3s: reset by peer") {
		t.Fatalf("reason %q", msg)
	}
	c.endedMeshSession(3*time.Second, errors.New("reset by peer"))
	if !c.heldOff() || c.attempts() != 2 {
		t.Fatalf("second short session: held %v attempts %d", c.heldOff(), c.attempts())
	}
	now = now.Add(11 * time.Minute)
	if c.heldOff() {
		t.Fatal("hold-off never ends")
	}
	c.endedMeshSession(time.Second, errors.New("x"))
	c.releaseHold()
	if c.heldOff() {
		t.Fatal("release did not lift the hold")
	}
	c.failed(errors.New("tls: nope"))
	if !c.heldOff() {
		t.Fatal("a failed switch must hold the mesh off")
	}
	c.releaseHold()
	if c.heldOff() {
		t.Fatal("release did not lift the hold")
	}
	c.switched("100.64.0.1:7001")
	if a, e := c.snapshot(); a != "100.64.0.1:7001" || e != "" || c.attempts() != 0 {
		t.Fatalf("after switch: %q %q %d", a, e, c.attempts())
	}
}

// The preferred (mesh) address wins the reconnect race when it is ready within the grace,
// and a ready public address is taken once the grace passed.
func TestReadyPrefersMeshWithinGrace(t *testing.T) {
	fast, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer fast.Close()
	srv := grpc.NewServer()
	go func() { _ = srv.Serve(fast) }()
	defer srv.Stop()
	dead := unusedLocalAddr(t)
	p := &panelConns{conns: map[string]*grpc.ClientConn{}, dial: func(string) []grpc.DialOption {
		return []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	}}
	defer p.closeAll()
	ctx := context.Background()
	// Preferred dead, public live: the public one after the grace.
	start := time.Now()
	i, err := p.ready(ctx, []string{dead, fast.Addr().String()}, 0, 3*time.Second, 0, 300*time.Millisecond)
	if err != nil || i != 1 {
		t.Fatalf("got %d %v", i, err)
	}
	if d := time.Since(start); d < 250*time.Millisecond || d > 2*time.Second {
		t.Fatalf("waited %v for the preferred address", d)
	}
	// Preferred live: taken, even when the rotation index points elsewhere.
	i, err = p.ready(ctx, []string{fast.Addr().String(), dead}, 1, 3*time.Second, 0, 300*time.Millisecond)
	if err != nil || i != 0 {
		t.Fatalf("got %d %v", i, err)
	}
	// Both dead: the usual error.
	if _, err := p.ready(ctx, []string{dead, unusedLocalAddr(t)}, 0, 300*time.Millisecond, 0, 100*time.Millisecond); !errors.Is(err, errNoPanelReady) {
		t.Fatalf("err %v", err)
	}
}
