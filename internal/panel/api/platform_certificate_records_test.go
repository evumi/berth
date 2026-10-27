package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/paneldomain"
	"github.com/evumi/berth/internal/panel/store"
)

func recordTestCertificate(t *testing.T, id string, names []string, now time.Time) core.Certificate {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	must(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Certificate inventory CA"},
		DNSNames: names, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(90 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, key)
	must(t, err)
	return core.Certificate{ID: id, Domains: names, CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyCipher: []byte("private-key-cipher-fixture"), KeyNonce: []byte("private-key-nonce-fixture"),
		NotAfter: leaf.NotAfter, RenewAfter: now.Add(60 * 24 * time.Hour), UpdatedAt: now}
}

func TestPlatformCertificateRecordsAdminOnly(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	path := "/platform/https/records"
	h.client().must(401, "GET", path, nil, nil)
	h.login("member@example.com", "member "+"pass"+"word").must(403, "GET", path, nil, nil)
	h.createUser("certificate-owner@example.net", "other fixture login")
	other := h.login("certificate-owner@example.net", "other fixture login")
	other.must(201, "POST", "/orgs", map[string]string{"name": "Other owner"}, nil)
	other.must(403, "GET", path, nil, nil)
	w.owner.must(200, "GET", path, nil, nil)
}

func TestPlatformCertificateRecordsPendingPanelDomain(t *testing.T) {
	_, w, _, pd := panelDomainHarness(t)
	w.owner.must(200, "PUT", "/platform/panel-domain", map[string]string{"domain": "berth.example.com"}, nil)
	pd.ReportCert("berth.example.com", certs.HostStatus{Status: "failed", Error: "ACME rate limited", RetryAt: time.Now().Add(time.Hour)})
	var response list[certificateRecord]
	w.owner.must(200, "GET", "/platform/https/records", nil, &response)
	for _, record := range response.Items {
		if record.ID == "panel:berth.example.com" {
			if record.Status != "failed" || record.Error != "ACME rate limited" || record.RetryAt == nil || record.Scope != "platform" || !slices.Contains(record.Usages, "platform") {
				t.Fatalf("panel domain report missing: %+v", record)
			}
			return
		}
	}
	t.Fatal("configured panel domain omitted before certificate issuance")
}

func TestPlatformCertificateRecordsAggregatePublicMetadata(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	ctx, now := context.Background(), time.Now().UTC().Truncate(time.Second)
	h.s.d.PanelHost, h.s.d.BaseDomain = "panel.example.net", "preview.example.net"
	platform := recordTestCertificate(t, "platform-wildcard", []string{"*.acme.preview.example.net"}, now)
	platform.DNSManaged = true
	project := recordTestCertificate(t, "project-order", []string{"*.customer.example.org"}, now)
	project.OrgID, project.ProjectID, project.DNSManaged = w.orgA, w.project, true
	panel := recordTestCertificate(t, "panel-leaf", []string{"panel.example.net"}, now)
	legacy := recordTestCertificate(t, "legacy-http01", []string{"shop.example.com"}, now)
	for _, cert := range []core.Certificate{platform, project, panel, legacy} {
		must(t, h.db.System().UpsertCertificate(ctx, &cert))
	}
	storage := &core.Service{ProjectID: w.project, Name: "Managed storage", Slug: "managed-storage", Platform: core.PlatformStorage,
		Source: core.Source{Type: core.SourceImage, Image: "example.test/vaults3:fixture"}, Port: 9000, Replicas: 1, Stateful: true}
	must(t, h.db.Org(w.orgA).CreateService(ctx, storage))
	w.owner.must(404, "GET", "/orgs/"+w.orgA+"/services/"+storage.ID, nil, nil)
	for _, d := range []core.Domain{
		{Hostname: "web.acme.preview.example.net", Generated: true, CertStatus: "issued"},
		{Hostname: "api.acme.preview.example.net", Generated: true, CertStatus: "issued"},
		{Hostname: "s3.customer.example.org", StorageEndpoint: true, StorageCustom: true, CertStatus: "issued"},
		{Hostname: "failed.customer.net", CertStatus: "failed", CertError: "DNS does not point to ingress"},
	} {
		d.ServiceID, d.EnvironmentID = w.svc, w.prod
		if d.StorageEndpoint {
			d.ServiceID = storage.ID
		}
		if d.Generated {
			d.EnvironmentID = w.preview
			if strings.HasPrefix(d.Hostname, "api.") {
				d.ServiceID = w.svc2
			}
		}
		must(t, h.db.Org(w.orgA).CreateDomain(ctx, &d))
	}
	pc, err := h.db.System().PlatformHTTPS(ctx)
	must(t, err)
	pc.Providers = []store.DNSProvider{{ID: "platform-provider", Name: "Platform DNS", Cipher: []byte("platform-provider-cipher"), Nonce: []byte("platform-provider-nonce")}}
	pc.Requests = []store.CertificateRequest{{ID: platform.ID, ProviderID: "platform-provider", Name: platform.Domains[0], Status: "issued", UpdatedAt: now}}
	must(t, h.db.System().PutPlatformHTTPS(ctx, pc))
	proj, err := h.db.Org(w.orgA).ProjectHTTPS(ctx, w.project)
	must(t, err)
	proj.Providers = []store.DNSProvider{{ID: "project-provider", Name: "Project DNS", Cipher: []byte("project-provider-cipher"), Nonce: []byte("project-provider-nonce")}}
	proj.Requests = []store.CertificateRequest{
		{ID: project.ID, ProviderID: "project-provider", Name: project.Domains[0], Status: "failed", Error: "DNS challenge failed", Attempts: 2, RetryAt: now.Add(time.Hour), UpdatedAt: now.Add(time.Minute)},
		{ID: "pending-order", ProviderID: "project-provider", Name: "*.waiting.example.org", Status: "issuing", Attempts: 1, UpdatedAt: now},
	}
	must(t, h.db.Org(w.orgA).PutProjectHTTPS(ctx, proj))

	// The administrator's inventory includes a different org, while its provider
	// management stays in the original tenant route and retains its owner check.
	h.createUser("inventory-other@example.net", "other fixture login")
	other := h.login("inventory-other@example.net", "other fixture login")
	var otherOrg core.Org
	other.must(201, "POST", "/orgs", map[string]string{"name": "Inventory other"}, &otherOrg)
	var otherProject struct {
		Project core.Project `json:"project"`
	}
	other.must(201, "POST", "/orgs/"+otherOrg.ID+"/projects", map[string]string{"name": "Other project"}, &otherProject)
	otherCfg, err := h.db.Org(otherOrg.ID).ProjectHTTPS(ctx, otherProject.Project.ID)
	must(t, err)
	otherCfg.Requests = []store.CertificateRequest{{ID: "other-pending", Name: "*.other.example.org", Status: "pending", UpdatedAt: now}}
	must(t, h.db.Org(otherOrg.ID).PutProjectHTTPS(ctx, otherCfg))

	var response list[certificateRecord]
	reply := w.owner.must(200, "GET", "/platform/https/records", nil, &response)
	if response.Next != "" || reply.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("inventory response metadata: next=%q headers=%v", response.Next, reply.header)
	}
	byID := map[string]certificateRecord{}
	for _, item := range response.Items {
		if _, exists := byID[item.ID]; exists {
			t.Fatalf("duplicate certificate/request: %s", item.ID)
		}
		byID[item.ID] = item
	}
	if got := byID[platform.ID]; got.Scope != "platform" || got.ProviderName != "Platform DNS" || len(got.Domains) != 2 || !slices.Contains(got.Usages, "preview") {
		t.Fatalf("wildcard was duplicated or lost preview associations: %+v", got)
	}
	if got := byID[project.ID]; got.Scope != "project" || got.ProjectName != "Shop" || got.ProjectID != w.project || got.Status != "failed" || got.Attempts != 2 || got.RetryAt == nil || got.NotAfter == nil || got.NotBefore == nil || got.Issuer == "" || got.ProviderName != "Project DNS" || !slices.Contains(got.Usages, "storage") {
		t.Fatalf("renewal failure lost existing certificate metadata: %+v", got)
	}
	storageRecords := 0
	for _, record := range response.Items {
		if slices.Contains(record.Domains, "s3.customer.example.org") {
			storageRecords++
			if record.ID != project.ID || record.Scope != "project" || record.OrgID != w.orgA || record.ProjectID != w.project || !slices.Contains(record.Usages, "storage") {
				t.Fatalf("managed source lost project certificate attribution: %+v", record)
			}
		}
	}
	if storageRecords != 1 {
		t.Fatalf("managed S3 endpoint has %d records, want one project certificate without a pending duplicate", storageRecords)
	}
	if got := byID[panel.ID]; got.Scope != "platform" || !slices.Contains(got.Usages, "platform") || len(got.Domains) != 1 {
		t.Fatalf("panel certificate missing: %+v", got)
	}
	if got := byID[legacy.ID]; got.Scope != "project" || got.ProjectID != w.project || got.OrgID != w.orgA || got.OrgName != "Acme Inc" || got.ProjectName != "Shop" || !slices.Contains(got.Usages, "service") {
		t.Fatalf("HTTP-01 certificate not attributed to its project: %+v", got)
	}
	if got := byID["pending-order"]; got.Status != "issuing" || got.NotAfter != nil {
		t.Fatalf("pending order missing or invented validity: %+v", got)
	}
	if got := byID["other-pending"]; got.Status != "pending" || got.OrgID != otherOrg.ID || got.OrgName != "Inventory other" || got.ProjectName != "Other project" {
		t.Fatalf("other org request missing: %+v", got)
	}
	foundFailed := false
	for _, item := range response.Items {
		if slices.Contains(item.Names, "failed.customer.net") {
			foundFailed = item.Status == "failed" && item.Error == "DNS does not point to ingress" && item.Scope == "project"
		}
	}
	if !foundFailed {
		t.Fatal("uncovered domain failure missing")
	}
	for _, secret := range []string{string(platform.CertPEM), "private-key-cipher-fixture", "private-key-nonce-fixture", "platform-provider-cipher", "platform-provider-nonce", "project-provider-cipher", "project-provider-nonce"} {
		encoded, _ := json.Marshal(secret)
		if strings.Contains(string(reply.body), string(encoded)) || strings.Contains(string(reply.body), base64.StdEncoding.EncodeToString([]byte(secret))) {
			t.Fatal("certificate inventory exposed private storage material")
		}
	}
	for _, key := range []string{"cert_pem", "key_cipher", "key_nonce", "cipher", "nonce", "providers"} {
		if strings.Contains(string(reply.body), `"`+key+`":`) {
			t.Fatalf("private storage field serialized: %s", key)
		}
	}
	// The inventory is read-only and does not adopt legacy certificates into a project.
	stored, err := h.db.System().Certificates(ctx)
	must(t, err)
	for _, c := range stored {
		if c.ID == legacy.ID && (c.OrgID != "" || c.ProjectID != "") {
			t.Fatal("display attribution changed persisted certificate scope")
		}
	}
}

