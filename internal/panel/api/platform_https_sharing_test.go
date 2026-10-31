package api

// Tests for the platform-only additions to HTTPS management (docs/DNS-PROVIDERS-AND-DB-TLS.md
// §3.2, §4.2, §5): sharing a provider into orgs, and the automatic *.db.<base domain>
// certificate switch. TestPlatformHTTPSAccessAndScope (platform_https_test.go) already covers
// platform-vs-org access and scope; these focus on what it does not.

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/store"
)

// TestPlatformProviderSharing checks shared_org_ids validation (every id must be a real org)
// and that a valid list is applied and reported back on GET.
func TestPlatformProviderSharing(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, err := certs.New(certs.Config{DataDir: t.TempDir()}, h.db, h.box, h.routes)
	must(t, err)
	h.s.d.Certs = m

	var orgB core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)

	r := w.owner.do("PUT", "/platform/https/providers", map[string]any{
		"name": "CF", "token": "fixture-shared-token", "shared_org_ids": []string{"org_does_not_exist"},
	})
	if r.status != 422 || r.errCode() != codeInvalid {
		t.Fatalf("invalid shared_org_ids: %d %s", r.status, r.body)
	}
	var created struct {
		Providers []providerFields
	}
	// The rejected write must not have created the provider either.
	w.owner.must(200, "GET", "/platform/https", nil, &created)
	if len(created.Providers) != 0 {
		t.Fatalf("provider created despite invalid shared_org_ids: %+v", created.Providers)
	}

	var v providersResp
	w.owner.must(200, "PUT", "/platform/https/providers", map[string]any{
		"name": "CF", "token": "fixture-shared-token", "shared_org_ids": []string{w.orgA, orgB.ID},
	}, &v)
	if len(v.Providers) != 1 {
		t.Fatalf("provider not created: %+v", v)
	}
	if got := v.Providers[0].SharedOrgIDs; len(got) != 2 {
		t.Fatalf("shared_org_ids not echoed: %+v", v.Providers[0])
	}
	id := v.Providers[0].ID

	// Both orgs now see it; a third does not.
	var orgC core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Charlie"}, &orgC)
	for _, org := range []string{w.orgA, orgB.ID} {
		var ov httpsView
		w.owner.must(200, "GET", "/orgs/"+org+"/https", nil, &ov)
		if len(ov.Providers) != 1 || ov.Providers[0].ID != id {
			t.Fatalf("org %s does not see the shared provider: %+v", org, ov.Providers)
		}
	}
	var cv httpsView
	w.owner.must(200, "GET", "/orgs/"+orgC.ID+"/https", nil, &cv)
	if len(cv.Providers) != 0 {
		t.Fatalf("org not in shared_org_ids sees the provider: %+v", cv.Providers)
	}

	// Omitting shared_org_ids on a later edit keeps the saved shares.
	w.owner.must(200, "PUT", "/platform/https/providers", map[string]string{"id": id, "name": "CF renamed"}, &v)
	if len(v.Providers[0].SharedOrgIDs) != 2 {
		t.Fatalf("omitted shared_org_ids cleared the shares: %+v", v.Providers[0])
	}

	// Replacing with an empty list revokes every share.
	w.owner.must(200, "PUT", "/platform/https/providers", map[string]any{"id": id, "name": "CF renamed", "shared_org_ids": []string{}}, &v)
	if len(v.Providers[0].SharedOrgIDs) != 0 {
		t.Fatalf("empty shared_org_ids did not revoke shares: %+v", v.Providers[0])
	}
	var ov httpsView
	w.owner.must(200, "GET", "/orgs/"+w.orgA+"/https", nil, &ov)
	if len(ov.Providers) != 0 {
		t.Fatalf("revoked org still sees the provider: %+v", ov.Providers)
	}
}

type providersResp struct {
	Providers []providerFields `json:"providers"`
}

