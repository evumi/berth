package certs

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// fakeKeys "seals" by prefixing the AAD, so a key opened under another id fails like AES-GCM would.
type fakeKeys struct{}

func (fakeKeys) SealCertKey(id string, p []byte) ([]byte, []byte, error) {
	return append([]byte("sealed:"+id+":"), p...), []byte("nonce"), nil
}

func (fakeKeys) OpenCertKey(id string, c, n []byte) ([]byte, error) {
	pfx := []byte("sealed:" + id + ":")
	if !bytes.HasPrefix(c, pfx) {
		return nil, errors.New("message authentication failed")
	}
	return c[len(pfx):], nil
}

type fakeIssuer struct {
	mu       sync.Mutex
	dns      bool
	calls    []string // name|dns01
	fail     map[string]error
	validity time.Duration
	now      func() time.Time
	ari      time.Time
}

func (f *fakeIssuer) DNS01() bool { return f.dns }

func (f *fakeIssuer) Obtain(ctx context.Context, names []string, dns01 bool) ([]byte, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tag := names[0]
	if dns01 {
		tag += "|dns"
	}
	f.calls = append(f.calls, tag)
	if err := f.fail[names[0]]; err != nil {
		return nil, nil, err
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	now := f.now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: names[0]},
		DNSNames: names, NotBefore: now, NotAfter: now.Add(f.validity)}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	kder, _ := x509.MarshalECPrivateKey(key)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), nil
}

func (f *fakeIssuer) RenewAt(ctx context.Context, c *x509.Certificate) (time.Time, bool) {
	return f.ari, !f.ari.IsZero()
}

func (f *fakeIssuer) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	sort.Strings(c)
	return c
}

type countRoutes struct{ n int }

