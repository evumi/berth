package certs

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// credIssuer records which DNS credentials each DNS-01 order used.
type credIssuer struct {
	*fakeIssuer
	mu   sync.Mutex
	used []string // name|token or key secret
}

func (c *credIssuer) ObtainDNS(ctx context.Context, names []string, creds DNSCredentials) ([]byte, []byte, error) {
	c.mu.Lock()
	c.used = append(c.used, names[0]+"|"+creds.Token+creds.KeySecret)
	c.mu.Unlock()
	return c.fakeIssuer.Obtain(ctx, names, true)
}

func (c *credIssuer) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	u := c.used
	c.used = nil
	return u
}

const switchName = "*.everdock.apps.example.com"

// switchFixture is a platform with an old and a new DNS provider and one wildcard issued
// through the old one, which is also the default.
type switchFixture struct {
	m          *Manager
	st         *memstore.Store
	iss        *credIssuer
	now        *time.Time
	oldP, newP string
	reqID      string
}

func newSwitchFixture(t *testing.T) *switchFixture {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	p := &core.Project{ID: "p", Slug: "app", Name: "App"}
	env, err := st.Org("org").CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Org("org").CreateService(ctx, &core.Service{ID: "s", ProjectID: p.ID}); err != nil {
		t.Fatal(err)
	}
	if err = st.Org("org").CreateDomain(ctx, &core.Domain{ID: "d", ServiceID: "s", EnvironmentID: env.ID, Generated: true, Hostname: "web.everdock.apps.example.com"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f := &switchFixture{st: st, now: &now}
	clk := func() time.Time { return *f.now }
	f.iss = &credIssuer{fakeIssuer: &fakeIssuer{now: clk, validity: 90 * 24 * time.Hour, fail: map[string]error{}}}
	f.m = NewWithIssuer(Config{BaseDomain: "apps.example.com", Now: clk}, st, fakeKeys{}, &failingRoutes{}, f.iss)
	if f.oldP, err = f.m.SaveDNSProvider(ctx, "", "", "dnspod", DNSCredentials{Kind: "tencentcloud", KeyID: "id", KeySecret: "OLD"}); err != nil {
		t.Fatal(err)
	}
	if f.newP, err = f.m.SaveDNSProvider(ctx, "", "", "cloudflare", DNSCredentials{Kind: "cloudflare", Token: "NEW"}); err != nil {
		t.Fatal(err)
	}
	if err = f.m.SetPlatformDNSProvider(ctx, f.oldP); err != nil {
		t.Fatal(err)
	}
	if err = f.m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	r := f.request(t)
	if r.Status != "issued" || r.ProviderID != f.oldP {
		t.Fatalf("setup: %+v", r)
	}
	f.reqID = r.ID
	f.iss.take()
	return f
}

func (f *switchFixture) config(t *testing.T) *store.HTTPSConfig {
	t.Helper()
	c, err := f.st.System().PlatformHTTPS(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *switchFixture) request(t *testing.T) store.CertificateRequest {
	t.Helper()
	c := f.config(t)
	if len(c.Requests) != 1 || c.Requests[0].Name != switchName {
		t.Fatalf("requests: %+v", c.Requests)
	}
	return c.Requests[0]
}

// renew moves past RenewAfter and reports the credentials the renewal used.
func (f *switchFixture) renew(t *testing.T) []string {
	t.Helper()
	*f.now = f.now.Add(61 * 24 * time.Hour)
	if err := f.m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	return f.iss.take()
}

// Changing the default provider alone leaves an issued certificate on the old one, and the
// batch request refuses to move it: the state SetCertificateProvider exists for.
func TestSwitchingDefaultProviderKeepsIssuedCertificateOnOldProvider(t *testing.T) {
	ctx := context.Background()
	f := newSwitchFixture(t)
	if err := f.m.SetPlatformDNSProvider(ctx, f.newP); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RequestCertificates(ctx, "", f.newP, []string{switchName}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("batch rebind of an issued certificate = %v, want conflict", err)
	}
	if used := f.renew(t); !slices.Equal(used, []string{switchName + "|OLD"}) {
		t.Fatalf("renewal credentials = %v, want the old provider", used)
	}
}

func TestSetCertificateProvider(t *testing.T) {
	ctx := context.Background()
	f := newSwitchFixture(t)

	for name, tc := range map[string]struct {
		id, provider string
		want         error
	}{
		"unknown certificate": {"crtproj_missing", f.newP, core.ErrNotFound},
		"unknown provider":    {f.reqID, "dns_missing", core.ErrNotFound},
		"empty provider":      {f.reqID, "", core.ErrInvalid},
	} {
		if err := f.m.SetCertificateProvider(ctx, "", tc.id, tc.provider); !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v, want %v", name, err, tc.want)
		}
	}
	// Another scope's request id is not found, and the platform's is untouched.
	if err := f.m.SetCertificateProvider(ctx, "org", f.reqID, f.newP); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-scope rebind = %v, want not found", err)
	}
	if r := f.request(t); r.ProviderID != f.oldP {
		t.Fatalf("rejected calls changed the request: %+v", r)
	}

	// An order in flight keeps its credentials.
	if err := f.m.requestState(ctx, "", f.reqID, "issuing", "", time.Time{}, false); err != nil {
		t.Fatal(err)
	}
	if err := f.m.SetCertificateProvider(ctx, "", f.reqID, f.newP); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("rebind while issuing = %v, want conflict", err)
	}
	if err := f.m.requestState(ctx, "", f.reqID, "issued", "", time.Time{}, false); err != nil {
		t.Fatal(err)
	}

	// The issued certificate keeps serving without a new order; its renewal uses the new provider.
	if err := f.m.SetCertificateProvider(ctx, "", f.reqID, f.newP); err != nil {
		t.Fatal(err)
	}
	if r := f.request(t); r.ProviderID != f.newP || r.Status != "issued" {
		t.Fatalf("after rebind: %+v", r)
	}
	if err := f.m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if used := f.iss.take(); len(used) != 0 {
		t.Fatalf("rebind ordered a certificate early: %v", used)
	}
	if used := f.renew(t); !slices.Equal(used, []string{switchName + "|NEW"}) {
		t.Fatalf("renewal credentials = %v, want the new provider", used)
	}
}

