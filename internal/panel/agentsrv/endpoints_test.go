package agentsrv

import (
	"context"
	"crypto/tls"
	"errors"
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
