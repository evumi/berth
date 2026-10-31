package certs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	aliapi "github.com/go-acme/alidns-20150109/v4/client"
	dnspod "github.com/go-acme/tencentclouddnspod/v20210323"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

func TestCloudflareZonesPaginates(t *testing.T) {
	h := &dnsHTTP{bodies: []string{
		`{"success":true,"result":[{"name":"a.com"},{"name":"b.com"}],"result_info":{"total_pages":2}}`,
		`{"success":true,"result":[{"name":"c.com"}],"result_info":{"total_pages":2}}`,
	}}
	zones, err := cloudflareZones(context.Background(), "tok", &http.Client{Transport: h})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(zones, ",") != "a.com,b.com,c.com" || h.calls != 2 {
		t.Fatalf("zones=%v calls=%d", zones, h.calls)
	}
}

func TestCloudflareZonesCapAndTruncate(t *testing.T) {
	var result []map[string]string
	for i := 0; i < 600; i++ {
		result = append(result, map[string]string{"name": fmt.Sprintf("z%d.com", i)})
	}
	body, err := json.Marshal(map[string]any{"success": true, "result": result, "result_info": map[string]int{"total_pages": 1}})
	if err != nil {
		t.Fatal(err)
	}
	h := &dnsHTTP{body: string(body)}
	zones, err := cloudflareZones(context.Background(), "tok", &http.Client{Transport: h})
	if err != nil {
		t.Fatal(err)
	}
	if len(zones) != maxZones {
		t.Fatalf("zones = %d, want cap %d", len(zones), maxZones)
	}
}