// A renewal that already failed on the old provider is retried at once on the new one,
// without waiting out the backoff.
func TestSetCertificateProviderRequeuesFailedRenewal(t *testing.T) {
	ctx := context.Background()
	f := newSwitchFixture(t)
	f.iss.fail[switchName] = errors.New("TXT record not visible")
	f.renew(t)
	if r := f.request(t); r.Status != "failed" {
		t.Fatalf("renewal should have failed: %+v", r)
	}
	delete(f.iss.fail, switchName)
	if err := f.m.SetCertificateProvider(ctx, "", f.reqID, f.newP); err != nil {
		t.Fatal(err)
	}
	if r := f.request(t); r.Status != "pending" || r.Error != "" || !r.RetryAt.IsZero() {
		t.Fatalf("after rebind: %+v", r)
	}
	if err := f.m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if used := f.iss.take(); !slices.Equal(used, []string{switchName + "|NEW"}) {
		t.Fatalf("retry credentials = %v, want the new provider", used)
	}
	if r := f.request(t); r.Status != "issued" {
		t.Fatalf("after retry: %+v", r)
	}
}

func TestDeleteDNSProvider(t *testing.T) {
	ctx := context.Background()
	f := newSwitchFixture(t)

	var inUse ErrProviderInUse
	if _, err := f.m.DeleteDNSProvider(ctx, "", f.oldP, ""); !errors.As(err, &inUse) || inUse.Certificates != 1 || !inUse.Default || inUse.Shared {
		t.Fatalf("delete in use = %v (%+v)", err, inUse)
	}
	if _, err := f.m.DeleteDNSProvider(ctx, "", f.oldP, f.oldP); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("replace with itself = %v", err)
	}
	if _, err := f.m.DeleteDNSProvider(ctx, "", f.oldP, "dns_missing"); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("unknown replacement = %v", err)
	}
	if _, err := f.m.DeleteDNSProvider(ctx, "", "dns_missing", ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown provider = %v", err)
	}
	// An organization cannot delete a platform provider, shared to it or not.
	if err := f.m.SetProviderShares(ctx, f.oldP, []string{"org"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.DeleteDNSProvider(ctx, "org", f.oldP, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("org deleting a platform provider = %v", err)
	}
	if c := f.config(t); len(c.Providers) != 2 || c.DefaultProviderID != f.oldP || c.Requests[0].ProviderID != f.oldP {
		t.Fatalf("rejected deletes changed the config: %+v", c)
	}

	moved, err := f.m.DeleteDNSProvider(ctx, "", f.oldP, f.newP)
	if err != nil || moved != 1 {
		t.Fatalf("delete with replacement = %d, %v", moved, err)
	}
	c := f.config(t)
	if len(c.Providers) != 1 || c.Providers[0].ID != f.newP || c.DefaultProviderID != f.newP {
		t.Fatalf("after delete: %+v", c)
	}
	if r := c.Requests[0]; r.ProviderID != f.newP || r.Status != "issued" {
		t.Fatalf("request after delete: %+v", r)
	}
	if _, err = f.m.providerCredentials(ctx, "", f.oldP); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("deleted provider still resolves: %v", err)
	}
	if used := f.renew(t); !slices.Equal(used, []string{switchName + "|NEW"}) {
		t.Fatalf("renewal credentials = %v, want the replacement", used)
	}

	// The last provider is not in use by anything else's choice: still blocked by its request.
	if _, err = f.m.DeleteDNSProvider(ctx, "", f.newP, ""); !errors.As(err, &inUse) {
		t.Fatalf("delete last provider in use = %v", err)
	}
}

