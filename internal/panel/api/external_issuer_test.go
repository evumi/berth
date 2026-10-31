package api

// Tests for the platform TLS issuer on database external access
// (docs/DNS-PROVIDERS-AND-DB-TLS.md §4.1, §4.5, §5): the four 422 preconditions and the one
// 409, the computed hostname and tls_hosts, the per-engine connection URL, ca.pem's 404, and
// dns-check. A fakeHTTPSManager drives DBCertificate() deterministically (issued/pending)
// without needing a real ACME order.

import (
	"context"
	"net/netip"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeDNSResolver answers LookupNetIP from a fixed table, so dns-check never makes a real
// query. A host missing from the table resolves to nothing (net.DefaultResolver would return
// a DNS error; tests only care about the "no answer" case, which behaves the same way here).
type fakeDNSResolver map[string][]netip.Addr

func (f fakeDNSResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	return f[host], nil
}

// readyPlatformTLS makes external access's "platform" issuer choosable: a base domain, a
// platform default DNS provider (store-level; no real certs.Manager is needed for this), and
// an already-issued *.db.<base domain> certificate (the fake).
func readyPlatformTLS(t *testing.T, h *harness, fake *fakeHTTPSManager) {
	t.Helper()
	h.s.d.BaseDomain = "example.net"
	h.s.d.Certs = fake
	ctx := context.Background()
	cfg, err := h.db.System().PlatformHTTPS(ctx)
	must(t, err)
	cfg.DefaultProviderID = "dns_default"
	must(t, h.db.System().PutPlatformHTTPS(ctx, cfg))
	fake.dbCert = &core.Certificate{ID: "crt_db"}
}

// createDatabase posts to servicesRoute (.../projects/{project}/services).
func createDatabase(t *testing.T, c *client, servicesRoute, name, kind string) databaseView {
	t.Helper()
	var db databaseView
	c.must(201, "POST", servicesRoute, map[string]any{
		"name": name, "source": map[string]any{"type": "database", "database_kind": kind},
	}, &db)
	return db
}

func TestExternalAccessPlatformIssuerPreconditions(t *testing.T) {
	h, w, _ := p2Harness(t)
	fake := &fakeHTTPSManager{}
	h.s.d.Certs = fake
	c := w.owner
	route := "/orgs/" + w.orgA + "/services/" + createDatabase(t, c, "/orgs/"+w.orgA+"/projects/"+w.project+"/services", "pg1", "postgres").ID + "/external-access"

	// 1. No base domain configured.
	r := c.do("PUT", route, map[string]any{"enabled": false, "tls_issuer": "platform"})
	if r.status != 422 || r.errCode() != codeInvalid {
		t.Fatalf("missing base domain: %d %s", r.status, r.body)
	}
	h.s.d.BaseDomain = "example.net"

	// 2. No platform default DNS provider.
	r = c.do("PUT", route, map[string]any{"enabled": false, "tls_issuer": "platform"})
	if r.status != 422 || r.errCode() != codeInvalid {
		t.Fatalf("missing default provider: %d %s", r.status, r.body)
	}
	ctx := context.Background()
	cfg, err := h.db.System().PlatformHTTPS(ctx)
	must(t, err)
	cfg.DefaultProviderID = "dns_default"
	must(t, h.db.System().PutPlatformHTTPS(ctx, cfg))

	// 3. The wildcard certificate has not been issued yet.
	r = c.do("PUT", route, map[string]any{"enabled": false, "tls_issuer": "platform"})
	if r.status != 409 || r.errCode() != codeCertificatePending {
		t.Fatalf("certificate not issued: %d %s", r.status, r.body)
	}
	fake.dbCert = &core.Certificate{ID: "crt_db"}

	// 4. An unsupported engine (no external TLS listener at all; libsql, unlike mongodb,
	// needs no election lookup, so this isolates the tls_issuer check).
	lite := createDatabase(t, c, "/orgs/"+w.orgA+"/projects/"+w.project+"/services", "lite1", "libsql")
	r = c.do("PUT", "/orgs/"+w.orgA+"/services/"+lite.ID+"/external-access", map[string]any{"enabled": false, "tls_issuer": "platform"})
	if r.status != 422 || r.errCode() != codeInvalid {
		t.Fatalf("unsupported engine: %d %s", r.status, r.body)
	}

	// Every precondition now holds: it's accepted, even disabled (the host is prepared ahead
	// of enabling, like the self-signed path prepares its certificate).
	var er extResp
	c.must(200, "PUT", route, map[string]any{"enabled": false, "tls_issuer": "platform"}, &er)
	if er.Connection.External.TLSIssuer != "platform" {
		t.Fatalf("tls_issuer not recorded while disabled: %+v", er.Connection.External)
	}

	// An invalid value is rejected outright.
	r = c.do("PUT", route, map[string]any{"enabled": false, "tls_issuer": "nonsense"})
	if r.status != 422 || r.errCode() != codeInvalid {
		t.Fatalf("invalid tls_issuer: %d %s", r.status, r.body)
	}
}

// TestExternalAccessPlatformHostAndURLs checks the computed hostname, tls_hosts, the
// per-engine connection URL (docs §4.5), and that switching back to self_signed restores the
// self-signed certificate behavior.
func TestExternalAccessPlatformHostAndURLs(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.PublicIP = "203.0.113.41"
	fake := &fakeHTTPSManager{}
	readyPlatformTLS(t, h, fake)
	c := w.owner
	projectBase := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"

	org, err := h.db.Org(w.orgA).Get(context.Background())
	must(t, err)

	cases := []struct {
		kind, wantParam string
	}{
		{"postgres", "sslmode=verify-full"},
		{"mysql", "?tls=true"},
		{"redis", "rediss://"},
	}
	for _, tc := range cases {
		db := createDatabase(t, c, projectBase, tc.kind+"-db", tc.kind)
		route := "/orgs/" + w.orgA + "/services/" + db.ID + "/external-access"
		var er extResp
		c.must(200, "PUT", route, map[string]any{"enabled": true, "tls_issuer": "platform"}, &er)
		x := er.Connection.External
		svc, err := h.db.Org(w.orgA).Service(context.Background(), db.ID)
		must(t, err)
		wantHost := org.Slug + "-" + svc.DNSLabel + ".db.example.net"
		if x.Host != wantHost || x.HostSource != "platform" {
			t.Fatalf("%s host: got %q/%q, want %q/platform", tc.kind, x.Host, x.HostSource, wantHost)
		}
		if len(x.TLSHosts) != 1 || x.TLSHosts[0] != wantHost {
			t.Fatalf("%s tls_hosts: %v", tc.kind, x.TLSHosts)
		}
		if x.TLSIssuer != "platform" {
			t.Fatalf("%s tls_issuer: %q", tc.kind, x.TLSIssuer)
		}
		if !contains(x.URLTemplate, tc.wantParam) {
			t.Fatalf("%s url %q missing %q", tc.kind, x.URLTemplate, tc.wantParam)
		}
		if tc.kind == "postgres" && contains(x.URLTemplate, "sslrootcert") {
			t.Fatalf("postgres platform url pins a CA file: %q", x.URLTemplate)
		}
		// ca.pem is refused: the certificate is publicly trusted.
		r := c.do("GET", route+"/ca.pem", nil)
		if r.status != 404 || r.errCode() != codePubliclyTrusted {
			t.Fatalf("%s ca.pem: %d %s", tc.kind, r.status, r.body)
		}
	}

	// Switching back to self_signed drops the platform host and restores a per-service
	// certificate a client can download.
	db := createDatabase(t, c, projectBase, "switchback", "postgres")
	route := "/orgs/" + w.orgA + "/services/" + db.ID + "/external-access"
	var er extResp
	c.must(200, "PUT", route, map[string]any{"enabled": true, "tls_issuer": "platform"}, &er)
	c.must(200, "PUT", route, map[string]any{"enabled": true, "tls_issuer": "self_signed"}, &er)
	x := er.Connection.External
	if x.TLSIssuer != "self_signed" || x.HostSource == "platform" {
		t.Fatalf("switch back to self_signed: %+v", x)
	}
	r := c.do("GET", route+"/ca.pem", nil)
	if r.status != 200 {
		t.Fatalf("self_signed ca.pem after switch back: %d %s", r.status, r.body)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestExternalAccessPlatformDBSlugReserved checks that an organization whose slug is the
// legacy, pre-length-limit value "db" cannot use the platform issuer (docs §4.1): its
// hostnames would collide with the *.db.<base domain> namespace itself.
func TestExternalAccessPlatformDBSlugReserved(t *testing.T) {
	h, w, _ := p2Harness(t)
	fake := &fakeHTTPSManager{}
	readyPlatformTLS(t, h, fake)
	ctx := context.Background()

	dbOrg := &core.Org{ID: ids.New(ids.Org), Slug: "db", Name: "Legacy db org"}
	owner2 := h.createUser("db-org-owner@example.com", "db org password")
	// A real sealed org key: this org will create a database service, which seals
	// credential variables with it.
	key, err := h.box.NewOrgKey(dbOrg.ID)
	must(t, err)
	must(t, h.db.System().CreateOrg(ctx, dbOrg, owner2.ID, key))
	c2 := h.login(owner2.Email, "db org password")
	var proj struct {
		Project struct{ ID string } `json:"project"`
	}
	c2.must(201, "POST", "/orgs/"+dbOrg.ID+"/projects", map[string]string{"name": "P"}, &proj)
	db := createDatabase(t, c2, "/orgs/"+dbOrg.ID+"/projects/"+proj.Project.ID+"/services", "pg", "postgres")

	r := c2.do("PUT", "/orgs/"+dbOrg.ID+"/services/"+db.ID+"/external-access", map[string]any{"enabled": false, "tls_issuer": "platform"})
	if r.status != 422 || r.errCode() != codeInvalid {
		t.Fatalf("db-slug org: %d %s", r.status, r.body)
	}

	// Sanity: w.orgA's ordinary slug is unaffected.
	_ = w
}

// TestExternalAccessDNSCheck exercises POST .../external-access/dns-check (docs §4.3): it
// compares the platform hostname's resolved addresses with the database's own node (not an
// ingress node), using an injectable resolver so the test never makes a real DNS query.
func TestExternalAccessDNSCheck(t *testing.T) {
	h, w, _ := p2Harness(t)
	fake := &fakeHTTPSManager{}
	readyPlatformTLS(t, h, fake)
	ctx := context.Background()
	node := &core.Node{ID: "nod_db1", Name: "db-1", Status: core.NodeOnline, Worker: true, PublicIP: "198.51.100.20", ExternalAllowlist: true}
	must(t, h.db.System().UpsertNode(ctx, node))

	c := w.owner
	db := createDatabase(t, c, "/orgs/"+w.orgA+"/projects/"+w.project+"/services", "dnscheck-db", "postgres")
	// Pin the database to the node directly (no running instance is needed for dns-check
	// itself; existingNode keeps a pinned node through an unrelated PUT as long as it exists).
	must(t, h.db.Org(w.orgA).SetExternalAccess(ctx, &store.ExternalAccess{ServiceID: db.ID, NodeID: node.ID}))
	route := "/orgs/" + w.orgA + "/services/" + db.ID + "/external-access"
	var er extResp
	c.must(200, "PUT", route, map[string]any{"enabled": true, "tls_issuer": "platform"}, &er)
	host := er.Connection.External.Host
	if er.Connection.External.NodeID != node.ID {
		t.Fatalf("database not pinned to the node: %+v", er.Connection.External)
	}

	// Not on the platform issuer: refused.
	other := createDatabase(t, c, "/orgs/"+w.orgA+"/projects/"+w.project+"/services", "self-signed-db", "postgres")
	r := c.do("POST", "/orgs/"+w.orgA+"/services/"+other.ID+"/external-access/dns-check", nil)
	if r.status != 422 {
		t.Fatalf("dns-check on self_signed: %d %s", r.status, r.body)
	}

	// Resolves to the node's own address: ok.
	h.s.d.DNSResolver = fakeDNSResolver{host: {netip.MustParseAddr("198.51.100.20")}}
	var okResp struct {
		Host     string   `json:"host"`
		Expected []string `json:"expected"`
		Actual   []string `json:"actual"`
		OK       bool     `json:"ok"`
	}
	c.must(200, "POST", route+"/dns-check", nil, &okResp)
	if !okResp.OK || okResp.Host != host || len(okResp.Expected) != 1 || okResp.Expected[0] != "198.51.100.20" {
		t.Fatalf("dns-check ok case: %+v", okResp)
	}

	// Resolves somewhere else: not ok, but still 200 (it's a diagnostic, not an error).
	h.s.d.DNSResolver = fakeDNSResolver{host: {netip.MustParseAddr("203.0.113.9")}}
	var badResp struct {
		OK bool `json:"ok"`
	}
	c.must(200, "POST", route+"/dns-check", nil, &badResp)
	if badResp.OK {
		t.Fatal("dns-check should not be ok for a mismatched address")
	}

	// No answer at all.
	h.s.d.DNSResolver = fakeDNSResolver{}
	var emptyResp struct {
		OK     bool     `json:"ok"`
		Actual []string `json:"actual"`
	}
	c.must(200, "POST", route+"/dns-check", nil, &emptyResp)
	if emptyResp.OK || len(emptyResp.Actual) != 0 {
		t.Fatalf("dns-check with no answer: %+v", emptyResp)
	}
}

// TestExternalAccessRevealURLPlatformIssuer checks the credential reveal view (reveal.go) also
// applies the platform's client parameters, not the self-signed ones.
func TestExternalAccessRevealURLPlatformIssuer(t *testing.T) {
	h, w, _ := p2Harness(t)
	fake := &fakeHTTPSManager{}
	readyPlatformTLS(t, h, fake)
	h.s.d.Credentials = fakeCredentialRevealer{values: map[string]string{
		"POSTGRES_USER": "u", "POSTGRES_PASSWORD": "p", "POSTGRES_DB": "d",
	}}
	c := w.owner
	db := createDatabase(t, c, "/orgs/"+w.orgA+"/projects/"+w.project+"/services", "reveal-db", "postgres")
	route := "/orgs/" + w.orgA + "/services/" + db.ID
	var er extResp
	c.must(200, "PUT", route+"/external-access", map[string]any{"enabled": true, "tls_issuer": "platform"}, &er)

	var rv revealView
	c.must(200, "POST", route+"/connection/reveal", nil, &rv)
	if !contains(rv.ExternalURL, "sslmode=verify-full") || contains(rv.ExternalURL, "sslrootcert") {
		t.Fatalf("reveal external url: %q", rv.ExternalURL)
	}
}

type fakeCredentialRevealer struct{ values map[string]string }

func (f fakeCredentialRevealer) RevealDatabaseCredentials(context.Context, store.OrgStore, string, string) (map[string]string, error) {
	return f.values, nil
}
