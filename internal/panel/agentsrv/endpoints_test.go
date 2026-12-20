package agentsrv

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestValidPanelEndpoints(t *testing.T) {
	got, err := ValidPanelEndpoints([]string{" New.Example.com:7443 ", "new.example.com:7443", "[2001:db8::1]:7443"})
	if err != nil || !slices.Equal(got, []string{"new.example.com:7443", "[2001:db8::1]:7443"}) {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range [][]string{{"no-port"}, {"host:0"}, {"host:99999"}, {":7443"}, {"a b:1"}, {"$(x):1"},
		{"a:1", "b:1", "c:1", "d:1", "e:1", "f:1", "g:1", "h:1", "i:1"}} {
		if _, err := ValidPanelEndpoints(bad); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%v accepted", bad)
		}
	}
}

// recvEndpoints answers commands until a SetPanelEndpoints arrives and returns its list.
func recvEndpoints(t *testing.T, a *fakeAgent) []string {
	t.Helper()
	got := make(chan []string, 1)
	go func() {
		for {
			m, err := a.stream.Recv()
			if err != nil {
				return
			}
			_ = a.stream.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Result{Result: &agentpb.CommandResult{RequestId: m.GetRequestId(), Ok: true}}})
			if e := m.GetPanelEndpoints(); e != nil {
				got <- e.GetAddrs()
				return
			}
		}
	}()
	select {
	case addrs := <-got:
		return addrs
	case <-time.After(5 * time.Second):
		t.Fatal("no SetPanelEndpoints")
		return nil
	}
}

func TestAgentEndpointsPush(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, err := h.srv.CreateJoinToken(ctx, false, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "test", PanelEndpointsSupported: true})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })

	stored, err := h.srv.SetAgentEndpoints(ctx, []string{"New.Example.com:7443"})
	if err != nil || !slices.Equal(stored, []string{"new.example.com:7443"}) {
		t.Fatalf("%v %v", stored, err)
	}
	if got := recvEndpoints(t, a); !slices.Equal(got, stored) {
		t.Fatalf("pushed %v", got)
	}
	waitFor(t, "status", func() bool {
		st := h.srv.AgentEndpointStatus()
		return len(st) == 1 && st[0].Supported && slices.Equal(st[0].Endpoints, stored)
	})
	if got, _ := h.srv.AgentEndpoints(ctx); !slices.Equal(got, stored) {
		t.Fatalf("stored %v", got)
	}

	// The listener certificate now covers the new host, so agents can verify it there.
	tc := h.mtls(e.cert)
	tc.ServerName = "new.example.com"
	conn, err := tls.Dial("tcp", h.addr, tc)
	if err != nil {
		t.Fatalf("certificate does not cover the endpoint host: %v", err)
	}
	conn.Close()

	// A reconnect with a stale list gets the current one; one that has it gets nothing.
	a.cancel()
	waitFor(t, "offline", func() bool { return !h.srv.Registry().Connected(e.id) })
	a, err = h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "test", PanelEndpointsSupported: true, PanelEndpoints: []string{"old.example.com:7443"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := recvEndpoints(t, a); !slices.Equal(got, stored) {
		t.Fatalf("pushed on connect %v", got)
	}
	a.cancel()

	// A restarted panel keeps the list and the certificate SANs.
	srv2, err := NewServer(Config{DataDir: h.srv.cfg.DataDir, AdvertiseAddr: h.addr}, h.st)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(srv2.cert.Load().Leaf.DNSNames, "new.example.com") {
		t.Fatalf("SANs after restart %v", srv2.cert.Load().Leaf.DNSNames)
	}
}

