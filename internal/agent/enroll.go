package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/evumi/berth/internal/agentpb"
)

// ErrAlreadyEnrolled is returned by Enroll when node.json exists; delete it to re-enroll.
var ErrAlreadyEnrolled = errors.New("node is already enrolled")

// Enroll exchanges a one-time join token for a client certificate and writes node.json.
//
// caFingerprintSHA256 pins either the panel's leaf certificate or its CA. A pinned CA must have
// issued the leaf the handshake proved (see verifyPinned). No client certificate is sent. The
// CA certificate returned by the panel must be the pinned CA, or, when the leaf was pinned,
// the CA that issued it, so a compromised leaf cannot introduce a different CA.
func Enroll(ctx context.Context, panelEnrollAddr, joinToken, caFingerprintSHA256, dataDir, hostname string, opts ...grpc.DialOption) error {
	if joinToken == "" {
		return errors.New("join token is required")
	}
	want, err := normalizeFingerprint(caFingerprintSHA256)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(dataDir, IdentityFile)); err == nil {
		return ErrAlreadyEnrolled
	}
	if hostname == "" {
		hostname, _ = os.Hostname()
	}

	// The leaf the handshake proved, when the pin named the leaf itself.
	var pinnedLeaf atomic.Pointer[x509.Certificate]
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         hostOnly(panelEnrollAddr),
		InsecureSkipVerify: true, // replaced by verifyPinned
		VerifyConnection: func(cs tls.ConnectionState) error {
			leafPinned, err := verifyPinned(cs.PeerCertificates, want)
			if err != nil {
				return err
			}
			if leafPinned {
				pinnedLeaf.Store(cs.PeerCertificates[0])
			}
			return nil
		},
	}
	dial := append([]grpc.DialOption{grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg))}, opts...)
	conn, err := grpc.NewClient(panelEnrollAddr, dial...)
	if err != nil {
		return fmt.Errorf("dial panel: %w", err)
	}
	defer conn.Close()

	keyPEM, csr, key, err := newKeyAndCSR(hostname)
	if err != nil {
		return fmt.Errorf("generate key: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := agentpb.NewEnrollServiceClient(conn).Enroll(ctx, &agentpb.EnrollRequest{
		JoinToken: joinToken, CsrDer: csr, Hostname: hostname,
	})
	if err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	if resp.GetNodeId() == "" || len(resp.GetCertDer()) == 0 || len(resp.GetCaDer()) == 0 {
		return errors.New("enroll: incomplete response from panel")
	}
	ca, err := x509.ParseCertificate(resp.GetCaDer())
	if err != nil {
		return fmt.Errorf("enroll: CA certificate: %w", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	if leaf := pinnedLeaf.Load(); leaf != nil {
		// The pinned leaf must chain to the CA the panel hands out, or the agent would trust a
		// CA the operator never pinned.
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
			return errors.New("enroll: returned CA did not issue the pinned panel certificate")
		}
	} else if fingerprint(ca.Raw) != want {
		return errors.New("enroll: returned CA does not match the pinned fingerprint")
	}
	if _, err := checkIssued(resp.GetCertDer(), key, pool); err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	id := &Identity{
		NodeID:  resp.GetNodeId(),
		CertPEM: certPEM(resp.GetCertDer()),
		KeyPEM:  string(keyPEM),
		CAPEM:   certPEM(resp.GetCaDer()),
		Ingress: resp.GetIngress(),
	}
	return id.Save(dataDir)
}

// verifyPinned accepts the presented chain only if the pinned certificate is the leaf, or is a
// CA that the leaf verifiably chains to. Merely presenting the (public) pinned CA next to an
// unrelated leaf is not enough. It reports whether the pin named the leaf.
func verifyPinned(chain []*x509.Certificate, want string) (bool, error) {
	errPin := errors.New("panel certificate does not match the pinned fingerprint")
	if len(chain) == 0 {
		return false, errPin
	}
	if fingerprint(chain[0].Raw) == want {
		return true, nil
	}
	var root *x509.Certificate
	inter := x509.NewCertPool()
	for _, c := range chain[1:] {
		if root == nil && fingerprint(c.Raw) == want {
			root = c
			continue
		}
		inter.AddCert(c)
	}
	if root == nil || !root.IsCA {
		return false, errPin
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	if _, err := chain[0].Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: inter,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return false, errors.New("panel certificate is not issued by the pinned CA")
	}
	return false, nil
}

func hostOnly(addr string) string {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return h
}

// renew rotates the client certificate over the mTLS connection when it is due.
func renew(ctx context.Context, conn grpc.ClientConnInterface, h *identityHolder, dataDir string, now time.Time) (bool, error) {
	id, leaf := h.get()
	if !needsRenew(leaf, now) {
		return false, nil
	}
	keyPEM, csr, key, err := newKeyAndCSR(leaf.Subject.CommonName)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := agentpb.NewAgentServiceClient(conn).Renew(ctx, &agentpb.RenewRequest{CsrDer: csr})
	if err != nil {
		return false, fmt.Errorf("renew: %w", err)
	}
	pool, err := id.caPool()
	if err != nil {
		return false, err
	}
	if _, err := checkIssued(resp.GetCertDer(), key, pool); err != nil {
		return false, fmt.Errorf("renew: %w", err)
	}
	next := *id
	next.CertPEM = certPEM(resp.GetCertDer())
	next.KeyPEM = string(keyPEM)
	if err := next.Save(dataDir); err != nil {
		return false, err
	}
	return true, h.set(&next)
}
