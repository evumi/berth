package dbexternal

import (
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
)

// A leaked database key must not mint certificates that the downloaded ca.pem would trust for
// any other host.
func TestIssuedCertCannotSignOtherHosts(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		host    string
		ok      []string
		refused []string
	}{
		{"203.0.113.7", []string{"203.0.113.7"}, []string{"203.0.113.8", "bank.example.com", "2001:db8::1"}},
		{"db.example.com", []string{"db.example.com"}, []string{"bank.example.com", "203.0.113.7"}},
	} {
		certPEM, keyPEM, err := IssueCert([]string{tc.host}, now)
		if err != nil {
			t.Fatal(err)
		}
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		root, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		pool := x509.NewCertPool()
		pool.AddCert(root)
		if _, err := root.Verify(x509.VerifyOptions{Roots: pool, DNSName: tc.host, CurrentTime: now}); err != nil {
			t.Fatalf("%s: the certificate itself must still verify: %v", tc.host, err)
		}
		sign := func(name string) *x509.Certificate {
			k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name},
				NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
			if ip := net.ParseIP(name); ip != nil {
				tmpl.IPAddresses = []net.IP{ip}
			} else {
				tmpl.DNSNames = []string{name}
			}
			der, err := x509.CreateCertificate(rand.Reader, tmpl, root, &k.PublicKey, pair.PrivateKey)
			if err != nil {
				t.Fatal(err)
			}
			c, _ := x509.ParseCertificate(der)
			return c
		}
		for _, name := range tc.ok {
			if _, err := sign(name).Verify(x509.VerifyOptions{Roots: pool, DNSName: name, CurrentTime: now}); err != nil {
				t.Fatalf("%s: child for own host refused: %v", tc.host, err)
			}
		}
		for _, name := range tc.refused {
			if _, err := sign(name).Verify(x509.VerifyOptions{Roots: pool, DNSName: name, CurrentTime: now}); err == nil {
				t.Fatalf("%s: child for %s verified against ca.pem", tc.host, name)
			}
		}
	}
}
