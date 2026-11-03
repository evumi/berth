package agent

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// IdentityFile is the node identity written by Enroll, relative to the data dir.
const IdentityFile = "node.json"

// ErrNotEnrolled means node.json is missing: run enrollment first.
var ErrNotEnrolled = errors.New("node is not enrolled (no node.json)")

// Identity is the persisted node identity. The file is 0600 and holds the private key.
type Identity struct {
	NodeID  string `json:"node_id"`
	CertPEM string `json:"cert_pem"`
	KeyPEM  string `json:"key_pem"`
	CAPEM   string `json:"ca_pem"`
	Ingress bool   `json:"ingress"`
}

// LoadIdentity reads <dataDir>/node.json.
func LoadIdentity(dataDir string) (*Identity, error) {
	b, err := os.ReadFile(filepath.Join(dataDir, IdentityFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotEnrolled
	}
	if err != nil {
		return nil, fmt.Errorf("read identity: %w", err)
	}
	var id Identity
	if err := json.Unmarshal(b, &id); err != nil {
		return nil, fmt.Errorf("parse identity: %w", err)
	}
	if _, _, err := id.keyPair(); err != nil {
		return nil, err
	}
	return &id, nil
}

// Save writes the identity atomically with mode 0600.
func (id *Identity) Save(dataDir string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	b, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dataDir, ".node-*.json")
	if err != nil {
		return fmt.Errorf("write identity: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("write identity: %w", err)
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return fmt.Errorf("write identity: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("write identity: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write identity: %w", err)
	}
	if err := os.Rename(tmp, filepath.Join(dataDir, IdentityFile)); err != nil {
		return fmt.Errorf("write identity: %w", err)
	}
	return nil
}

func (id *Identity) keyPair() (tls.Certificate, *x509.Certificate, error) {
	pair, err := tls.X509KeyPair([]byte(id.CertPEM), []byte(id.KeyPEM))
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("identity key pair: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("identity cert: %w", err)
	}
	pair.Leaf = leaf
	return pair, leaf, nil
}

func (id *Identity) caPool() (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(id.CAPEM)) {
		return nil, errors.New("identity has no valid CA certificate")
	}
	return pool, nil
}

// needsRenew reports whether less than 1/3 of the certificate lifetime is left.
func needsRenew(cert *x509.Certificate, now time.Time) bool {
	life := cert.NotAfter.Sub(cert.NotBefore)
	return cert.NotAfter.Sub(now) < life/3
}

// identityHolder lets TLS pick up a renewed certificate on the next handshake.
type identityHolder struct {
	mu   sync.RWMutex
	id   *Identity
	cert tls.Certificate
	leaf *x509.Certificate
	pool *x509.CertPool
}

func newIdentityHolder(id *Identity) (*identityHolder, error) {
	h := &identityHolder{}
	return h, h.set(id)
}

func (h *identityHolder) set(id *Identity) error {
	cert, leaf, err := id.keyPair()
	if err != nil {
		return err
	}
	pool, err := id.caPool()
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.id, h.cert, h.leaf, h.pool = id, cert, leaf, pool
	h.mu.Unlock()
	return nil
}

func (h *identityHolder) get() (*Identity, *x509.Certificate) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.id, h.leaf
}

// clientTLS verifies the panel against the panel CA from node.json. Without strict the host
// name is not checked: the CA is private to this panel, and nodes often reach the panel by an
// address that the server certificate does not list. The control plane's mesh address is
// dialed strict (docs/CONTROL-PLANE-OVER-MESH.md): the certificate must cover it, so a
// different host behind that address, even one holding a panel-CA certificate, is refused.
func (h *identityHolder) clientTLS(serverName string, strict bool) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: serverName,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			h.mu.RLock()
			defer h.mu.RUnlock()
			c := h.cert
			return &c, nil
		},
		InsecureSkipVerify: true, // replaced by VerifyConnection below
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("panel sent no certificate")
			}
			h.mu.RLock()
			pool := h.pool
			h.mu.RUnlock()
			inter := x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				inter.AddCert(c)
			}
			_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{
				Roots:         pool,
				Intermediates: inter,
				KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			})
			if err != nil {
				return fmt.Errorf("panel certificate not signed by the panel CA: %w", err)
			}
			if strict {
				if err := cs.PeerCertificates[0].VerifyHostname(serverName); err != nil {
					return fmt.Errorf("panel certificate does not cover %s: %w", serverName, err)
				}
			}
			return nil
		},
	}
}

// newKeyAndCSR generates an ECDSA P-256 key and a CSR for it.
func newKeyAndCSR(commonName string) (keyPEM []byte, csrDER []byte, key *ecdsa.PrivateKey, err error) {
	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	csrDER, err = x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: commonName},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}, key)
	if err != nil {
		return nil, nil, nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), csrDER, key, nil
}

// checkIssued verifies that an issued certificate is for our key and chains to the CA.
func checkIssued(certDER []byte, key *ecdsa.PrivateKey, pool *x509.CertPool) (*x509.Certificate, error) {
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("issued certificate: %w", err)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("issued certificate does not match the generated key")
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, fmt.Errorf("issued certificate does not chain to the panel CA: %w", err)
	}
	return cert, nil
}

func certPEM(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// normalizeFingerprint accepts "AB:CD..", "abcd..", and an optional "sha256:" prefix.
func normalizeFingerprint(fp string) (string, error) {
	fp = strings.TrimSpace(strings.ToLower(fp))
	fp = strings.TrimPrefix(fp, "sha256:")
	fp = strings.ReplaceAll(fp, ":", "")
	b, err := hex.DecodeString(fp)
	if err != nil || len(b) != sha256.Size {
		return "", errors.New("CA fingerprint must be a hex SHA-256 digest")
	}
	return fp, nil
}

func fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}
