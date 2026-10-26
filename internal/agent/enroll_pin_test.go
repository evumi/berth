package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/evumi/berth/internal/agentpb"
)

func selfSignedLeaf(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "evil"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return c, key
}

func TestVerifyPinned(t *testing.T) {
	ca := newTestCA(t)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafDER := ca.issue(t, &x509.Certificate{
		Subject: pkix.Name{CommonName: "panel"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, &key.PublicKey)
	leaf, _ := x509.ParseCertificate(leafDER)
	evil, _ := selfSignedLeaf(t)
	other := newTestCA(t)

	tests := []struct {
		name     string
		chain    []*x509.Certificate
		pin      string
		ok, leaf bool
	}{
		{"pinned CA issued the leaf", []*x509.Certificate{leaf, ca.cert}, fingerprint(ca.cert.Raw), true, false},
		{"pinned leaf", []*x509.Certificate{leaf, ca.cert}, fingerprint(leaf.Raw), true, true},
		{"pinned leaf alone", []*x509.Certificate{leaf}, fingerprint(leaf.Raw), true, true},
		{"self-signed leaf next to the real CA", []*x509.Certificate{evil, ca.cert}, fingerprint(ca.cert.Raw), false, false},
		{"leaf of another CA next to the real CA", []*x509.Certificate{leaf, other.cert, ca.cert}, fingerprint(other.cert.Raw), false, false},
		{"pinned non-CA in the chain", []*x509.Certificate{evil, leaf}, fingerprint(leaf.Raw), false, false},
		{"empty", nil, fingerprint(ca.cert.Raw), false, false},
	}
	for _, tt := range tests {
		gotLeaf, err := verifyPinned(tt.chain, tt.pin)
		if (err == nil) != tt.ok || gotLeaf != tt.leaf {
			t.Errorf("%s: leaf=%v err=%v, want ok=%v leaf=%v", tt.name, gotLeaf, err, tt.ok, tt.leaf)
		}
	}
}

type mitmPanel struct {
	agentpb.UnimplementedEnrollServiceServer
	got chan string
}

func (m *mitmPanel) Enroll(_ context.Context, req *agentpb.EnrollRequest) (*agentpb.EnrollResponse, error) {
	m.got <- req.GetJoinToken()
	return nil, status.Error(codes.Unavailable, "x")
}

// An attacker who knows only the panel CA's public certificate presents it after a self-signed
// leaf. The agent must not send it the join token.
func TestEnrollRejectsMITMWithPublicCA(t *testing.T) {
	realCA := newTestCA(t)
	evil, key := selfSignedLeaf(t)
	cfg := &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{evil.Raw, realCA.cert.Raw}, PrivateKey: key}}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &mitmPanel{got: make(chan string, 1)}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(cfg)))
	agentpb.RegisterEnrollServiceServer(srv, m)
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = Enroll(ctx, ln.Addr().String(), "secret-join-token", fingerprint(realCA.cert.Raw), t.TempDir(), "h")
	select {
	case tok := <-m.got:
		t.Fatalf("MITM received join token %q (enroll err: %v)", tok, err)
	default:
	}
	if err == nil {
		t.Fatal("enroll succeeded against a MITM")
	}
}

// Pinning the leaf still works, and the CA the panel returns must be the leaf's issuer.
func TestEnrollPinnedLeaf(t *testing.T) {
	ca := newTestCA(t)
	p := &fakePanel{t: t, ca: ca, lifetime: [2]time.Duration{-time.Minute, 30 * 24 * time.Hour}}
	srvCfg := ca.serverTLS(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewTLS(srvCfg)))
	agentpb.RegisterEnrollServiceServer(srv, p)
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()
	leafFP := fingerprint(srvCfg.Certificates[0].Certificate[0])
	if err := Enroll(context.Background(), ln.Addr().String(), "join-123", leafFP, t.TempDir(), "h1"); err != nil {
		t.Fatal(err)
	}
}