func TestValidRetiredEndpoints(t *testing.T) {
	got, err := ValidRetiredEndpoints([]string{" Old.Example.com:7001 ", "old.example.com:7001", "45.1.2.3:7001"})
	if err != nil || !slices.Equal(got, []string{"old.example.com:7001", "45.1.2.3:7001"}) {
		t.Fatalf("%v %v", got, err)
	}
	var sixteen, seventeen []string
	for i := range 17 {
		a := fmt.Sprintf("h%d.example.com:7001", i)
		seventeen = append(seventeen, a)
		if i < 16 {
			sixteen = append(sixteen, a)
		}
	}
	if _, err := ValidRetiredEndpoints(sixteen); err != nil {
		t.Fatalf("16 rejected: %v", err)
	}
	for _, bad := range [][]string{{"no-port"}, {"host:0"}, {"$(x):1"}, seventeen} {
		if _, err := ValidRetiredEndpoints(bad); !errors.Is(err, core.ErrInvalid) {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestAgentRetiredEndpoints(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, err := h.srv.CreateJoinToken(ctx, false, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	a, err := h.connect(e, &agentpb.Hello{NodeId: e.id, Version: "test", PanelEndpointsSupported: true})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })
	ch := pushes(a)

	if got, err := h.srv.AgentRetiredEndpoints(ctx); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("unset: %#v %v", got, err)
	}
	if _, err := h.srv.SetAgentEndpoints(ctx, []string{"new.example.com:7443", "old.example.com:7001"}); err != nil {
		t.Fatal(err)
	}
	recvPush(ch, 5*time.Second)

	// A live address cannot be retired.
	if _, err := h.srv.SetAgentRetiredEndpoints(ctx, []string{"OLD.example.com:7001"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("live address retired: %v", err)
	}
	// Once it leaves the live list it can; the push carries it.
	if _, err := h.srv.SetAgentEndpoints(ctx, []string{"new.example.com:7443"}); err != nil {
		t.Fatal(err)
	}
	recvPush(ch, 5*time.Second)
	stored, err := h.srv.SetAgentRetiredEndpoints(ctx, []string{"OLD.example.com:7001"})
	if err != nil || !slices.Equal(stored, []string{"old.example.com:7001"}) {
		t.Fatalf("%v %v", stored, err)
	}
	p := recvPush(ch, 5*time.Second)
	if p == nil || !slices.Equal(p.GetRetired(), stored) || !slices.Equal(p.GetAddrs(), []string{"new.example.com:7443"}) {
		t.Fatalf("push %v", p)
	}
	if got, _ := h.srv.AgentRetiredEndpoints(ctx); !slices.Equal(got, stored) {
		t.Fatalf("stored %v", got)
	}

	// Setting the live list removes what it names from the retired one.
	if _, err := h.srv.SetAgentEndpoints(ctx, []string{"new.example.com:7443", "old.example.com:7001"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.srv.AgentRetiredEndpoints(ctx); len(got) != 0 {
		t.Fatalf("retired still %v", got)
	}
	p = recvPush(ch, 5*time.Second)
	if p == nil || len(p.GetRetired()) != 0 || len(p.GetAddrs()) != 2 {
		t.Fatalf("push %v", p)
	}
}

func TestIngressHosts(t *testing.T) {
	got := IngressHosts([]string{"100.64.0.4:7001", "198.51.100.9:443", "Agents.Example.com:443", "agents.example.com:443",
		"panel.example.com:7001", "[2001:db8::1]:443", "other.example.com.:443", "bad"})
	if want := []string{"agents.example.com", "other.example.com"}; !slices.Equal(got, want) {
		t.Fatalf("IngressHosts = %v, want %v", got, want)
	}
}

// A name:443 endpoint is known to the router as soon as it is set, the listener certificate
// covers it (an agent that checks the name still connects), and taking it off the list takes
// it away.
func TestSetAgentEndpointsTracksIngressHosts(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	if got := h.srv.IngressHosts(); len(got) != 0 {
		t.Fatalf("before: %v", got)
	}
	if _, err := h.srv.SetAgentEndpoints(ctx, []string{"100.64.0.4:7001", "agents.example.com:443"}); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.IngressHosts(); !slices.Equal(got, []string{"agents.example.com"}) {
		t.Fatalf("ingress hosts %v", got)
	}
	cert, err := h.srv.getCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := leaf.VerifyHostname("agents.example.com"); err != nil {
		t.Fatalf("listener certificate: %v", err)
	}
	if _, err := h.srv.SetAgentEndpoints(ctx, []string{"100.64.0.4:7001"}); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.IngressHosts(); len(got) != 0 {
		t.Fatalf("after removal: %v", got)
	}
}

// An agent that was away when an address was un-retired still holds it. Hello says so, and the
// panel sends the current (empty) list; an agent whose list matches gets nothing.
func TestReconnectingAgentLearnsTheRetiredListWasCleared(t *testing.T) {
	h := newHarness(t, Config{})
	ctx := context.Background()
	token, _, _, err := h.srv.CreateJoinToken(ctx, false, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	e, err := h.enroll(token)
	if err != nil {
		t.Fatal(err)
	}
	hello := func(retired ...string) *agentpb.Hello {
		return &agentpb.Hello{NodeId: e.id, Version: "test", PanelEndpointsSupported: true, PanelEndpointsRetiredSupported: true, PanelEndpointsRetired: retired}
	}
	a, err := h.connect(e, hello("old.example.com:7001"))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected", func() bool { return h.srv.Registry().Connected(e.id) })
	p := recvPush(pushes(a), 5*time.Second)
	if p == nil || len(p.GetRetired()) != 0 {
		t.Fatalf("a stale retired list was not cleared: %v", p)
	}
	// Until the panel has the agent's answer the push is in flight, and a command in flight
	// is sent again on the node's next stream.
	waitFor(t, "push acknowledged", func() bool {
		for _, c := range h.srv.reg.endpointConns() {
			c.epMu.Lock()
			done := c.retired != nil && len(c.retired) == 0
			c.epMu.Unlock()
			if done {
				return true
			}
		}
		return false
	})
	a.cancel()
	waitFor(t, "offline", func() bool { return !h.srv.Registry().Connected(e.id) })
	if a, err = h.connect(e, hello()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "connected again", func() bool { return h.srv.Registry().Connected(e.id) })
	if p := recvPush(pushes(a), 300*time.Millisecond); p != nil {
		t.Fatalf("pushed to an agent that is up to date: addrs=%q retired=%q mesh=%q", p.GetAddrs(), p.GetRetired(), p.GetMeshControlAddr())
	}
}
