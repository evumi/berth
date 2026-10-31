package core

import (
	"testing"
	"time"
)

func TestCertificateSelectionScopeAndDepth(t *testing.T) {
	now := time.Now()
	cs := []Certificate{
		{ID: "legacy", Domains: []string{"web.evumi.example.com"}, CertPEM: []byte("old"), NotAfter: now.Add(time.Hour)},
		{ID: "managed", OrgID: "a", ProjectID: "p", Domains: []string{"*.evumi.example.com"}, CertPEM: []byte("new"), NotAfter: now.Add(time.Hour)},
		{ID: "other", OrgID: "b", ProjectID: "q", Domains: []string{"web.evumi.example.com"}, CertPEM: []byte("other"), NotAfter: now.Add(2 * time.Hour)},
	}
	for _, tc := range []struct{ org, project, host, id string }{{"a", "p", "web.evumi.example.com", "managed"}, {"a", "p2", "web.evumi.example.com", "legacy"}, {"b", "q", "web.evumi.example.com", "other"}, {"a", "p", "evumi.example.com", ""}, {"a", "p", "deep.web.evumi.example.com", ""}} {
		c := SelectCertificate(cs, tc.org, tc.project, tc.host, now)
		got := ""
		if c != nil {
			got = c.ID
		}
		if got != tc.id {
			t.Errorf("%+v: %s", tc, got)
		}
	}
	cs[1].NotAfter = now.Add(-time.Second)
	if c := SelectCertificate(cs, "a", "p", "web.evumi.example.com", now); c == nil || c.ID != "legacy" {
		t.Fatal("lost valid fallback")
	}
}

func TestStorageEndpointUsesPlatformCertificateScope(t *testing.T) {
	now := time.Now()
	domain := Domain{Hostname: "s3-shop-production.acme.example.com", OrgID: "org", StorageEndpoint: true}
	certs := []Certificate{
		{ID: "platform", Domains: []string{"*.acme.example.com"}, CertPEM: []byte("public"), NotAfter: now.Add(time.Hour), DNSManaged: true},
		{ID: "project", OrgID: "org", ProjectID: "project", Domains: []string{domain.Hostname}, CertPEM: []byte("tenant"), NotAfter: now.Add(time.Hour), DNSManaged: true},
	}
	if got := SelectDomainCertificate(certs, domain, "project", now); got == nil || got.ID != "platform" {
		t.Fatalf("S3 hostname selected a tenant certificate: %+v", got)
	}
	domain.StorageCustom = true
	if got := SelectDomainCertificate(certs, domain, "project", now); got == nil || got.ID != "project" {
		t.Fatalf("custom S3 hostname did not select its project certificate: %+v", got)
	}
	if got := SelectDomainCertificate(certs[1:], domain, "other-project", now); got != nil {
		t.Fatalf("custom S3 hostname selected another project's certificate: %+v", got)
	}
	domain.OrgID = "other-org"
	if got := SelectDomainCertificate(certs[1:], domain, "project", now); got != nil {
		t.Fatalf("custom S3 hostname selected another organization's certificate: %+v", got)
	}
	domain.OrgID, domain.Generated = "org", true
	if got := SelectDomainCertificate(certs, domain, "project", now); got == nil || got.ID != "platform" {
		t.Fatalf("generated hostname escaped platform scope: %+v", got)
	}
}

// The platform's database certificate covers <org>-<label>.db.<base>; even for a host it
// covers, it is never selected as a routing certificate.
func TestSelectCertificateSkipsPurposeCertificates(t *testing.T) {
	now := time.Now()
	db := Certificate{ID: "crtproj_db", Domains: []string{"*.db.example.com"}, CertPEM: []byte("x"), NotAfter: now.Add(time.Hour), Purpose: "db-external"}
	if c := SelectCertificate([]Certificate{db}, "", "", "acme-redis.db.example.com", now); c != nil {
		t.Fatalf("selected %s", c.ID)
	}
	db.Purpose = ""
	if c := SelectCertificate([]Certificate{db}, "", "", "acme-redis.db.example.com", now); c == nil {
		t.Fatal("fixture: routing certificate not selected")
	}
}
