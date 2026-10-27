package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestStorageDomainCertificateViewScope(t *testing.T) {
	now := time.Now()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Storage test"},
		DNSNames: []string{"s3.example.com", "unrelated.example.net"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	public := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	certs := []core.Certificate{
		{ID: "platform", Domains: leaf.DNSNames, CertPEM: public, NotAfter: leaf.NotAfter, DNSManaged: true},
		{ID: "project", OrgID: "org", ProjectID: "project", Domains: leaf.DNSNames, CertPEM: public, NotAfter: leaf.NotAfter, DNSManaged: true},
		{ID: "other", OrgID: "other-org", ProjectID: "other-project", Domains: leaf.DNSNames, CertPEM: public, NotAfter: leaf.NotAfter.Add(time.Hour), DNSManaged: true},
	}
	for _, tc := range []struct {
		custom bool
		scope  string
	}{{false, "platform"}, {true, "project"}} {
		t.Run(tc.scope, func(t *testing.T) {
			d := core.Domain{OrgID: "org", Hostname: "s3.example.com", StorageEndpoint: true, StorageCustom: tc.custom}
			views := domainViews([]core.Domain{d}, certs, "project", now)
			if len(views) != 1 || views[0].Certificate == nil {
				t.Fatalf("missing endpoint certificate: %+v", views)
			}
			got := views[0].Certificate
			if got.Scope != tc.scope || got.ID != tc.scope {
				t.Fatalf("incorrect scope or certificate selected: %+v", got)
			}
			if len(got.Names) != 1 || got.Names[0] != d.Hostname {
				t.Fatalf("unrelated certificate names exposed: %+v", got)
			}
		})
	}
}
