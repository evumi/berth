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

func TestDialIngressTLSValidationAndErrors(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer tlsSrv.Close()
	_, port, _ := net.SplitHostPort(tlsSrv.Listener.Addr().String())
	old := ingressPort
	ingressPort = port
	defer func() { ingressPort = old }()
	pool := x509.NewCertPool()
	pool.AddCert(tlsSrv.Certificate())
	dialer := &net.Dialer{Timeout: time.Second}

	tests := []struct {
		name         string
		nodes        fakeIngressNodes
		ok           bool
		wantNoIngErr bool
	}{
		{"none connected", nil, false, true},
		{"no backend address", fakeIngressNodes{{ID: "a"}}, false, true},
		{"skips a node without an address", fakeIngressNodes{{ID: "a"}, {ID: "b", BackendIP: "127.0.0.1"}}, true, false},
		// When a connected ingress fails TLS, do not prepend a misleading errNoIngress.
		{"connected node tls failure does not report no ingress", fakeIngressNodes{{ID: "b", BackendIP: "127.0.0.1"}}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tlsCfg := &tls.Config{RootCAs: pool}
			if !tt.ok && !tt.wantNoIngErr {
				// Empty pool forces certificate verification failure against the connected test server.
				tlsCfg = &tls.Config{RootCAs: x509.NewCertPool()}
			}
			conn, err := dialIngressTLS(context.Background(), dialer, tt.nodes, "example.com", tlsCfg)
			if tt.ok {
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				conn.Close()
				return
			}
			if err == nil {
				conn.Close()
				t.Fatal("expected error")
			}
			if got := errors.Is(err, errNoIngress); got != tt.wantNoIngErr {
				t.Fatalf("errors.Is(err, errNoIngress) = %v, want %v (err=%v)", got, tt.wantNoIngErr, err)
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

func TestDialIngressTLSSplitsTightDeadlineAcrossNodes(t *testing.T) {
	// First node accepts TCP and stalls TLS forever; with a tight parent deadline smaller than
	// dialer.Timeout, dialIngressTLS must still budget time to fail over to the second node.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer tlsSrv.Close()
	_, port, err := net.SplitHostPort(tlsSrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	stallIP := "127.0.0.2"
	stallLn, err := net.Listen("tcp", net.JoinHostPort(stallIP, port))
	if err != nil {
		stallIP = "::1"
		stallLn, err = net.Listen("tcp", net.JoinHostPort(stallIP, port))
		if err != nil {
			t.Skipf("cannot bind second loopback listener on port %s: %v", port, err)
		}
	}
	defer stallLn.Close()
	unblock := make(chan struct{})
	defer close(unblock)
	go func() {
		if c, acceptErr := stallLn.Accept(); acceptErr == nil {
			<-unblock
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
		{ID: "stalled", BackendIP: stallIP},
		{ID: "healthy", BackendIP: "127.0.0.1"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	conn, err := dialIngressTLS(ctx, &net.Dialer{Timeout: 5 * time.Second}, nodes, "example.com", &tls.Config{RootCAs: pool})
	if err != nil {
		t.Fatalf("dialIngressTLS starved healthy fallback under tight deadline: %v", err)
	}
	_ = conn.Close()
}