func TestPlatformCertificateRecordsValidityAndPendingPanel(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	expired := recordTestCertificate(t, "expired", []string{"expired.example.org"}, now.Add(-100*24*time.Hour))
	broken := core.Certificate{ID: "broken", Domains: []string{"broken.example.org"}, CertPEM: []byte("invalid fixture")}
	requests := &store.HTTPSConfig{Requests: []store.CertificateRequest{{ID: expired.ID, Name: expired.Domains[0], Status: "issued"}}}
	records := collectCertificateRecords([]core.Certificate{expired, broken}, []*store.HTTPSConfig{requests}, nil,
		map[string]paneldomain.CertView{"next.example.org": {Status: "failed", Error: "ACME rate limited", RetryAt: now.Add(time.Hour)}}, nil, "", now)
	if len(records) != 3 {
		t.Fatalf("missing certificate or pending panel record: %+v", records)
	}
	for _, record := range records {
		if record.Status != "failed" || record.Error == "" {
			t.Fatalf("failure incorrectly appears issued: %+v", record)
		}
		if record.ID == "panel:next.example.org" && (record.RetryAt == nil || !slices.Contains(record.Usages, "platform")) {
			t.Fatalf("pending panel failure incomplete: %+v", record)
		}
	}
}

func TestPlatformCertificateRecordsPreserveLegacyDomainStatus(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	cert := recordTestCertificate(t, "http01", []string{"legacy.example.org"}, now)
	for _, state := range []string{"pending", "deploying", "failed"} {
		t.Run(state, func(t *testing.T) {
			domain := certificateDomain{Domain: core.Domain{ID: "domain", OrgID: "org", Hostname: "legacy.example.org", CertStatus: state}, ProjectID: "project"}
			if state == "failed" {
				domain.CertError = "Ingress did not acknowledge the certificate"
			}
			got := collectCertificateRecords([]core.Certificate{cert}, nil, []certificateDomain{domain}, nil, nil, "", now)
			if len(got) != 1 || got[0].Status != state || got[0].Error != domain.CertError || got[0].Scope != "project" {
				t.Fatalf("legacy lifecycle lost: %+v", got)
			}
		})
	}
}
