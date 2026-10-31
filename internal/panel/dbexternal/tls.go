package dbexternal

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// KeyBox keeps private-key encryption inside the secrets package.
type KeyBox interface {
	SealCertKey(string, []byte) ([]byte, []byte, error)
	OpenCertKey(string, []byte, []byte) ([]byte, error)
}

// TLSSupported reports whether s can be exposed externally: only through a proxy with a
// TLS-only listener (Postgres, MySQL, Redis), never in plaintext.
func TLSSupported(s *core.Service) bool {
	return s.Source.Type == core.SourceDatabase && s.Platform == "" && databases.ExternalTLSPort(s.Source.DatabaseKind) != 0
}

// ErrTLSUnsupported explains why other kinds cannot be exposed.
const ErrTLSUnsupported = "external access is TLS-only and supports Postgres, MySQL and Redis databases; this database cannot be published"

func keyPurpose(org, service string) string { return "database-external:" + org + ":" + service }

// EnsureCertificate makes a's certificate cover every host (reissuing only when it does not,
// or when it is expiring) and seals the key as nonce+ciphertext; no private key is stored in
// plaintext. A certificate prepared before placement lists every host the database may land
// on, so placing it does not replace the certificate clients already pinned.
func EnsureCertificate(box KeyBox, org string, a *store.ExternalAccess, hosts []string, now time.Time) error {
	hosts = slices.DeleteFunc(slices.Clone(hosts), func(h string) bool { return h == "" })
	if len(hosts) == 0 {
		return errors.New("database TLS needs a public hostname or IP address")
	}
	if !NeedsReissue(a.TLSCertPEM, hosts, now) && len(a.TLSKeySealed) > 12 {
		return nil
	}
	cert, key, err := IssueCert(hosts, now)
	if err != nil {
		return err
	}
	defer clear(key)
	ct, nonce, err := box.SealCertKey(keyPurpose(org, a.ServiceID), key)
	if err != nil {
		return err
	}
	if len(nonce) != 12 {
		return errors.New("invalid certificate key nonce")
	}
	a.TLSCertPEM, a.TLSHosts = string(cert), hosts
	a.TLSKeySealed = append(append([]byte(nil), nonce...), ct...)
	return nil
}

func OpenKey(box KeyBox, org string, a *store.ExternalAccess) ([]byte, error) {
	if len(a.TLSKeySealed) <= 12 {
		return nil, errors.New("database TLS private key is missing")
	}
	return box.OpenCertKey(keyPurpose(org, a.ServiceID), a.TLSKeySealed[12:], a.TLSKeySealed[:12])
}

// SealKey seals keyPEM into a.TLSKeySealed (the format OpenKey reads back), under the same AAD
// EnsureCertificate uses. The platform-issuer path (deploy.Orchestrator) uses it to record the
// shared *.db.<BaseDomain> certificate's key on a's row without going through
// EnsureCertificate's self-signed issuance; a.TLSCertPEM is set by the caller.
func SealKey(box KeyBox, org string, a *store.ExternalAccess, keyPEM []byte) error {
	ct, nonce, err := box.SealCertKey(keyPurpose(org, a.ServiceID), keyPEM)
	if err != nil {
		return err
	}
	if len(nonce) != 12 {
		return errors.New("invalid certificate key nonce")
	}
	a.TLSKeySealed = append(append([]byte(nil), nonce...), ct...)
	return nil
}

// TLSURL selects verified client TLS. Clients must supply the downloaded CA file;
// MySQL URL parameters are for go-sql-driver/mysql's registered TLS config named berth.
func TLSURL(kind, raw string) string {
	switch kind {
	case "postgres":
		return strings.Replace(raw, "sslmode=disable", "sslmode=verify-full&sslrootcert=ca.pem", 1)
	case "mysql":
		return raw + "?tls=berth"
	case "redis":
		return strings.Replace(raw, "redis://", "rediss://", 1)
	}
	return raw
}

// CertLifetime is how long an issued database certificate is valid.
const CertLifetime = 825 * 24 * time.Hour

// reissueMargin renews a certificate this long before it expires.
const reissueMargin = 30 * 24 * time.Hour

// IssueCert returns a self-signed certificate for a database's external TLS and its private key,
// both PEM. The certificate is its own trust anchor (clients pin it as the CA, see
// /api/.../external-access/ca.pem), covers hosts as DNS names or IP addresses, and is valid from one
// minute before now for CertLifetime.
func IssueCert(hosts []string, now time.Time) (certPEM, keyPEM []byte, err error) {
	if len(hosts) == 0 {
		return nil, nil, errors.New("a certificate needs at least one host")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "berth-database"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(CertLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
		// Clients install this as a CA and the key lives on a tenant node: whatever it could sign
		// must stay limited to the database's own host.
		PermittedDNSDomainsCritical: true,
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
			bits := 128
			if ip.To4() != nil {
				ip, bits = ip.To4(), 32
			}
			tmpl.PermittedIPRanges = append(tmpl.PermittedIPRanges, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
			tmpl.PermittedDNSDomains = append(tmpl.PermittedDNSDomains, h)
		}
	}
	// A name type without a permitted entry would otherwise be unconstrained.
	if len(tmpl.PermittedDNSDomains) == 0 {
		tmpl.ExcludedDNSDomains = []string{""}
	}
	if len(tmpl.PermittedIPRanges) == 0 {
		tmpl.ExcludedIPRanges = []*net.IPNet{{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)}, {IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

// CertExpiry returns the NotAfter of the PEM certificate.
func CertExpiry(certPEM string) (time.Time, error) {
	c, err := parseCert(certPEM)
	if err != nil {
		return time.Time{}, err
	}
	return c.NotAfter, nil
}

// NeedsReissue reports whether the stored certificate must be replaced: it does not parse, it
// expires within reissueMargin, or it does not cover every host.
func NeedsReissue(certPEM string, hosts []string, now time.Time) bool {
	c, err := parseCert(certPEM)
	if err != nil {
		return true
	}
	if now.Add(reissueMargin).After(c.NotAfter) {
		return true
	}
	for _, h := range hosts {
		if c.VerifyHostname(h) != nil {
			return true
		}
	}
	return false
}

func parseCert(certPEM string) (*x509.Certificate, error) {
	b, _ := pem.Decode([]byte(certPEM))
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("not a PEM certificate")
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}
	return c, nil
}