// TestDBCertificateSwitch checks the enable/disable API and the derived "status" on GET
// /platform/https/ (docs §4.2): off while disabled, pending/failed while on but not yet
// issued, issued once certs.Manager.DBCertificate() has a certificate. The real certs.Manager
// cannot cheaply reach "issued" in a unit test (it would need a completed ACME order), so a
// fake stands in for that one case; SetDBCertificate itself uses the real manager.
func TestDBCertificateSwitch(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	h.s.d.BaseDomain = "db.test"
	fake := &fakeHTTPSManager{store: h.db}
	h.s.d.Certs = fake

	var v httpsView2
	w.owner.must(200, "GET", "/platform/https", nil, &v)
	if v.DBCertificate.Enabled || v.DBCertificate.Status != "off" {
		t.Fatalf("default db_certificate state: %+v", v.DBCertificate)
	}

	member := h.login("member@example.com", "member password")
	member.must(403, "PUT", "/platform/https/db-certificate", map[string]bool{"enabled": true}, nil)

	w.owner.must(422, "PUT", "/platform/https/db-certificate", map[string]any{}, nil)
	// PUT's own response is the bare {enabled, status} object, not the GET view's nested one.
	var dc dbCertFields
	w.owner.must(200, "PUT", "/platform/https/db-certificate", map[string]bool{"enabled": true}, &dc)
	// Enabled without a default DNS provider nothing can ever issue it: say so instead of pending.
	if !dc.Enabled || dc.Status != "off" || dc.Reason != "no_default_provider" {
		t.Fatalf("enabled without provider: %+v", dc)
	}
	ctx := context.Background()
	cfg, err := h.db.System().PlatformHTTPS(ctx)
	must(t, err)
	cfg.DefaultProviderID = "dns_default"
	must(t, h.db.System().PutPlatformHTTPS(ctx, cfg))
	w.owner.must(200, "GET", "/platform/https", nil, &v)
	if !v.DBCertificate.Enabled || v.DBCertificate.Status != "pending" || v.DBCertificate.Reason != "issuing" {
		t.Fatalf("enabled but unissued: %+v", v.DBCertificate)
	}
	cfg, err = h.db.System().PlatformHTTPS(ctx)
	must(t, err)
	cfg.Requests = append(cfg.Requests, store.CertificateRequest{ID: "crtproj_db", ProviderID: "dns_default", Name: "*.db.db.test", Status: "failed", Error: "DNS-01 issuance failed."})
	must(t, h.db.System().PutPlatformHTTPS(ctx, cfg))
	w.owner.must(200, "GET", "/platform/https", nil, &v)
	if v.DBCertificate.Status != "failed" || v.DBCertificate.Error == "" {
		t.Fatalf("failed request not reflected: %+v", v.DBCertificate)
	}
	if fake.dbCertSet == nil || !*fake.dbCertSet {
		t.Fatal("SetDBCertificate not called with true")
	}

	fake.dbCert = &core.Certificate{ID: "crt_db"}
	w.owner.must(200, "GET", "/platform/https", nil, &v)
	if v.DBCertificate.Status != "issued" {
		t.Fatalf("issued certificate not reflected: %+v", v.DBCertificate)
	}

	// Disabling never removes the request or the certificate, which stays usable; the status
	// must not claim otherwise.
	dc = dbCertFields{}
	w.owner.must(200, "PUT", "/platform/https/db-certificate", map[string]bool{"enabled": false}, &dc)
	if dc.Enabled || dc.Status != "issued" {
		t.Fatalf("disabled state: %+v", dc)
	}

	entries, err := h.db.Org(w.orgA).AuditLog(ctx, 50, store.AuditCursor{})
	must(t, err)
	seen := 0
	for _, e := range entries {
		if e.Action == "platform.db_certificate.set" {
			seen++
		}
	}
	if seen != 2 {
		t.Fatalf("db-certificate changes not audited: %d entries", seen)
	}
}

type dbCertFields struct {
	Enabled bool   `json:"enabled"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Error   string `json:"error"`
}
type httpsView2 struct {
	DBCertificate dbCertFields `json:"db_certificate"`
}
