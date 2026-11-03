package agentsrv

import (
	"context"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestControlPathOf(t *testing.T) {
	for addr, want := range map[string]string{
		"100.64.0.5:41234": "mesh", "[fd7a:115c:a1e0::5]:1": "mesh", "100.64.0.5": "mesh",
		"203.0.113.9:7001": "public", "127.0.0.1:5": "public", "[::1]:5": "public", "": "public", "100.128.0.1:1": "public",
	} {
		if got := ControlPathOf(addr); got != want {
			t.Errorf("%q: %s, want %s", addr, got, want)
		}
	}
}

// pushes answers every command on the stream (one reader per stream) and yields each
// SetPanelEndpoints it saw.
func pushes(a *fakeAgent) <-chan *agentpb.SetPanelEndpoints {
	got := make(chan *agentpb.SetPanelEndpoints, 8)
	go func() {
		defer close(got)
		for {
			m, err := a.stream.Recv()
			if err != nil {
				return
			}
			_ = a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Result{Result: &agentpb.CommandResult{RequestId: m.GetRequestId(), Ok: true}}})
			if e := m.GetPanelEndpoints(); e != nil {
				got <- e
			}
		}
	}()
	return got
}

func recvPush(ch <-chan *agentpb.SetPanelEndpoints, within time.Duration) *agentpb.SetPanelEndpoints {
	select {
	case e := <-ch:
		return e
	case <-time.After(within):
		return nil
	}
}

// The mesh control address is covered by the listener certificate before agents hear of it,
// stored across restarts, pushed only to agents that take one, and never pushed while unknown.
func TestMeshControlAddressPushAndCert(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	_, port, _ := net.SplitHostPort(h.addr)
	meshAddr := "100.64.0.1:" + port
	var src atomic.Value
	src.Store("")
	h.srv.SetMeshControlAddr(func() string { return src.Load().(string) })
	h.srv.RefreshMeshControl(ctx) // unknown yet: nothing stored
	if got := h.srv.MeshControlAddr(); got != "" {
		t.Fatalf("mesh control before sync: %q", got)
	}

	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	newAgent, err := h.connect(e, &agentpb.Hello{NodeId: e.id, PanelEndpointsSupported: true, MeshControlSupported: true})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })
	newPushes := pushes(newAgent)
	if p := recvPush(newPushes, 300*time.Millisecond); p != nil {
		t.Fatalf("pushed without a mesh address: %v", p)
	}

	src.Store(meshAddr)
	h.srv.RefreshMeshControl(ctx)
	if got := h.srv.MeshControlAddr(); got != meshAddr {
		t.Fatalf("mesh control = %q", got)
	}
	leaf := h.srv.cert.Load().Leaf
	if !slices.ContainsFunc(leaf.IPAddresses, func(ip net.IP) bool { return ip.String() == "100.64.0.1" }) {
		t.Fatalf("certificate IPs %v lack the mesh address", leaf.IPAddresses)
	}
	p := recvPush(newPushes, 5*time.Second)
	if p == nil || p.GetMeshControlAddr() != meshAddr || len(p.GetAddrs()) != 0 {
		t.Fatalf("push = %v", p)
	}
	waitFor(t, "status", func() bool {
		st := h.srv.AgentEndpointStatus()
		return len(st) == 1 && st[0].MeshControlSupported && st[0].MeshControl == meshAddr
	})
	// Endpoint changes keep the mesh SAN.
	if _, err := h.srv.SetAgentEndpoints(ctx, []string{"new.example.com:7443"}); err != nil {
		t.Fatal(err)
	}
	leaf = h.srv.cert.Load().Leaf
	if !slices.Contains(leaf.DNSNames, "new.example.com") || len(leaf.IPAddresses) == 0 {
		t.Fatalf("SANs after endpoint change: %v %v", leaf.DNSNames, leaf.IPAddresses)
	}
	newAgent.cancel()
	waitFor(t, "offline", func() bool { return !h.srv.Registry().Connected(e.id) })

	// An agent that already has the address and the list is left alone; an older agent that
	// never takes a mesh address gets a push only for the list.
	token2, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e2, _ := h.enroll(token2)
	current, _ := h.connect(e2, &agentpb.Hello{NodeId: e2.id, PanelEndpointsSupported: true, MeshControlSupported: true,
		MeshControlAddr: meshAddr, PanelEndpoints: []string{"new.example.com:7443"}})
	if p := recvPush(pushes(current), 300*time.Millisecond); p != nil {
		t.Fatalf("current agent pushed: %v", p)
	}
	current.cancel()
	old, _ := h.connect(e2, &agentpb.Hello{NodeId: e2.id, PanelEndpointsSupported: true, PanelEndpoints: []string{"new.example.com:7443"}})
	if p := recvPush(pushes(old), 300*time.Millisecond); p != nil {
		t.Fatalf("old agent with the list pushed: %v", p)
	}
	old.cancel()

	// A restarted panel keeps the address and the SAN before its first mesh sync.
	srv2, err := NewServer(Config{DataDir: h.srv.cfg.DataDir, AdvertiseAddr: h.addr}, h.st)
	if err != nil {
		t.Fatal(err)
	}
	if srv2.MeshControlAddr() != meshAddr || len(srv2.cert.Load().Leaf.IPAddresses) == 0 {
		t.Fatalf("after restart: %q %v", srv2.MeshControlAddr(), srv2.cert.Load().Leaf.IPAddresses)
	}
	// Without a mesh the stored address is cleared.
	srv2.SetMeshControlAddr(nil)
	srv2.RefreshMeshControl(ctx)
	if srv2.MeshControlAddr() != "" || len(srv2.cert.Load().Leaf.IPAddresses) != 1 {
		t.Fatalf("after mesh removal: %q %v", srv2.MeshControlAddr(), srv2.cert.Load().Leaf.IPAddresses)
	}
}

