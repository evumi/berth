package api

// Moving a certificate to another DNS provider and deleting a provider, on the organization
// and platform routes. The certs package tests the renewal behavior itself; these cover
// permissions, scoping, the HTTP mapping and the audit trail.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/store"
)

type boundCert struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ProviderID string `json:"provider_id"`
	Status     string `json:"status"`
}
type boundView struct {
	DefaultProviderID string           `json:"default_provider_id"`
	Providers         []providerFields `json:"providers"`
	Certificates      []boundCert      `json:"certificates"`
}

func TestOrgCertificateProviderChangeAndProviderDelete(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, err := certs.New(certs.Config{DataDir: t.TempDir()}, h.db, h.box, h.routes)
	must(t, err)
	h.s.d.Certs = m
	base := "/orgs/" + w.orgA + "/https"
	member := h.login("member@example.com", "member password")

	var v boundView
	w.owner.must(200, "PUT", base+"/providers", map[string]string{"name": "Old", "token": "fixture-old-credential"}, &v)
	oldP := v.Providers[0].ID
	w.owner.must(200, "PUT", base+"/providers", map[string]string{"name": "New", "token": "fixture-new-credential"}, &v)
	newP := v.Providers[0].ID
	if newP == oldP {
		newP = v.Providers[1].ID
	}
	w.owner.must(200, "POST", base+"/certificates", map[string]any{"provider_id": oldP, "names": []string{"a.example.com"}}, &v)
	certID := v.Certificates[0].ID
	certPath := base + "/certificates/" + certID + "/provider"

	// Owner only.
	member.must(403, "PUT", certPath, map[string]string{"provider_id": newP}, nil)
	member.must(403, "DELETE", base+"/providers/"+oldP, nil, nil)

	// Still in use: deleting needs a replacement, and the replacement must be another provider.
	r := w.owner.do("DELETE", base+"/providers/"+oldP, nil)
	if r.status != 409 || r.errCode() != codeProviderInUse {
		t.Fatalf("delete in use: %d %s", r.status, r.body)
	}
	for _, bad := range []string{oldP, "dns_missing"} {
		r = w.owner.do("DELETE", base+"/providers/"+oldP+"?replace_with="+bad, nil)
		var body errorBody
		r.json(t, &body)
		if r.status != 422 || body.Error.Field != "replace_with" {
			t.Fatalf("replace_with=%s: %d %s", bad, r.status, r.body)
		}
	}

	// Ids from elsewhere are not found.
	w.owner.must(404, "PUT", base+"/certificates/crtproj_missing/provider", map[string]string{"provider_id": newP}, nil)
	w.owner.must(404, "PUT", certPath, map[string]string{"provider_id": "dns_missing"}, nil)
	w.owner.must(404, "DELETE", base+"/providers/dns_missing", nil, nil)
	w.owner.must(422, "PUT", certPath, map[string]string{}, nil)

	w.owner.must(200, "PUT", certPath, map[string]string{"provider_id": newP}, &v)
	if len(v.Certificates) != 1 || v.Certificates[0].ProviderID != newP {
		t.Fatalf("certificate not moved: %+v", v.Certificates)
	}
	// Nothing uses the old provider now.
	w.owner.must(200, "DELETE", base+"/providers/"+oldP, nil, &v)
	if len(v.Providers) != 1 || v.Providers[0].ID != newP {
		t.Fatalf("provider not deleted: %+v", v.Providers)
	}

	log, err := h.db.Org(w.orgA).AuditLog(context.Background(), 200, store.AuditCursor{})
	must(t, err)
	seen := map[string]bool{}
	for _, e := range log {
		seen[e.Action] = true
		if strings.Contains(e.Meta, "fixture-") {
			t.Fatalf("audit %s carries a credential: %s", e.Action, e.Meta)
		}
	}
	for _, action := range []string{"certificate.provider_changed", "dns_provider.deleted"} {
		if !seen[action] {
			t.Fatalf("no %s audit record", action)
		}
	}
}

func TestPlatformProviderDeleteMovesCertificatesAndDefault(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	m, err := certs.New(certs.Config{DataDir: t.TempDir(), BaseDomain: "apps.example.com"}, h.db, h.box, h.routes)
	must(t, err)
	h.s.d.Certs = m
	base := "/platform/https"

	var v boundView
	w.owner.must(200, "PUT", base+"/providers", map[string]string{"name": "Old", "token": "fixture-old-credential"}, &v)
	oldP := v.Providers[0].ID
	w.owner.must(200, "PUT", base+"/providers", map[string]string{"name": "New", "token": "fixture-new-credential"}, &v)
	newP := v.Providers[0].ID
	if newP == oldP {
		newP = v.Providers[1].ID
	}
	w.owner.must(200, "PUT", base+"/default-provider", map[string]string{"provider_id": oldP}, &v)
	w.owner.must(200, "POST", base+"/certificates", map[string]any{"provider_id": oldP, "names": []string{"*.acme.apps.example.com", "*.beta.apps.example.com"}}, &v)

	// Switching the default alone leaves the certificates where they were.
	w.owner.must(200, "PUT", base+"/default-provider", map[string]string{"provider_id": newP}, &v)
	for _, c := range v.Certificates {
		if c.ProviderID != oldP {
			t.Fatalf("plain default switch moved a certificate: %+v", c)
		}
	}
	// Switching with rebind_certificates moves the ones on the previous default.
	w.owner.must(200, "PUT", base+"/default-provider", map[string]string{"provider_id": oldP}, &v)
	w.owner.must(200, "PUT", base+"/default-provider", map[string]any{"provider_id": newP, "rebind_certificates": true}, &v)
	if v.DefaultProviderID != newP || len(v.Certificates) != 2 {
		t.Fatalf("default switch: %+v", v)
	}
	for _, c := range v.Certificates {
		if c.ProviderID != newP {
			t.Fatalf("rebind_certificates left a certificate behind: %+v", c)
		}
	}

	// Deleting the default provider that certificates use: blocked, then moved with a replacement.
	r := w.owner.do("DELETE", base+"/providers/"+newP, nil)
	if r.status != 409 || r.errCode() != codeProviderInUse {
		t.Fatalf("delete default in use: %d %s", r.status, r.body)
	}
	w.owner.must(200, "DELETE", base+"/providers/"+newP+"?replace_with="+oldP, nil, &v)
	if len(v.Providers) != 1 || v.Providers[0].ID != oldP || v.DefaultProviderID != oldP {
		t.Fatalf("after delete: %+v", v)
	}
	for _, c := range v.Certificates {
		if c.ProviderID != oldP {
			t.Fatalf("certificate not moved to the replacement: %+v", c)
		}
	}

	// A platform provider shared into an organization is not that organization's to delete.
	must(t, m.SetProviderShares(context.Background(), oldP, []string{w.orgA}))
	w.owner.must(404, "DELETE", "/orgs/"+w.orgA+"/https/providers/"+oldP, nil, nil)
}

func TestProviderInUseErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{certs.ErrProviderInUse{Certificates: 2}, codeProviderInUse},
		{certs.ErrProviderInUse{Default: true}, codeProviderInUse},
		{certs.ErrProviderInUse{Shared: true}, codeProviderSharedInUse},
	} {
		if e := mapError(tc.err); e.Status != http.StatusConflict || e.Code != tc.code {
			t.Fatalf("%v: %d %s", tc.err, e.Status, e.Code)
		}
	}
}