func (c *countRoutes) RefreshRoutes(context.Context) error { c.n++; return nil }

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func seedDomains(t *testing.T, st *memstore.Store) {
	ctx := context.Background()
	for _, d := range []core.Domain{
		{ID: "d1", OrgID: "org1", ServiceID: "s1", EnvironmentID: "e1", Hostname: "Shop.Example.org", CertStatus: "pending"},
		{ID: "d2", OrgID: "org1", ServiceID: "s1", EnvironmentID: "e1", Hostname: "web-production.acme.apps.example.com", Generated: true, CertStatus: "pending"},
		{ID: "d3", OrgID: "org1", ServiceID: "s2", EnvironmentID: "e1", Hostname: "api-production.acme.apps.example.com", Generated: true, CertStatus: "pending"},
		{ID: "d4", OrgID: "org2", ServiceID: "s3", EnvironmentID: "e2", Hostname: "web-pr-7.beta.preview.apps.example.com", Generated: true, CertStatus: "pending"},
	} {
		d := d
		if err := st.Org(d.OrgID).CreateDomain(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}
}

func domainStatus(t *testing.T, st *memstore.Store) map[string]string {
	ds, _ := st.System().AllDomains(context.Background())
	out := map[string]string{}
	for _, d := range ds {
		out[d.ID] = d.CertStatus
		if d.CertError != "" {
			out[d.ID] += ":" + d.CertError
		}
	}
	return out
}

func newTestManager(t *testing.T, dns bool, maxOrders int) (*Manager, *fakeIssuer, *memstore.Store, *countRoutes, *clock) {
	st := memstore.New()
	seedDomains(t, st)
	clk := &clock{t: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
	iss := &fakeIssuer{dns: dns, fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: clk.now}
	routes := &countRoutes{}
	m := NewWithIssuer(Config{BaseDomain: "apps.example.com", ExtraHosts: []string{"panel.example.com"}, MaxOrdersPerHour: maxOrders, Now: clk.now},
		st, fakeKeys{}, routes, iss)
	return m, iss, st, routes, clk
}

func TestPlansAndIssue(t *testing.T) {
	tests := []struct {
		name string
		dns  bool
		want []string
	}{
		{"http-01 only: one cert per hostname", false, []string{
			"api-production.acme.apps.example.com", "panel.example.com", "shop.example.org",
			"web-pr-7.beta.preview.apps.example.com", "web-production.acme.apps.example.com",
		}},
		{"dns-01: wildcards for generated names", true, []string{
			"*.acme.apps.example.com|dns", "*.beta.preview.apps.example.com|dns", "panel.example.com", "shop.example.org",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			m, iss, st, routes, _ := newTestManager(t, tt.dns, 0)
			if err := m.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			if got := iss.takeCalls(); strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("orders = %v\nwant     %v", got, tt.want)
			}
			for id, s := range domainStatus(t, st) {
				if s != "issued" {
					t.Fatalf("domain %s = %s", id, s)
				}
			}
			if routes.n != 1 {
				t.Fatalf("routes refreshed %d times", routes.n)
			}
			certs, _ := st.System().Certificates(ctx)
			if len(certs) != len(tt.want) {
				t.Fatalf("stored %d certs", len(certs))
			}
			for _, c := range certs {
				if bytes.Contains(c.KeyCipher, []byte("PRIVATE KEY")) && !bytes.HasPrefix(c.KeyCipher, []byte("sealed:"+c.ID)) {
					t.Fatal("private key stored unsealed")
				}
				key, err := fakeKeys{}.OpenCertKey(c.ID, c.KeyCipher, c.KeyNonce)
				if err != nil || !bytes.Contains(key, []byte("PRIVATE KEY")) {
					t.Fatalf("key of %s does not open with its id: %v", c.ID, err)
				}
				if c.ID != CertID(c.Domains[0]) || c.RenewAfter.Sub(c.NotAfter) != -30*24*time.Hour {
					t.Fatalf("cert %+v", c)
				}
			}
			// Nothing to do on the next pass.
			_ = m.Sync(ctx)
			if got := iss.takeCalls(); len(got) != 0 || routes.n != 1 {
				t.Fatalf("second sync ordered %v", got)
			}
		})
	}
}

func TestRenewal(t *testing.T) {
	ctx := context.Background()
	m, iss, _, routes, clk := newTestManager(t, true, 0)
	_ = m.Sync(ctx)
	iss.takeCalls()
	clk.t = clk.t.Add(59 * 24 * time.Hour) // 2/3 of 90 days is day 60
	_ = m.Sync(ctx)
	if got := iss.takeCalls(); len(got) != 0 {
		t.Fatalf("renewed too early: %v", got)
	}
	clk.t = clk.t.Add(2 * 24 * time.Hour)
	_ = m.Sync(ctx)
	if got := iss.takeCalls(); len(got) != 4 || routes.n != 2 {
		t.Fatalf("renewals = %v, refreshes = %d", got, routes.n)
	}

	// ARI decides when the CA suggests a time.
	m2, iss2, st2, _, clk2 := newTestManager(t, false, 0)
	iss2.ari = clk2.t.Add(10 * 24 * time.Hour)
	_ = m2.Sync(ctx)
	certs, _ := st2.System().Certificates(ctx)
	if !certs[0].RenewAfter.Equal(iss2.ari) {
		t.Fatalf("renew_after = %v, want ARI %v", certs[0].RenewAfter, iss2.ari)
	}
}

func TestFailureBackoffAndRateLimit(t *testing.T) {
	ctx := context.Background()
	m, iss, st, _, clk := newTestManager(t, true, 0)
	iss.fail["shop.example.org"] = errors.New("acme: error: 403 :: urn:ietf:params:acme:error:unauthorized :: invalid response from http://shop.example.org/.well-known/acme-challenge/x")
	_ = m.Sync(ctx)
	iss.takeCalls()
	s := domainStatus(t, st)
	if !strings.HasPrefix(s["d1"], "failed:acme: error: 403") || s["d2"] != "issued" {
		t.Fatalf("status = %v", s)
	}
	_ = m.Sync(ctx)
	if got := iss.takeCalls(); len(got) != 0 {
		t.Fatalf("retried without backoff: %v", got)
	}
	clk.t = clk.t.Add(6 * time.Minute)
	delete(iss.fail, "shop.example.org")
	_ = m.Sync(ctx)
	if got := iss.takeCalls(); len(got) != 1 || got[0] != "shop.example.org" {
		t.Fatalf("retry = %v", got)
	}
	if domainStatus(t, st)["d1"] != "issued" {
		t.Fatal("not issued after retry")
	}

	// Hourly cap.
	m2, iss2, st2, _, clk2 := newTestManager(t, false, 2)
	_ = m2.Sync(ctx)
	if got := iss2.takeCalls(); len(got) != 2 {
		t.Fatalf("orders in the first hour = %v", got)
	}
	pending := 0
	for _, v := range domainStatus(t, st2) {
		if strings.HasPrefix(v, "pending:Waiting for the certificate order limit") {
			pending++
		}
	}
	// Names in order: api-production (d3), panel (no domain row), shop, web-pr-7, web-production.
	if pending != 3 {
		t.Fatalf("pending = %d, want 3", pending)
	}
	clk2.t = clk2.t.Add(61 * time.Minute)
	_ = m2.Sync(ctx)
	if got := iss2.takeCalls(); len(got) != 2 {
		t.Fatalf("orders in the second hour = %v", got)
	}
}

func TestDomainsChangedKicksRun(t *testing.T) {
	m, iss, st, _, _ := newTestManager(t, false, 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = m.Run(ctx); close(done) }()
	waitCalls := func(n int) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			iss.mu.Lock()
			c := len(iss.calls)
			iss.mu.Unlock()
			if c >= n {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("want %d orders", n)
	}
	waitCalls(5)
	_ = st.Org("org1").CreateDomain(context.Background(), &core.Domain{ID: "d9", OrgID: "org1", Hostname: "new.example.org"})
	m.DomainsChanged()
	waitCalls(6)
	cancel()
	<-done
}

func TestChallengeHandler(t *testing.T) {
	st := memstore.New()
	ch := NewHTTPChallenges(st)
	if err := ch.Present("shop.example.org", "tok_123-AB", "tok_123-AB.thumb"); err != nil {
		t.Fatal(err)
	}
	other := NewHTTPChallenges(st) // another process: answers from the store
	tests := []struct {
		h      http.Handler
		method string
		path   string
		code   int
		body   string
	}{
		{ch, "GET", ChallengePath + "tok_123-AB", 200, "tok_123-AB.thumb"},
		{other, "GET", ChallengePath + "tok_123-AB", 200, "tok_123-AB.thumb"},
		{ch, "GET", ChallengePath + "unknown", 404, ""},
		{ch, "GET", ChallengePath + "../etc", 404, ""},
		{ch, "GET", "/other/tok_123-AB", 404, ""},
		{ch, "POST", ChallengePath + "tok_123-AB", 405, ""},
	}
	for _, tt := range tests {
		rec := httptest.NewRecorder()
		tt.h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
		if rec.Code != tt.code || (tt.body != "" && rec.Body.String() != tt.body) {
			t.Errorf("%s %s = %d %q", tt.method, tt.path, rec.Code, rec.Body.String())
		}
	}
	_ = ch.CleanUp("shop.example.org", "tok_123-AB", "")
	rec := httptest.NewRecorder()
	ch.ServeHTTP(rec, httptest.NewRequest("GET", ChallengePath+"tok_123-AB", nil))
	if rec.Code != 200 { // still in the store until it expires
		t.Fatalf("after cleanup = %d", rec.Code)
	}
	ch.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	rec = httptest.NewRecorder()
	ch.ServeHTTP(rec, httptest.NewRequest("GET", ChallengePath+"tok_123-AB", nil))
	if rec.Code != 404 {
		t.Fatalf("expired token = %d", rec.Code)
	}
}

func TestLegoIssuerConfig(t *testing.T) {
	ch := NewHTTPChallenges(memstore.New())
	if _, err := NewLegoIssuer(Config{DataDir: t.TempDir(), DirectoryURL: "https://acme.example.com/dir", InsecureSkipVerify: true}, fakeKeys{}, ch); err == nil {
		t.Fatal("insecure mode accepted for a remote CA")
	}
	if _, err := NewLegoIssuer(Config{DataDir: t.TempDir(), DirectoryURL: "http://127.0.0.1:14000/dir"}, fakeKeys{}, ch); err == nil {
		t.Fatal("plain http directory accepted")
	}
	if _, err := NewLegoIssuer(Config{DataDir: t.TempDir(), DirectoryURL: PebbleLocal, InsecureSkipVerify: true}, fakeKeys{}, ch); err != nil {
		t.Fatal(err)
	}
}

func TestStorageEndpointSharesGeneratedWildcard(t *testing.T) {
	m, _, _, _, _ := newTestManager(t, true, 0)
	plans := m.plans([]core.Domain{{ID: "s3", Hostname: "s3-shop-production.acme.apps.example.com", StorageEndpoint: true}})
	found := false
	for _, p := range plans {
		if p.name == "*.acme.apps.example.com" && p.dns01 {
			found = true
		}
	}
	if !found {
		t.Fatalf("storage endpoint did not reuse wildcard: %+v", plans)
	}
	customHost := "custom.acme.apps.example.com"
	plans = m.plans([]core.Domain{{ID: "custom", Hostname: customHost, StorageEndpoint: true, StorageCustom: true}})
	found = false
	for _, p := range plans {
		if len(p.domains) == 0 {
			continue
		}
		if p.name != customHost || p.dns01 {
			t.Fatalf("custom endpoint inherited platform DNS credentials: %+v", p)
		}
		found = true
	}
	if !found {
		t.Fatal("custom storage endpoint has no HTTP-01 fallback plan")
	}
}