// ControlStatus comes from the live stream: its peer address decides the path, heartbeats
// carry the agent's dial report, and a replacing stream (the agent's takeover) supersedes
// the old one without an offline mark.
func TestControlStatusFollowsTheLiveStream(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, _ := h.srv.CreateJoinToken(ctx, false, "u")
	e, _ := h.enroll(token)
	reg := h.srv.Registry()
	if _, ok := reg.ControlStatus(e.id); ok {
		t.Fatal("status before connect")
	}
	first, err := h.connect(e, &agentpb.Hello{NodeId: e.id, MeshControlSupported: true, ControlDialAddr: "203.0.113.7:7001"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", func() bool { return reg.Connected(e.id) })
	st, ok := reg.ControlStatus(e.id)
	if !ok || st.Path != "public" || st.DialAddr != "203.0.113.7:7001" || st.SwitchError != "" {
		t.Fatalf("status = %+v", st)
	}
	if host, _, _ := net.SplitHostPort(st.RemoteAddr); host != "127.0.0.1" {
		t.Fatalf("remote = %q", st.RemoteAddr)
	}
	_ = first.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Heartbeat{Heartbeat: &agentpb.Heartbeat{
		AtUnix: time.Now().Unix(), ControlDialAddr: "203.0.113.7:7001", ControlSwitchError: "tls: certificate does not cover 100.64.0.1",
	}}})
	waitFor(t, "switch error", func() bool { st, _ := reg.ControlStatus(e.id); return st.SwitchError != "" })

	var disconnects atomic.Int32
	h.srv.SetHooks(Hooks{OnDisconnect: func(string) { disconnects.Add(1) }})
	second, err := h.connect(e, &agentpb.Hello{NodeId: e.id, MeshControlSupported: true, ControlDialAddr: "100.64.0.1:7001"})
	if err != nil {
		t.Fatal(err)
	}
	// The panel adopts the new stream and ends the old one: that is the agent's takeover signal.
	if err := first.await(); status.Code(err) != codes.Canceled {
		t.Fatalf("old stream ended with %v, want Canceled", err)
	}
	waitFor(t, "replaced", func() bool { st, _ := reg.ControlStatus(e.id); return st.DialAddr == "100.64.0.1:7001" && st.SwitchError == "" })
	n, _ := h.st.System().Node(ctx, e.id)
	if n.Status != core.NodeOnline || disconnects.Load() != 0 {
		t.Fatalf("after replacement: status %s, disconnects %d", n.Status, disconnects.Load())
	}
	second.cancel()
	waitFor(t, "offline", func() bool { n, _ := h.st.System().Node(ctx, e.id); return n.Status == core.NodeOffline })
}
