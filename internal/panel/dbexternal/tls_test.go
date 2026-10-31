package dbexternal

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"
)

func TestIssueCertCoversHostsAndIsSelfTrusted(t *testing.T) {
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	hosts := []string{"db.example.com", "203.0.113.7", "2001:db8::1"}
	certPEM, keyPEM, err := IssueCert(hosts, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		t.Fatalf("key does not match certificate: %v", err)
	}
	b, _ := pem.Decode(certPEM)
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if c.Subject.CommonName != "berth-database" || !c.IsCA || !c.BasicConstraintsValid {
		t.Fatalf("subject %q IsCA %v", c.Subject.CommonName, c.IsCA)
	}
	if got := c.NotAfter.Sub(now); got != CertLifetime {
		t.Fatalf("lifetime %v, want %v", got, CertLifetime)
	}
	for _, h := range hosts {
		if err := c.VerifyHostname(h); err != nil {
			t.Errorf("host %s not covered: %v", h, err)
		}
	}
	pool := x509.NewCertPool()
	pool.AddCert(c)
	if _, err := c.Verify(x509.VerifyOptions{Roots: pool, DNSName: "db.example.com"}); err != nil {
		t.Fatalf("certificate does not verify against itself: %v", err)
	}
}

func TestIssueCertRejectsNoHosts(t *testing.T) {
	if _, _, err := IssueCert(nil, time.Now()); err == nil {
		t.Fatal("expected an error without hosts")
	}
}

func TestIssueCertKeysAreUnique(t *testing.T) {
	now := time.Now()
	c1, _, _ := IssueCert([]string{"a.example"}, now)
	c2, _, _ := IssueCert([]string{"a.example"}, now)
	if string(c1) == string(c2) {
		t.Fatal("two issues returned the same certificate")
	}
}

func TestNeedsReissue(t *testing.T) {
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	certPEM, _, err := IssueCert([]string{"db.example.com", "203.0.113.7"}, now)
	if err != nil {
		t.Fatal(err)
	}
	cert := string(certPEM)
	tests := []struct {
		name  string
		cert  string
		hosts []string
		at    time.Time
		want  bool
	}{
		{"fresh and covering", cert, []string{"db.example.com"}, now, false},
		{"ip covered", cert, []string{"203.0.113.7"}, now, false},
		{"no hosts to cover", cert, nil, now, false},
		{"host changed", cert, []string{"other.example.com"}, now, true},
		{"host added", cert, []string{"db.example.com", "198.51.100.1"}, now, true},
		{"expires within margin", cert, []string{"db.example.com"}, now.Add(CertLifetime - 10*24*time.Hour), true},
		{"expired", cert, []string{"db.example.com"}, now.Add(CertLifetime + time.Hour), true},
		{"not pem", "garbage", []string{"db.example.com"}, now, true},
		{"empty", "", []string{"db.example.com"}, now, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NeedsReissue(tt.cert, tt.hosts, tt.at); got != tt.want {
				t.Fatalf("NeedsReissue = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCertExpiry(t *testing.T) {
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	certPEM, _, err := IssueCert([]string{"db.example.com"}, now)
	if err != nil {
		t.Fatal(err)
	}
	exp, err := CertExpiry(string(certPEM))
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Equal(now.Add(CertLifetime)) {
		t.Fatalf("expiry %v, want %v", exp, now.Add(CertLifetime))
	}
	if _, err := CertExpiry("nope"); err == nil {
		t.Fatal("expected an error for a non-certificate")
	}
}
