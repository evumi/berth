package netfwd

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/netip"
	"testing"
	"time"
)

// testCert issues a self-signed certificate for 127.0.0.1 (the database's external host).
func testCert(t *testing.T, cn string) (certPEM, keyPEM []byte, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kd, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
	pool = x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return certPEM, keyPEM, pool
}

func dialTLS(addr netip.AddrPort, pool *x509.CertPool, max uint16) (*tls.Conn, error) {
	d := &net.Dialer{Timeout: 2 * time.Second}
	return tls.DialWithDialer(d, "tcp", addr.String(), &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MaxVersion: max})
}

func TestTLSRouteTerminatesAndRotates(t *testing.T) {
	m0 := newFakeRedis(t, "master", "pw")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	c1, k1, pool1 := testCert(t, "one")
	spec := RouteSpec{Key: "e|redis|ext", Listen: l, Redis: &RedisSpec{Members: []netip.AddrPort{m0.addr()}, User: "u", Password: "pw", Primary: m0.addr()},
		TLS: &TLSSpec{CertPEM: c1, KeyPEM: k1}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "master known", 2*time.Second, func() bool { return f.Stats()[0].MasterKnown })
	old, err := dialTLS(l, pool1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if v := old.ConnectionState().Version; v != tls.VersionTLS13 {
		t.Fatalf("version %x", v)
	}
	auth(t, old, "pw")
	if err := echo(t, old, "over-tls"); err != nil {
		t.Fatal(err)
	}
	// TLS 1.1 is refused like HAProxy's ssl-min-ver TLSv1.2; so is plaintext.
	if c, err := dialTLS(l, pool1, tls.VersionTLS11); err == nil {
		c.Close()
		t.Fatal("TLS 1.1 accepted")
	}
	if c, err := dialTLS(l, pool1, tls.VersionTLS12); err != nil {
		t.Fatalf("TLS 1.2: %v", err)
	} else {
		c.Close()
	}
	plain, err := net.Dial("tcp", l.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := echo(t, plain, "x"); err == nil {
		t.Fatal("plaintext forwarded")
	}
	plain.Close()

	// Rotation: new handshakes get the new certificate, the established session keeps going.
	c2, k2, pool2 := testCert(t, "two")
	spec.TLS = &TLSSpec{CertPEM: c2, KeyPEM: k2}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	if c, err := dialTLS(l, pool1, 0); err == nil {
		c.Close()
		t.Fatal("old certificate still served")
	}
	nc, err := dialTLS(l, pool2, 0)
	if err != nil {
		t.Fatal(err)
	}
	nc.Close()
	if err := echo(t, old, "still"); err != nil {
		t.Fatalf("session closed by rotation: %v", err)
	}
	// An empty certificate (the agent restarted, its state file has no key) keeps the current one.
	spec.TLS = &TLSSpec{}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	if c, err := dialTLS(l, pool2, 0); err != nil {
		t.Fatalf("kept certificate: %v", err)
	} else {
		c.Close()
	}
	// An invalid one is refused (naming no key material) and keeps it too.
	spec.TLS = &TLSSpec{CertPEM: c1, KeyPEM: k2}
	if err := f.Apply([]RouteSpec{spec}); err == nil {
		t.Fatal("mismatched key accepted")
	}
	if err := echo(t, old, "after-bad"); err != nil {
		t.Fatal(err)
	}
	if st := f.Stats()[0]; st.HandshakeErrors == 0 || !st.TLSReady {
		t.Fatalf("stats %+v", st)
	}
	// Removing the route (access turned off) closes its sessions.
	if err := f.Apply(nil); err != nil {
		t.Fatal(err)
	}
	if err := echo(t, old, "gone"); err == nil {
		t.Fatal("session survived the route's removal")
	}
}

func TestTLSRouteWithoutCertificateRefused(t *testing.T) {
	f := New(Config{Timing: fast})
	defer f.Close()
	err := f.Apply([]RouteSpec{{Key: "k", Listen: freeAddr(t), Backends: []netip.AddrPort{freeAddr(t)}, TLS: &TLSSpec{}}})
	if err == nil {
		t.Fatal("a TLS route without a certificate was opened")
	}
}

func TestTLSHandshakeTimeoutAndLimit(t *testing.T) {
	m0 := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast, MaxHandshakes: 2})
	defer f.Close()
	l := freeAddr(t)
	c, k, pool := testCert(t, "one")
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{m0.addr()},
		TLS: &TLSSpec{CertPEM: c, KeyPEM: k, HandshakeTimeout: 300 * time.Millisecond}}}); err != nil {
		t.Fatal(err)
	}
	// Two silent clients time out; with both slots taken, a third client waits for one.
	var silent []net.Conn
	for range 2 {
		s, err := net.Dial("tcp", l.String())
		if err != nil {
			t.Fatal(err)
		}
		silent = append(silent, s)
	}
	f.handshakes <- struct{}{}
	f.handshakes <- struct{}{}
	free := time.AfterFunc(150*time.Millisecond, func() { <-f.handshakes; <-f.handshakes })
	defer free.Stop()
	start := time.Now()
	late, err := dialTLS(l, pool, 0)
	if err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < 150*time.Millisecond {
		t.Fatalf("the handshake did not wait for a slot (%v)", waited)
	}
	if err := echo(t, late, "late"); err != nil {
		t.Fatal(err)
	}
	late.Close()
	for _, s := range silent {
		_ = s.SetReadDeadline(time.Now().Add(2 * time.Second))
		b := make([]byte, 1)
		if _, err := s.Read(b); err == nil {
			t.Fatal("silent client got data")
		}
		s.Close()
	}
	// Once the slots are free, a handshake succeeds at once.
	tc, err := dialTLS(l, pool, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := echo(t, tc, "ok"); err != nil {
		t.Fatal(err)
	}
	tc.Close()
	if f.Stats()[0].HandshakeErrors < 2 {
		t.Fatalf("stats %+v", f.Stats()[0])
	}
}

