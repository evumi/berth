package analytics

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type fakeIngressNodes []core.Node

func (f fakeIngressNodes) IngressNodes(context.Context) ([]core.Node, error) { return f, nil }

func TestDialIngressPicksAnsweringNode(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	old := ingressPort
	ingressPort = port
	defer func() { ingressPort = old }()
	dialer := &net.Dialer{Timeout: time.Second}

	tests := []struct {
		name  string
		nodes fakeIngressNodes
		ok    bool
	}{
		{"none connected", nil, false},
		{"no backend address", fakeIngressNodes{{ID: "a"}}, false},
		{"skips a node without an address", fakeIngressNodes{{ID: "a"}, {ID: "b", BackendIP: "127.0.0.1"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := dialIngress(context.Background(), dialer, tt.nodes)
			if tt.ok {
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				conn.Close()
				return
			}
			if !errors.Is(err, errNoIngress) {
				t.Fatalf("err = %v, want errNoIngress", err)
			}
		})
	}
}

func TestOrderIngressNodesPrefersLocalHost(t *testing.T) {
	in := []core.Node{
		{ID: "a", BackendIP: "100.64.0.2"},
		{ID: "b", BackendIP: ""},
		{ID: "c", BackendIP: "100.64.0.4"},
		{ID: "d", BackendIP: "127.0.0.1"},
		{ID: "e", BackendIP: "100.64.0.7"},
	}
	got := orderIngressNodes(in, []netip.Addr{netip.MustParseAddr("100.64.0.4")})
	want := []string{"c", "d", "a", "e"}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d (%+v)", len(got), len(want), got)
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Fatalf("order[%d] = %s, want %s (full=%+v)", i, got[i].ID, id, got)
		}
	}
}

func TestDialIngressTLSFallsBackAfterHandshakeFailure(t *testing.T) {
	// Start a healthy TLS listener on 127.0.0.1:<port> and a broken plain-TCP listener on [::1]:<port>
	// (or another loopback IPv4 address if IPv6 loopback is unavailable) sharing the same port.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer tlsSrv.Close()
	_, port, err := net.SplitHostPort(tlsSrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	brokenIP := "127.0.0.2"
	brokenLn, err := net.Listen("tcp", net.JoinHostPort(brokenIP, port))
	if err != nil {
		brokenIP = "::1"
		brokenLn, err = net.Listen("tcp", net.JoinHostPort(brokenIP, port))
		if err != nil {
			t.Skipf("cannot bind second loopback listener on port %s: %v", port, err)
		}
	}
	defer brokenLn.Close()
	brokenDone := make(chan struct{})
	go func() {
		defer close(brokenDone)
		c, acceptErr := brokenLn.Accept()
		if acceptErr == nil {
			_, _ = c.Write([]byte("not-tls"))
			_ = c.Close()
		}
	}()

	oldPort := ingressPort
	ingressPort = port
	defer func() { ingressPort = oldPort }()
	oldLocal := localHostAddrs
	localHostAddrs = func() []netip.Addr { return nil }
	defer func() { localHostAddrs = oldLocal }()

	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	nodes := fakeIngressNodes{
		{ID: "broken", BackendIP: brokenIP},
		{ID: "healthy", BackendIP: "127.0.0.1"},
	}
	conn, err := dialIngressTLS(context.Background(), &net.Dialer{Timeout: 2 * time.Second}, nodes, "example.com", &tls.Config{RootCAs: pool})
	if err != nil {
		t.Fatalf("dialIngressTLS did not fall back after TLS handshake failure: %v", err)
	}
	_ = conn.Close()
	<-brokenDone
}