func TestAliDNSZonesPaginates(t *testing.T) {
	cli, err := newSDKClients(DNSCredentials{Kind: "alidns", KeyID: "k", KeySecret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	page1, _ := json.Marshal(aliapi.DescribeDomainsResponseBody{
		TotalCount: common.Int64Ptr(3),
		Domains: &aliapi.DescribeDomainsResponseBodyDomains{Domain: []*aliapi.DescribeDomainsResponseBodyDomainsDomain{
			{DomainName: common.StringPtr("a.com")}, {DomainName: common.StringPtr("b.com")},
		}},
	})
	page2, _ := json.Marshal(aliapi.DescribeDomainsResponseBody{
		TotalCount: common.Int64Ptr(3),
		Domains: &aliapi.DescribeDomainsResponseBodyDomains{Domain: []*aliapi.DescribeDomainsResponseBodyDomainsDomain{
			{DomainName: common.StringPtr("c.com")},
		}},
	})
	h := &dnsHTTP{bodies: []string{string(page1), string(page2)}}
	cli.ali.HttpClient = h
	zones, err := aliDNSZones(context.Background(), cli.ali)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(zones, ",") != "a.com,b.com,c.com" || h.calls != 2 {
		t.Fatalf("zones=%v calls=%d", zones, h.calls)
	}
}

func TestAliDNSZonesCapAndTruncate(t *testing.T) {
	cli, err := newSDKClients(DNSCredentials{Kind: "alidns", KeyID: "k", KeySecret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	domains := make([]*aliapi.DescribeDomainsResponseBodyDomainsDomain, 0, 600)
	for i := 0; i < 600; i++ {
		domains = append(domains, &aliapi.DescribeDomainsResponseBodyDomainsDomain{DomainName: common.StringPtr(fmt.Sprintf("z%d.com", i))})
	}
	body, _ := json.Marshal(aliapi.DescribeDomainsResponseBody{
		TotalCount: common.Int64Ptr(600),
		Domains:    &aliapi.DescribeDomainsResponseBodyDomains{Domain: domains},
	})
	h := &dnsHTTP{body: string(body)}
	cli.ali.HttpClient = h
	zones, err := aliDNSZones(context.Background(), cli.ali)
	if err != nil {
		t.Fatal(err)
	}
	if len(zones) != maxZones {
		t.Fatalf("zones = %d, want cap %d", len(zones), maxZones)
	}
}

func TestDNSPodZonesPaginates(t *testing.T) {
	cli, err := newSDKClients(DNSCredentials{Kind: "tencentcloud", KeyID: "k", KeySecret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	full := make([]*dnspod.DomainListItem, 0, 100)
	for i := 0; i < 100; i++ {
		full = append(full, &dnspod.DomainListItem{Name: common.StringPtr(fmt.Sprintf("z%d.com", i))})
	}
	page1, _ := json.Marshal(map[string]any{"Response": dnspod.DescribeDomainListResponseParams{DomainList: full}})
	page2, _ := json.Marshal(map[string]any{"Response": dnspod.DescribeDomainListResponseParams{DomainList: []*dnspod.DomainListItem{{Name: common.StringPtr("last.com")}}}})
	h := &dnsHTTP{bodies: []string{string(page1), string(page2)}}
	cli.tencent.WithHttpTransport(h)
	zones, err := dnspodZones(context.Background(), cli.tencent)
	if err != nil {
		t.Fatal(err)
	}
	if len(zones) != 101 || zones[100] != "last.com" || h.calls != 2 {
		t.Fatalf("zones = %v (%d) calls=%d", zones, len(zones), h.calls)
	}
}

func TestDNSPodZonesCapAndTruncate(t *testing.T) {
	cli, err := newSDKClients(DNSCredentials{Kind: "tencentcloud", KeyID: "k", KeySecret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	full := make([]*dnspod.DomainListItem, 0, 600)
	for i := 0; i < 600; i++ {
		full = append(full, &dnspod.DomainListItem{Name: common.StringPtr(fmt.Sprintf("z%d.com", i))})
	}
	body, _ := json.Marshal(map[string]any{"Response": dnspod.DescribeDomainListResponseParams{DomainList: full}})
	h := &dnsHTTP{body: string(body)}
	cli.tencent.WithHttpTransport(h)
	zones, err := dnspodZones(context.Background(), cli.tencent)
	if err != nil {
		t.Fatal(err)
	}
	if len(zones) != maxZones {
		t.Fatalf("zones = %d, want cap %d", len(zones), maxZones)
	}
}

// waitProviderZones polls (bounded) until org's provider id has the given Zones (joined by
// comma), or fails the test: refreshZones now runs in the background (projects.go), so a test
// cannot assert on its result the instant the call that scheduled it returns. org "" is the
// platform scope, like everywhere else in this package.
func waitProviderZones(t *testing.T, st *memstore.Store, org, id, want string) store.DNSProvider {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var cfg *store.HTTPSConfig
		if org == "" {
			cfg, _ = st.System().PlatformHTTPS(ctx)
		} else {
			cfg, _ = st.Org(org).OrgHTTPS(ctx)
		}
		for _, p := range cfg.Providers {
			if p.ID == id && strings.Join(p.Zones, ",") == want {
				return p
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("provider %s zones never became %q: %+v", id, want, cfg.Providers)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Save and Test refresh Zones/ZonesAt on success; a fetch failure keeps the existing list.
// refreshZones runs this in the background, so every observation here waits for it instead of
// reading the store the instant Save/Test returns.
func TestSaveAndTestDNSProviderRefreshZones(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := NewWithIssuer(Config{}, st, fakeKeys{}, nil, &fakeIssuer{})
	var mu sync.Mutex
	calls := 0
	m.zones = func(ctx context.Context, c DNSCredentials) ([]string, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return []string{"example.com"}, nil
	}
	id, err := m.SaveDNSProvider(ctx, "org1", "", "DNS", DNSCredentials{Kind: "cloudflare", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	p := waitProviderZones(t, st, "org1", id, "example.com")
	if p.ZonesAt.IsZero() {
		t.Fatalf("ZonesAt not set: %+v", p)
	}
	mu.Lock()
	c := calls
	mu.Unlock()
	if c != 1 {
		t.Fatalf("zones fetched %d times on save, want 1", c)
	}
	// TestDNSProvider's own connectivity check always calls the real provider (no fake
	// transport seam, pre-existing and unrelated to zone fetching), so it is not exercised
	// here; refreshZones itself - the piece TestDNSProvider calls on success - is covered
	// above and by the Manager-level wiring in TestDNSProvider's source.

	// A fetch failure never overwrites the existing list and never fails the caller. There is
	// no positive change to poll for here, so synchronize on the fetch itself having run (a
	// failure never reaches the store write that would otherwise be waited for).
	fetchFailed := make(chan struct{}, 1)
	m.zones = func(ctx context.Context, c DNSCredentials) ([]string, error) {
		fetchFailed <- struct{}{}
		return nil, errors.New("network down")
	}
	if _, err := m.SaveDNSProvider(ctx, "org1", id, "Renamed", DNSCredentials{Kind: "cloudflare"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fetchFailed:
	case <-time.After(2 * time.Second):
		t.Fatal("the failing zone fetch never ran")
	}
	time.Sleep(20 * time.Millisecond) // let refreshZonesNow's log-and-return finish
	cfg, _ := st.Org("org1").OrgHTTPS(ctx)
	if strings.Join(cfg.Providers[0].Zones, ",") != "example.com" {
		t.Fatalf("zone fetch failure overwrote the list: %+v", cfg.Providers[0].Zones)
	}
}

// SaveDNSProvider must return as soon as its own work (validating and writing the provider) is
// done, never waiting on the zone listing API behind it: that call is scheduled in the
// background (refreshZones) instead. A fetcher that blocks until the test releases it proves
// Save does not wait for it; releasing it and then polling the store proves the zones still
// land once it finishes.
func TestSaveDNSProviderDoesNotBlockOnSlowZoneFetch(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := NewWithIssuer(Config{}, st, fakeKeys{}, nil, &fakeIssuer{})
	release := make(chan struct{})
	fetchStarted := make(chan struct{}, 1)
	m.zones = func(ctx context.Context, c DNSCredentials) ([]string, error) {
		fetchStarted <- struct{}{}
		<-release
		return []string{"slow.example.com"}, nil
	}
	saveDone := make(chan string, 1)
	go func() {
		id, err := m.SaveDNSProvider(ctx, "org1", "", "DNS", DNSCredentials{Kind: "cloudflare", Token: "tok"})
		if err != nil {
			t.Error(err)
		}
		saveDone <- id
	}()
	var id string
	select {
	case id = <-saveDone:
		// SaveDNSProvider returned without waiting for the (still-blocked) zone fetch.
	case <-time.After(2 * time.Second):
		t.Fatal("SaveDNSProvider blocked on the zone fetch")
	}
	select {
	case <-fetchStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the zone fetch was never even scheduled")
	}
	close(release)
	waitProviderZones(t, st, "org1", id, "slow.example.com")
}

// A DNS provider that predates zone matching (ZonesAt zero - typically migrated up from
// project scope, but the same gap applies to any provider saved before zone matching existed)
// can never auto-match a certificate request until something happens to call SaveDNSProvider or
// TestDNSProvider on it again. queueMissingZoneRefreshes (run once at Manager startup,
// alongside MergeLegacyProviders) must schedule a refresh for it without waiting for that, in
// both scopes (platform and org), and must leave a provider that already has zones alone.
func TestQueueMissingZoneRefreshes(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := NewWithIssuer(Config{}, st, fakeKeys{}, nil, &fakeIssuer{})
	keys := m.keys.(providerKeys)

	var mu sync.Mutex
	calls := map[string]int{}
	m.zones = func(ctx context.Context, c DNSCredentials) ([]string, error) {
		mu.Lock()
		calls[c.Token]++
		mu.Unlock()
		return []string{c.Token + ".example.com"}, nil
	}

	seal := func(raw []byte, platform bool, org, id string) ([]byte, []byte) {
		if platform {
			c, n, err := m.keys.SealCertKey("dns-provider/platform/"+id, raw)
			if err != nil {
				t.Fatal(err)
			}
			return c, n
		}
		c, n, err := keys.SealOrgSecret(ctx, org, "dns-provider", "org/"+id, raw)
		if err != nil {
			t.Fatal(err)
		}
		return c, n
	}
	rawFor := func(token string) []byte {
		raw, err := json.Marshal(DNSCredentials{Kind: "cloudflare", Token: token})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	const platformID, orgMissingID, orgHasZonesID = "dns_platform1", "dns_org_missing", "dns_org_has"
	cp, np := seal(rawFor("ptok"), true, "", platformID)
	if err := st.System().PutPlatformHTTPS(ctx, &store.HTTPSConfig{Providers: []store.DNSProvider{
		{ID: platformID, Name: "Platform", Kind: "cloudflare", Cipher: cp, Nonce: np, UpdatedAt: time.Now()},
	}}); err != nil {
		t.Fatal(err)
	}
	co, no := seal(rawFor("otok"), false, "org1", orgMissingID)
	co2, no2 := seal(rawFor("already"), false, "org1", orgHasZonesID)
	if err := st.Org("org1").PutOrgHTTPS(ctx, &store.HTTPSConfig{OrgID: "org1", Providers: []store.DNSProvider{
		{ID: orgMissingID, Name: "Missing", Kind: "cloudflare", Cipher: co, Nonce: no, UpdatedAt: time.Now()},
		{ID: orgHasZonesID, Name: "Has", Kind: "cloudflare", Cipher: co2, Nonce: no2, UpdatedAt: time.Now(),
			Zones: []string{"already.example.com"}, ZonesAt: time.Now()},
	}}); err != nil {
		t.Fatal(err)
	}

	if err := m.queueMissingZoneRefreshes(ctx); err != nil {
		t.Fatal(err)
	}

	waitProviderZones(t, st, "", platformID, "ptok.example.com")
	waitProviderZones(t, st, "org1", orgMissingID, "otok.example.com")

	// A provider that already had zones must not be queued again.
	time.Sleep(50 * time.Millisecond) // give a wrongly-queued refresh a chance to run
	mu.Lock()
	n := calls["already"]
	mu.Unlock()
	if n != 0 {
		t.Fatalf("a provider with zones already set was refreshed %d times", n)
	}
}

// A manager built without an explicit zones fetcher (most tests) never reaches the network:
// Save/Test simply skip the zone refresh.
func TestSaveDNSProviderWithoutZoneFetcherIsNoop(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := NewWithIssuer(Config{}, st, fakeKeys{}, nil, &fakeIssuer{})
	if m.zones != nil {
		t.Fatal("NewWithIssuer must not default to the real zone fetcher")
	}
	if _, err := m.SaveDNSProvider(ctx, "org1", "", "DNS", DNSCredentials{Kind: "cloudflare", Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := st.Org("org1").OrgHTTPS(ctx)
	if cfg.Providers[0].Zones != nil {
		t.Fatalf("zones populated without a fetcher: %+v", cfg.Providers[0])
	}
}

func TestMatchProviderZoneSuffix(t *testing.T) {
	cands := []providerRef{
		{id: "p1", zones: []string{"example.com"}},
		{id: "p2", zones: []string{"beta.example.com"}},
	}
	got, err := matchProvider("web.beta.example.com", cands)
	if err != nil || got != "p2" {
		t.Fatalf("got %q err %v, want p2 (longest zone)", got, err)
	}
	got, err = matchProvider("*.other.example.com", cands)
	if err != nil || got != "p1" {
		t.Fatalf("got %q err %v, want p1", got, err)
	}
	if _, err := matchProvider("nothing.example.net", cands); !errors.As(err, new(ErrNoProviderForZone)) {
		t.Fatalf("no match: got %v", err)
	}
	tied := []providerRef{{id: "p1", zones: []string{"example.com"}}, {id: "p2", zones: []string{"example.com"}}}
	var ambiguous ErrAmbiguousProvider
	if _, err := matchProvider("a.example.com", tied); !errors.As(err, &ambiguous) {
		t.Fatalf("tied zones: got %v", err)
	}
	if strings.Join(ambiguous.Candidates, ",") != "p1,p2" {
		t.Fatalf("candidates = %v", ambiguous.Candidates)
	}
	// A longer, unique match is never ambiguous even if a shorter zone is also shared.
	notAmbiguous := []providerRef{{id: "p1", zones: []string{"example.com"}}, {id: "p2", zones: []string{"example.com", "beta.example.com"}}}
	if got, err := matchProvider("a.beta.example.com", notAmbiguous); err != nil || got != "p2" {
		t.Fatalf("got %q err %v, want unique p2", got, err)
	}
}

// RequestCertificates with provider == "" matches each name to its zone; names can land on
// different providers in one call, and a shared platform provider participates too (subject
// to the same owned-name check as an explicit shared provider).
func TestRequestCertificatesAutoMatchesProvider(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := NewWithIssuer(Config{BaseDomain: "apps.example.com"}, st, fakeKeys{}, nil, &fakeIssuer{})
	orgProvider, err := m.SaveDNSProvider(ctx, "org1", "", "Org", DNSCredentials{Kind: "cloudflare", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	m.zones = func(ctx context.Context, c DNSCredentials) ([]string, error) { return []string{"example.com"}, nil }
	if _, err := m.SaveDNSProvider(ctx, "org1", orgProvider, "Org", DNSCredentials{}); err != nil {
		t.Fatal(err)
	}
	// refreshZones runs in the background: wait for the zone list to actually land before
	// relying on it for the zone-matching assertions below.
	waitProviderZones(t, st, "org1", orgProvider, "example.com")
	platformProvider, err := m.SaveDNSProvider(ctx, "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "ptok"})
	if err != nil {
		t.Fatal(err)
	}
	m.zones = func(ctx context.Context, c DNSCredentials) ([]string, error) {
		return []string{"shared.example.net"}, nil
	}
	if _, err := m.SaveDNSProvider(ctx, "", platformProvider, "Platform", DNSCredentials{}); err != nil {
		t.Fatal(err)
	}
	waitProviderZones(t, st, "", platformProvider, "shared.example.net")
	if err := m.SetProviderShares(ctx, platformProvider, []string{"org1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Org("org1").CreateDomain(ctx, &core.Domain{ID: "d", ServiceID: "s", EnvironmentID: "e", Hostname: "api.shared.example.net"}); err != nil {
		t.Fatal(err)
	}
	if err := m.RequestCertificates(ctx, "org1", "", []string{"web.example.com", "api.shared.example.net"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := st.Org("org1").OrgHTTPS(ctx)
	byName := map[string]string{}
	for _, r := range cfg.Requests {
		byName[r.Name] = r.ProviderID
	}
	if byName["web.example.com"] != orgProvider || byName["api.shared.example.net"] != platformProvider {
		t.Fatalf("requests = %+v", cfg.Requests)
	}
	// An unowned name cannot auto-match to the shared provider's zone.
	if err := m.RequestCertificates(ctx, "org1", "", []string{"unowned.shared.example.net"}); err == nil {
		t.Fatal("unowned name matched to shared provider")
	}
	// No candidate manages this zone.
	if err := m.RequestCertificates(ctx, "org1", "", []string{"nothing.example.org"}); err == nil {
		t.Fatal("no_provider_for_zone not returned")
	}
}