func TestTLSRouteHandoffKeepsListenerClosesSessions(t *testing.T) {
	m0 := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast})
	l := freeAddr(t)
	c, k, pool := testCert(t, "one")
	spec := RouteSpec{Key: "k", Listen: l, Backends: []netip.AddrPort{m0.addr()}, TLS: &TLSSpec{CertPEM: c, KeyPEM: k}}
	if err := f.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	tc, err := dialTLS(l, pool, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := echo(t, tc, "a"); err != nil {
		t.Fatal(err)
	}
	files, state, err := f.Handoff()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 {
		t.Fatalf("handed over %d files, want the listener only", len(files))
	}
	for _, b := range [][]byte{c, k} {
		if bytes.Contains(state, b) {
			t.Fatal("certificate material in the handoff state")
		}
	}
	if err := echo(t, tc, "b"); err == nil {
		t.Fatal("TLS session survived the handoff")
	}
	g, err := Restore(Config{Timing: fast}, files, state)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	// The restored listener queues clients until the certificate comes again.
	got := make(chan error, 1)
	go func() {
		tc, err := dialTLS(l, pool, 0)
		if err == nil {
			err = echo(t, tc, "queued")
			tc.Close()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("handshake finished before the certificate came back: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := g.Apply([]RouteSpec{spec}); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

// A platform certificate is a chain (leaf, intermediate) under a root clients already trust:
// the whole chain is served and verifies against the root alone.
func TestTLSRouteServesChain(t *testing.T) {
	mk := func(tmpl, parent *x509.Certificate, pub, signer any) []byte {
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	interKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "root"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	rootDER := mk(root, root, &rootKey.PublicKey, rootKey)
	rootCert, _ := x509.ParseCertificate(rootDER)
	inter := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "intermediate"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	interDER := mk(inter, rootCert, &interKey.PublicKey, rootKey)
	interCert, _ := x509.ParseCertificate(interDER)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: "x.db.example.com"}, DNSNames: []string{"x.db.example.com"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER := mk(leaf, interCert, &leafKey.PublicKey, interKey)
	chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: interDER})...)
	kd, _ := x509.MarshalECPrivateKey(leafKey)
	key := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})

	m0 := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast})
	defer f.Close()
	l := freeAddr(t)
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{m0.addr()}, TLS: &TLSSpec{CertPEM: chain, KeyPEM: key}}}); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(rootCert)
	tc, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", l.String(), &tls.Config{RootCAs: pool, ServerName: "x.db.example.com"})
	if err != nil {
		t.Fatalf("chain does not verify against the root: %v", err)
	}
	defer tc.Close()
	if n := len(tc.ConnectionState().PeerCertificates); n != 2 {
		t.Fatalf("served %d certificates, want leaf and intermediate", n)
	}
	if err := echo(t, tc, "chain"); err != nil {
		t.Fatal(err)
	}
}