// An unused provider needs no replacement.
func TestDeleteUnusedDNSProvider(t *testing.T) {
	ctx := context.Background()
	f := newSwitchFixture(t)
	if moved, err := f.m.DeleteDNSProvider(ctx, "", f.newP, ""); err != nil || moved != 0 {
		t.Fatalf("delete unused = %d, %v", moved, err)
	}
	if c := f.config(t); len(c.Providers) != 1 || c.Providers[0].ID != f.oldP || c.DefaultProviderID != f.oldP {
		t.Fatalf("after delete: %+v", c)
	}
}

// A platform provider that an organization's certificate renews through cannot be deleted,
// with or without a replacement: the organization's request would lose its credentials.
func TestDeleteSharedDNSProviderInUseByOrg(t *testing.T) {
	ctx := context.Background()
	f := newSwitchFixture(t)
	if err := f.m.SetProviderShares(ctx, f.newP, []string{"org"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Org("org").CreateDomain(ctx, &core.Domain{ID: "custom", ServiceID: "s", EnvironmentID: "e", Hostname: "custom.example.net"}); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RequestCertificates(ctx, "org", f.newP, []string{"custom.example.net"}); err != nil {
		t.Fatal(err)
	}
	var inUse ErrProviderInUse
	for _, replacement := range []string{"", f.oldP} {
		if _, err := f.m.DeleteDNSProvider(ctx, "", f.newP, replacement); !errors.As(err, &inUse) || !inUse.Shared {
			t.Fatalf("delete shared in use (replacement %q) = %v", replacement, err)
		}
	}
	if c := f.config(t); len(c.Providers) != 2 {
		t.Fatalf("shared provider deleted: %+v", c.Providers)
	}

	// The organization moves its certificate to a provider of its own; then the platform may delete.
	own, err := f.m.SaveDNSProvider(ctx, "org", "", "own", DNSCredentials{Kind: "cloudflare", Token: "ORG"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := f.st.Org("org").OrgHTTPS(ctx)
	if err = f.m.SetCertificateProvider(ctx, "org", cfg.Requests[0].ID, own); err != nil {
		t.Fatal(err)
	}
	if _, err = f.m.DeleteDNSProvider(ctx, "", f.newP, ""); err != nil {
		t.Fatalf("delete after the organization moved away: %v", err)
	}
}

// Moving an organization's certificate onto a shared platform provider follows the same
// ownership rule as a new request.
func TestSetCertificateProviderSharedNeedsOwnedName(t *testing.T) {
	ctx := context.Background()
	f := newSwitchFixture(t)
	own, err := f.m.SaveDNSProvider(ctx, "org", "", "own", DNSCredentials{Kind: "cloudflare", Token: "ORG"})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.m.RequestCertificates(ctx, "org", own, []string{"unowned.example.net"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := f.st.Org("org").OrgHTTPS(ctx)
	id := cfg.Requests[0].ID
	// Not shared: the platform provider does not exist for this organization.
	if err = f.m.SetCertificateProvider(ctx, "org", id, f.newP); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("rebind to an unshared platform provider = %v", err)
	}
	if err = f.m.SetProviderShares(ctx, f.newP, []string{"org"}); err != nil {
		t.Fatal(err)
	}
	var notOwned ErrSharedNameNotOwned
	if err = f.m.SetCertificateProvider(ctx, "org", id, f.newP); !errors.As(err, &notOwned) {
		t.Fatalf("rebind an unowned name to a shared provider = %v", err)
	}
	if err = f.st.Org("org").CreateDomain(ctx, &core.Domain{ID: "u", ServiceID: "s", EnvironmentID: "e", Hostname: "unowned.example.net"}); err != nil {
		t.Fatal(err)
	}
	if err = f.m.SetCertificateProvider(ctx, "org", id, f.newP); err != nil {
		t.Fatalf("rebind an owned name to a shared provider: %v", err)
	}
}

// Deleting an organization's provider with a shared platform provider as the replacement
// moves only names the organization owns, and nothing when one of them is not.
func TestDeleteDNSProviderWithSharedReplacement(t *testing.T) {
	ctx := context.Background()
	f := newSwitchFixture(t)
	own, err := f.m.SaveDNSProvider(ctx, "org", "", "own", DNSCredentials{Kind: "cloudflare", Token: "ORG"})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.m.SetProviderShares(ctx, f.newP, []string{"org"}); err != nil {
		t.Fatal(err)
	}
	if err = f.st.Org("org").CreateDomain(ctx, &core.Domain{ID: "a", ServiceID: "s", EnvironmentID: "e", Hostname: "a.example.net"}); err != nil {
		t.Fatal(err)
	}
	if err = f.m.RequestCertificates(ctx, "org", own, []string{"a.example.net", "b.example.net"}); err != nil {
		t.Fatal(err)
	}
	var notOwned ErrSharedNameNotOwned
	if _, err = f.m.DeleteDNSProvider(ctx, "org", own, f.newP); !errors.As(err, &notOwned) || notOwned.Name != "b.example.net" {
		t.Fatalf("delete with an unowned name = %v", err)
	}
	cfg, _ := f.st.Org("org").OrgHTTPS(ctx)
	if len(cfg.Providers) != 1 || cfg.Requests[0].ProviderID != own || cfg.Requests[1].ProviderID != own {
		t.Fatalf("a refused delete changed the config: %+v", cfg)
	}
	if err = f.st.Org("org").CreateDomain(ctx, &core.Domain{ID: "b", ServiceID: "s", EnvironmentID: "e", Hostname: "b.example.net"}); err != nil {
		t.Fatal(err)
	}
	if moved, err := f.m.DeleteDNSProvider(ctx, "org", own, f.newP); err != nil || moved != 2 {
		t.Fatalf("delete with owned names = %d, %v", moved, err)
	}
	cfg, _ = f.st.Org("org").OrgHTTPS(ctx)
	if len(cfg.Providers) != 0 || cfg.Requests[0].ProviderID != f.newP || cfg.Requests[1].ProviderID != f.newP {
		t.Fatalf("after delete: %+v", cfg)
	}
}
