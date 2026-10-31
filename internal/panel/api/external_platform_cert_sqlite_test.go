package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/store"
)

// selfIssuer stands in for ACME: it signs whatever name is asked for, DNS-01 included.
type selfIssuer struct{ orders map[string]int }

func (*selfIssuer) DNS01() bool { return true }
func (*selfIssuer) RenewAt(context.Context, *x509.Certificate) (time.Time, bool) {
	return time.Time{}, false
}
func (i *selfIssuer) ObtainDNS(ctx context.Context, names []string, _ certs.DNSCredentials) ([]byte, []byte, error) {
	return i.Obtain(ctx, names, true)
}
func (i *selfIssuer) Obtain(_ context.Context, names []string, _ bool) ([]byte, []byte, error) {
	i.orders[names[0]]++
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names, NotBefore: now, NotAfter: now.Add(90 * 24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kder, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), nil
}

// The field regression end to end, with the real certs.Manager and SQLite store: the
// connection view tells a tenant why the platform certificate is blocked, the save is refused
// with that reason and nothing is persisted, then (once the admin enables it and it is issued
// through SQLite) the same save succeeds and survives a reload.
func TestExternalAccessPlatformCertificateThroughSQLite(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	h.s.d.BaseDomain = "example.net"
	iss := &selfIssuer{orders: map[string]int{}}
	m := certs.NewWithIssuer(certs.Config{BaseDomain: "example.net"}, h.db, h.box, nil, iss)
	h.s.d.Certs = m
	provider, err := m.SaveDNSProvider(ctx, "", "", "Platform", certs.DNSCredentials{Kind: "cloudflare", Token: "fixture-token"})
	must(t, err)
	must(t, m.SetPlatformDNSProvider(ctx, provider))

	c := w.owner
	svc := createDatabase(t, c, "/orgs/"+w.orgA+"/projects/"+w.project+"/services", "queue-redis", "redis")
	route := "/orgs/" + w.orgA + "/services/" + svc.ID + "/external-access"
	body := map[string]any{"enabled": true, "port": 0, "allow_cidrs": []string{}, "tls_issuer": "platform"}

	var conn struct {
		External struct {
			Enabled             bool   `json:"enabled"`
			TLSIssuer           string `json:"tls_issuer"`
			PlatformCertificate struct {
				Status string `json:"status"`
				Reason string `json:"reason"`
				Error  string `json:"error"`
			} `json:"platform_certificate"`
		} `json:"external"`
	}
	connRoute := "/orgs/" + w.orgA + "/services/" + svc.ID + "/connection"
	c.must(200, "GET", connRoute, nil, &conn)
	if conn.External.PlatformCertificate.Status != "off" || conn.External.PlatformCertificate.Reason != "not_enabled" {
		t.Fatalf("not enabled: %+v", conn.External.PlatformCertificate)
	}
	r := c.do("PUT", route, body)
	if r.status != 409 || r.errCode() != codeCertificatePending {
		t.Fatalf("save before issuance: %d %s", r.status, r.body)
	}
	c.must(200, "GET", connRoute, nil, &conn)
	if conn.External.Enabled || conn.External.TLSIssuer != "self_signed" {
		t.Fatalf("a refused save was persisted: %+v", conn.External)
	}

	// The admin enables it; until a sync issues it, it is pending.
	must(t, m.SetDBCertificate(ctx, true))
	c.must(200, "GET", connRoute, nil, &conn)
	if conn.External.PlatformCertificate.Status != "pending" {
		t.Fatalf("enabled: %+v", conn.External.PlatformCertificate)
	}
	must(t, m.Sync(ctx))
	if iss.orders["*.db.example.net"] != 1 {
		t.Fatalf("orders = %v", iss.orders)
	}
	c.must(200, "GET", connRoute, nil, &conn)
	if conn.External.PlatformCertificate.Status != "issued" {
		t.Fatalf("issued certificate not readable through SQLite: %+v", conn.External.PlatformCertificate)
	}

	c.must(200, "PUT", route, body, nil)
	c.must(200, "GET", connRoute, nil, &conn)
	if !conn.External.Enabled || conn.External.TLSIssuer != "platform" {
		t.Fatalf("saved setting lost on reload: %+v", conn.External)
	}
	must(t, m.Sync(ctx))
	if iss.orders["*.db.example.net"] != 1 {
		t.Fatalf("issued certificate was ordered again: %v", iss.orders)
	}
}

// A failed issuance is reported to tenants as failed, without the request's raw error.
func TestExternalAccessPlatformCertificateFailedHidesError(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	h.s.d.BaseDomain = "example.net"
	h.s.d.Certs = &fakeHTTPSManager{store: h.db}
	cfg, err := h.db.System().PlatformHTTPS(ctx)
	must(t, err)
	cfg.DefaultProviderID, cfg.DBCertificate = "dns_default", true
	cfg.Requests = append(cfg.Requests, store.CertificateRequest{ID: "crtproj_db", ProviderID: "dns_default", Name: "*.db.example.net", Status: "failed", Error: "zone example.net: token lacks DNS edit"})
	must(t, h.db.System().PutPlatformHTTPS(ctx, cfg))
	svc := createDatabase(t, w.owner, "/orgs/"+w.orgA+"/projects/"+w.project+"/services", "cache", "redis")
	r := w.owner.must(200, "GET", "/orgs/"+w.orgA+"/services/"+svc.ID+"/connection", nil, nil)
	if !strings.Contains(string(r.body), `"platform_certificate":{"enabled":true,"status":"failed","reason":"failed"}`) || strings.Contains(string(r.body), "token lacks") {
		t.Fatalf("connection: %s", r.body)
	}
}
