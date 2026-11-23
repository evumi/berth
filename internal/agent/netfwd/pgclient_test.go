package netfwd

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// fakePostgres accepts a plaintext StartupMessage, answers AuthenticationOk and ReadyForQuery,
// and echoes "SELECT 1" style queries with a single empty result: enough for a real client
// library to complete a connection through the forwarder.
func fakePostgres(t *testing.T) netip.AddrPort {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	msg := func(typ byte, body ...byte) []byte {
		out := []byte{typ, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(out[1:], uint32(len(body)+4))
		return append(out, body...)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var n [4]byte
				if _, err := io.ReadFull(c, n[:]); err != nil {
					return
				}
				rest := make([]byte, binary.BigEndian.Uint32(n[:])-4)
				if _, err := io.ReadFull(c, rest); err != nil {
					return
				}
				if binary.BigEndian.Uint32(rest) != 196608 { // protocol 3.0 only: SSLRequest must never arrive
					return
				}
				_, _ = c.Write(msg('R', 0, 0, 0, 0))
				_, _ = c.Write(msg('S', append([]byte("server_version\x00"), append([]byte("17.0"), 0)...)...))
				_, _ = c.Write(msg('K', 0, 0, 0, 1, 0, 0, 0, 2))
				_, _ = c.Write(msg('Z', 'I'))
				// Terminate (X) or anything else ends it.
				b := make([]byte, 1)
				_, _ = c.Read(b)
			}()
		}
	}()
	return netip.MustParseAddrPort(ln.Addr().String())
}

// A real PostgreSQL client library (pgx) completes sslmode=verify-full through the route, which
// proves SSLRequest handling and TLS from a client that was not written against it; sslmode=disable
// and sslmode=prefer-without-TLS never reach the backend.
func TestPostgresRealClientThroughTheRoute(t *testing.T) {
	be := fakePostgres(t)
	f := New(Config{Timing: fast})
	defer f.Close()
	listen := freeAddr(t)
	cert, key, _ := testCert(t, "pg")
	if err := f.Apply([]RouteSpec{{Key: "pg", Listen: listen, Backends: []netip.AddrPort{be}, TLS: &TLSSpec{CertPEM: cert, KeyPEM: key, Postgres: true}}}); err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	dsn := func(mode string) string {
		return fmt.Sprintf("host=%s port=%d user=app dbname=app sslmode=%s sslrootcert=%s connect_timeout=3", listen.Addr(), listen.Port(), mode, ca)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, mode := range []string{"require", "verify-ca", "verify-full"} {
		c, err := pgconn.Connect(ctx, dsn(mode))
		if err != nil {
			t.Fatalf("sslmode=%s: %v", mode, err)
		}
		_ = c.Close(ctx)
	}
	// Plaintext clients are refused.
	if c, err := pgconn.Connect(ctx, dsn("disable")); err == nil {
		_ = c.Close(ctx)
		t.Fatal("a plaintext client connected")
	}
}
