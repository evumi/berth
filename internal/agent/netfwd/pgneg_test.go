package netfwd

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

func pgPacket(code uint32) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b, 8)
	binary.BigEndian.PutUint32(b[4:], code)
	return b
}

func pgRoute(t *testing.T, backend netip.AddrPort) (netip.AddrPort, *x509.CertPool, *Forwarder) {
	t.Helper()
	f := New(Config{Timing: fast})
	t.Cleanup(f.Close)
	l := freeAddr(t)
	c, k, pool := testCert(t, "pg")
	if err := f.Apply([]RouteSpec{{Key: "pg", Listen: l, Backends: []netip.AddrPort{backend},
		TLS: &TLSSpec{CertPEM: c, KeyPEM: k, Postgres: true}}}); err != nil {
		t.Fatal(err)
	}
	return l, pool, f
}

// A libpq-style client: SSLRequest in the clear, 'S', then the handshake, then plain protocol
// bytes reach the backend through the TLS session.
func TestPostgresSSLRequestNegotiation(t *testing.T) {
	be := newFakeRedis(t, "master", "")
	l, pool, f := pgRoute(t, be.addr())
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Write(pgPacket(pgSSLRequest)); err != nil {
		t.Fatal(err)
	}
	var ans [1]byte
	if _, err := io.ReadFull(c, ans[:]); err != nil || ans[0] != 'S' {
		t.Fatalf("answer %q %v", ans, err)
	}
	tc := tls.Client(c, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"})
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := echo(t, tc, "select 1"); err != nil {
		t.Fatal(err)
	}
	if st := f.Stats()[0]; st.Accepted != 1 {
		t.Fatalf("%+v", st)
	}
}

// GSSENCRequest is declined with 'N' and the client may then ask for SSL on the same connection.
func TestPostgresGSSENCThenSSL(t *testing.T) {
	be := newFakeRedis(t, "master", "")
	l, pool, _ := pgRoute(t, be.addr())
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	var ans [1]byte
	for _, req := range []struct {
		code uint32
		want byte
	}{{pgGSSENCRequest, 'N'}, {pgSSLRequest, 'S'}} {
		if _, err := c.Write(pgPacket(req.code)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c, ans[:]); err != nil || ans[0] != req.want {
			t.Fatalf("code %d: answer %q %v", req.code, ans, err)
		}
	}
	tc := tls.Client(c, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"})
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := echo(t, tc, "x"); err != nil {
		t.Fatal(err)
	}
}

// PostgreSQL 17 direct negotiation: the TLS handshake starts at once with ALPN "postgresql".
func TestPostgresDirectTLS(t *testing.T) {
	be := newFakeRedis(t, "master", "")
	l, pool, _ := pgRoute(t, be.addr())
	tc, err := tls.Dial("tcp", l.String(), &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", NextProtos: []string{"postgresql"}})
	if err != nil {
		t.Fatal(err)
	}
	defer tc.Close()
	if p := tc.ConnectionState().NegotiatedProtocol; p != "postgresql" {
		t.Fatalf("ALPN %q", p)
	}
	if err := echo(t, tc, "direct"); err != nil {
		t.Fatal(err)
	}
}

// A plaintext StartupMessage (protocol 3.0), a plaintext CancelRequest and junk are refused with
// an error and never reach the backend.
func TestPostgresPlaintextRefused(t *testing.T) {
	be := newFakeRedis(t, "master", "")
	l, _, f := pgRoute(t, be.addr())
	for name, first := range map[string][]byte{
		"startup": append([]byte{0, 0, 0, 8}, 0, 3, 0, 0),
		"cancel":  pgPacket(80877102),
		"junk":    []byte("GET / HT"),
	} {
		c, err := net.Dial("tcp", l.String())
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write(first); err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(c)
		if name != "junk" && (len(b) == 0 || b[0] != 'E') {
			t.Fatalf("%s: reply %q, want an ErrorResponse", name, b)
		}
		if name == "junk" && len(b) > 0 && b[0] != 'E' {
			t.Fatalf("%s: reply %q", name, b)
		}
		c.Close()
	}
	if be.accepted.Load() != 0 {
		t.Fatalf("a plaintext client reached the backend (%d connections)", be.accepted.Load())
	}
	if st := f.Stats()[0]; st.HandshakeErrors != 3 {
		t.Fatalf("%+v", st)
	}
}

// Bytes pipelined behind the SSLRequest (before the 'S') must not pass: they land in the
// handshake, which fails.
func TestPostgresPipelinedAfterSSLRequestFails(t *testing.T) {
	be := newFakeRedis(t, "master", "")
	l, _, _ := pgRoute(t, be.addr())
	c, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = c.Write(append(pgPacket(pgSSLRequest), []byte("PIPELINED-STARTUP")...))
	b, _ := io.ReadAll(c)
	if len(b) > 0 && b[0] == 'E' {
		t.Fatal("pipelined plaintext was processed as protocol")
	}
	if be.accepted.Load() != 0 {
		t.Fatal("backend reached")
	}
}
