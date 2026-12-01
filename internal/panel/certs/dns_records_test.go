package certs

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"sync"
	"testing"

	aliapi "github.com/go-acme/alidns-20150109/v4/client"
	dnspod "github.com/go-acme/tencentclouddnspod/v20210323"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// fakeProviderRecords is an in-memory providerRecords, for exercising scopedRecords and
// Manager-level reconciliation without any network or cloud SDK involved.
type fakeProviderRecords struct {
	mu      sync.Mutex
	records map[string]string // full name -> ip
	calls   []string
	fail    map[string]error // name -> error returned by its next call
}

func (f *fakeProviderRecords) upsertA(_ context.Context, _, name, ip string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "upsert:"+name)
	if err := f.fail[name]; err != nil {
		return err
	}
	f.records[name] = ip
	return nil
}
func (f *fakeProviderRecords) deleteA(_ context.Context, _, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "delete:"+name)
	if err := f.fail[name]; err != nil {
		return err
	}
	delete(f.records, name)
	return nil
}
func (f *fakeProviderRecords) listA(context.Context, string) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.records))
	maps.Copy(out, f.records)
	return out, nil
}

func TestScopedRecordsNameGuard(t *testing.T) {
	fake := &fakeProviderRecords{records: map[string]string{}}
	s := &scopedRecords{base: "example.com", zone: "example.com", api: fake}
	ctx := context.Background()

	for _, bad := range []string{
		"example.com",            // the suffix itself, no label
		"db.example.com",         // the suffix itself
		"a.b.db.example.com",     // two levels
		"shop.db.other.com",      // wrong base domain
		"UP_PER.db.example.com",  // label out of [a-z0-9-]
		"shop.other.example.com", // not under db.<base>
	} {
		if err := s.UpsertA(ctx, bad, "1.2.3.4"); !errors.As(err, new(ErrRecordNameOutOfScope)) {
			t.Errorf("UpsertA(%q) = %v, want ErrRecordNameOutOfScope", bad, err)
		}
		if err := s.DeleteA(ctx, bad); !errors.As(err, new(ErrRecordNameOutOfScope)) {
			t.Errorf("DeleteA(%q) = %v, want ErrRecordNameOutOfScope", bad, err)
		}
	}
	if _, err := s.ListA(ctx, "other.example.com"); !errors.As(err, new(ErrRecordNameOutOfScope)) {
		t.Fatalf("ListA with wrong suffix = %v", err)
	}

	if err := s.UpsertA(ctx, "Shop.DB.Example.Com", "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	if ip := fake.records["shop.db.example.com"]; ip != "1.2.3.4" {
		t.Fatalf("upsert not lowercased/delegated: %+v", fake.records)
	}
	if err := s.UpsertA(ctx, "shop.db.example.com", "not-an-ip"); err == nil {
		t.Fatal("non-IPv4 value accepted")
	}
	if err := s.UpsertA(ctx, "shop.db.example.com", "::1"); err == nil {
		t.Fatal("IPv6 value accepted")
	}
	if err := s.DeleteA(ctx, "shop.db.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.records["shop.db.example.com"]; ok {
		t.Fatal("delete did not reach the provider")
	}
}

// ListA returns only records exactly one label under the suffix: a deeper record and the
// suffix's own apex record are both excluded.
func TestScopedRecordsListAFiltersOneLevel(t *testing.T) {
	fake := &fakeProviderRecords{records: map[string]string{
		"shop.db.example.com":      "1.1.1.1",
		"deep.shop.db.example.com": "2.2.2.2", // two levels: excluded
		"db.example.com":           "3.3.3.3", // the suffix itself: excluded
		"unrelated.example.com":    "4.4.4.4", // outside db.<base> entirely: excluded
		"widgets.db.example.com":   "5.5.5.5",
	}}
	s := &scopedRecords{base: "example.com", zone: "example.com", api: fake}
	got, err := s.ListA(context.Background(), "db.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["shop.db.example.com"] != "1.1.1.1" || got["widgets.db.example.com"] != "5.5.5.5" {
		t.Fatalf("ListA = %+v", got)
	}
}

// AliDNS and DNSPod A records: create (no existing record), then update (existing record,
// different value, skip if unchanged), then delete, via the real cloud SDK clients with a
// faked HTTP transport.
func TestSDKARecordsUpsertUpdateDeleteList(t *testing.T) {
	for _, kind := range []string{"alidns", "tencentcloud"} {
		t.Run(kind, func(t *testing.T) {
			cli, err := newSDKClients(DNSCredentials{Kind: kind, KeyID: "k", KeySecret: "s"})
			if err != nil {
				t.Fatal(err)
			}
			h := &dnsHTTP{}
			if kind == "alidns" {
				cli.ali.HttpClient = h
			} else {
				cli.tencent.WithHttpTransport(h)
			}
			ctx := context.Background()
			name := "shop.db.example.com"
			zone := "example.com"

			// No existing record: findA sees none, upsertA creates.
			if kind == "alidns" {
				empty, _ := json.Marshal(aliapi.DescribeDomainRecordsResponseBody{DomainRecords: &aliapi.DescribeDomainRecordsResponseBodyDomainRecords{}})
				created, _ := json.Marshal(aliapi.AddDomainRecordResponseBody{RecordId: new("rec1")})
				h.bodies = []string{string(empty), string(created)}
			} else {
				empty, _ := json.Marshal(map[string]any{"Response": dnspod.DescribeRecordListResponseParams{}})
				created, _ := json.Marshal(map[string]any{"Response": dnspod.CreateRecordResponseParams{RecordId: common.Uint64Ptr(1)}})
				h.bodies = []string{string(empty), string(created)}
			}
			if err := cli.upsertA(ctx, zone, name, "1.2.3.4"); err != nil {
				t.Fatalf("create: %v", err)
			}
			if h.calls != 2 {
				t.Fatalf("create calls = %d, want 2 (find, add)", h.calls)
			}

			// Existing record with a different value: findA sees it, upsertA updates.
			h.calls = 0
			if kind == "alidns" {
				existing, _ := json.Marshal(aliapi.DescribeDomainRecordsResponseBody{DomainRecords: &aliapi.DescribeDomainRecordsResponseBodyDomainRecords{
					Record: []*aliapi.DescribeDomainRecordsResponseBodyDomainRecordsRecord{{RecordId: new("rec1"), RR: new("shop.db"), Type: new("A"), Value: new("1.2.3.4")}},
				}})
				updated, _ := json.Marshal(aliapi.UpdateDomainRecordResponseBody{RecordId: new("rec1")})
				h.bodies = []string{string(existing), string(updated)}
			} else {
				existing, _ := json.Marshal(map[string]any{"Response": dnspod.DescribeRecordListResponseParams{RecordList: []*dnspod.RecordListItem{{RecordId: common.Uint64Ptr(1), Name: new("shop.db"), Type: new("A"), Value: new("1.2.3.4")}}}})
				modified, _ := json.Marshal(map[string]any{"Response": dnspod.ModifyRecordResponseParams{RecordId: common.Uint64Ptr(1)}})
				h.bodies = []string{string(existing), string(modified)}
			}
			if err := cli.upsertA(ctx, zone, name, "5.6.7.8"); err != nil {
				t.Fatalf("update: %v", err)
			}
			if h.calls != 2 {
				t.Fatalf("update calls = %d, want 2 (find, update)", h.calls)
			}

			// Existing record with the same value: no write call at all.
			h.calls = 0
			if kind == "alidns" {
				existing, _ := json.Marshal(aliapi.DescribeDomainRecordsResponseBody{DomainRecords: &aliapi.DescribeDomainRecordsResponseBodyDomainRecords{
					Record: []*aliapi.DescribeDomainRecordsResponseBodyDomainRecordsRecord{{RecordId: new("rec1"), RR: new("shop.db"), Type: new("A"), Value: new("5.6.7.8")}},
				}})
				h.bodies = []string{string(existing)}
			} else {
				existing, _ := json.Marshal(map[string]any{"Response": dnspod.DescribeRecordListResponseParams{RecordList: []*dnspod.RecordListItem{{RecordId: common.Uint64Ptr(1), Name: new("shop.db"), Type: new("A"), Value: new("5.6.7.8")}}}})
				h.bodies = []string{string(existing)}
			}
			if err := cli.upsertA(ctx, zone, name, "5.6.7.8"); err != nil {
				t.Fatalf("idempotent upsert: %v", err)
			}
			if h.calls != 1 {
				t.Fatalf("idempotent upsert calls = %d, want 1 (find only)", h.calls)
			}

			// Delete reuses the generic remove() the TXT cleanup uses.
			h.calls = 0
			if kind == "alidns" {
				existing, _ := json.Marshal(aliapi.DescribeDomainRecordsResponseBody{DomainRecords: &aliapi.DescribeDomainRecordsResponseBodyDomainRecords{
					Record: []*aliapi.DescribeDomainRecordsResponseBodyDomainRecordsRecord{{RecordId: new("rec1"), RR: new("shop.db"), Type: new("A"), Value: new("5.6.7.8")}},
				}})
				h.bodies = []string{string(existing), `{"RequestId":"x"}`}
			} else {
				existing, _ := json.Marshal(map[string]any{"Response": dnspod.DescribeRecordListResponseParams{RecordList: []*dnspod.RecordListItem{{RecordId: common.Uint64Ptr(1), Name: new("shop.db"), Type: new("A"), Value: new("5.6.7.8")}}}})
				h.bodies = []string{string(existing), `{"Response":{"RequestId":"x"}}`}
			}
			if err := cli.deleteA(ctx, zone, name); err != nil {
				t.Fatalf("delete: %v", err)
			}
			if h.calls != 2 {
				t.Fatalf("delete calls = %d, want 2 (find, remove)", h.calls)
			}

			// List reconstructs full names from the zone-relative RR/Subdomain, "@" == apex.
			h.calls = 0
			if kind == "alidns" {
				page, _ := json.Marshal(aliapi.DescribeDomainRecordsResponseBody{DomainRecords: &aliapi.DescribeDomainRecordsResponseBodyDomainRecords{
					Record: []*aliapi.DescribeDomainRecordsResponseBodyDomainRecordsRecord{
						{RR: new("shop.db"), Type: new("A"), Value: new("5.6.7.8")},
						{RR: new("@"), Type: new("A"), Value: new("9.9.9.9")},
						{RR: new("txt-only"), Type: new("TXT"), Value: new("ignored")},
					},
				}})
				h.bodies = []string{string(page)}
			} else {
				page, _ := json.Marshal(map[string]any{"Response": dnspod.DescribeRecordListResponseParams{RecordList: []*dnspod.RecordListItem{
					{Name: new("shop.db"), Type: new("A"), Value: new("5.6.7.8")},
					{Name: new("@"), Type: new("A"), Value: new("9.9.9.9")},
					{Name: new("txt-only"), Type: new("TXT"), Value: new("ignored")},
				}}})
				h.bodies = []string{string(page)}
			}
			got, err := cli.listA(ctx, zone)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if got["shop.db.example.com"] != "5.6.7.8" || got["example.com"] != "9.9.9.9" || len(got) != 2 {
				t.Fatalf("list = %+v", got)
			}
		})
	}
}

// Cloudflare REST: zone id lookup is cached; upsert finds no record then POSTs, update finds
// one and PATCHes, delete removes every matched id, list paginates and lowercases names.
func TestCFRecordsUpsertUpdateDeleteList(t *testing.T) {
	ctx := context.Background()
	h := &dnsHTTP{}
	c := &cfRecords{token: "tok", hc: &http.Client{Transport: h}}

	h.bodies = []string{
		`{"success":true,"result":[{"id":"zone1"}]}`, // zoneID
		`{"success":true,"result":[]}`,               // findA: none
		`{"success":true,"result":[{"id":"rec1"}]}`,  // create
	}
	if err := c.upsertA(ctx, "example.com", "shop.db.example.com", "1.2.3.4"); err != nil {
		t.Fatalf("create: %v", err)
	}
	if h.calls != 3 {
		t.Fatalf("create calls = %d, want 3", h.calls)
	}

	// zoneID is now cached: only findA + the write.
	h.calls = 0
	h.bodies = []string{
		`{"success":true,"result":[{"id":"rec1"}]}`, // findA: existing
		`{"success":true,"result":[{"id":"rec1"}]}`, // update
	}
	if err := c.upsertA(ctx, "example.com", "shop.db.example.com", "5.6.7.8"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if h.calls != 2 {
		t.Fatalf("update calls = %d, want 2 (cached zone id)", h.calls)
	}

	h.calls = 0
	h.bodies = []string{
		`{"success":true,"result":[{"id":"rec1"}]}`, // findA
		`{"success":true,"result":[]}`,              // delete
	}
	if err := c.deleteA(ctx, "example.com", "shop.db.example.com"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if h.calls != 2 {
		t.Fatalf("delete calls = %d, want 2 (find, delete)", h.calls)
	}
	// A refused delete is an error, not a silently kept record.
	h.calls = 0
	h.bodies = []string{
		`{"success":true,"result":[{"id":"rec1"}]}`,
		`{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`,
	}
	if err := c.deleteA(ctx, "example.com", "shop.db.example.com"); err == nil {
		t.Fatal("a refused delete reported success")
	}

	h.calls = 0
	h.bodies = []string{
		`{"success":true,"result":[{"name":"Shop.DB.Example.Com","content":"5.6.7.8"}],"result_info":{"total_pages":2}}`,
		`{"success":true,"result":[{"name":"widgets.db.example.com","content":"9.9.9.9"}],"result_info":{"total_pages":2}}`,
	}
	got, err := c.listA(ctx, "example.com")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if got["shop.db.example.com"] != "5.6.7.8" || got["widgets.db.example.com"] != "9.9.9.9" || len(got) != 2 {
		t.Fatalf("list = %+v", got)
	}
}

// PlatformDNSRecords resolves the default provider's zone list, picking the longest zone that
// covers db.<BaseDomain>; it fails closed with the right error at each precondition.
func TestPlatformDNSRecordsWiring(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := NewWithIssuer(Config{}, st, fakeKeys{}, nil, &fakeIssuer{})
	if _, err := m.PlatformDNSRecords(ctx); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("no BaseDomain: got %v", err)
	}
	m.cfg.BaseDomain = "apps.example.com"
	if _, err := m.PlatformDNSRecords(ctx); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("no default provider: got %v", err)
	}
	provider, err := m.SaveDNSProvider(ctx, "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetPlatformDNSProvider(ctx, provider); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PlatformDNSRecords(ctx); err == nil {
		t.Fatal("provider has no zones: expected an error")
	}
	setZones(t, st, provider, []string{"example.com", "apps.example.com"})
	m.newRecords = func(DNSCredentials) (providerRecords, error) {
		return &fakeProviderRecords{records: map[string]string{}}, nil
	}
	recs, err := m.PlatformDNSRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sr, ok := recs.(*scopedRecords)
	if !ok || sr.zone != "apps.example.com" {
		t.Fatalf("resolved zone = %+v, want the longer apps.example.com", sr)
	}
}

func setZones(t *testing.T, st *memstore.Store, providerID string, zones []string) {
	t.Helper()
	cfg, err := st.System().PlatformHTTPS(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == providerID {
			cfg.Providers[i].Zones = zones
		}
	}
	if err := st.System().PutPlatformHTTPS(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
}

// reconcileDBRecords (called at the end of every Sync) upserts missing/changed records,
// deletes stale ones, caps at 20 writes per call, and keeps going when one write fails.
// DBRecordsWanted == nil is a true no-op (never even opens the provider).
func TestReconcileDBRecords(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := NewWithIssuer(Config{}, st, fakeKeys{}, &countRoutes{}, &fakeIssuer{})
	if err := m.Sync(ctx); err != nil { // DBRecordsWanted is nil: must not touch anything.
		t.Fatal(err)
	}

	m.cfg.BaseDomain = "apps.example.com"
	provider, err := m.SaveDNSProvider(ctx, "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetPlatformDNSProvider(ctx, provider); err != nil {
		t.Fatal(err)
	}
	setZones(t, st, provider, []string{"apps.example.com"})
	fake := &fakeProviderRecords{records: map[string]string{
		"a.db.apps.example.com":     "1.1.1.1", // matches wanted: no write
		"stale.db.apps.example.com": "9.9.9.9", // not wanted: deleted
	}, fail: map[string]error{}}
	m.newRecords = func(DNSCredentials) (providerRecords, error) { return fake, nil }

	wanted := map[string]string{
		"a.db.apps.example.com": "1.1.1.1",
		"b.db.apps.example.com": "2.2.2.2", // new: upserted
	}
	m.cfg.DBRecordsWanted = func(context.Context) (map[string]string, error) { return wanted, nil }
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.records["b.db.apps.example.com"] != "2.2.2.2" {
		t.Fatalf("missing record not upserted: %+v", fake.records)
	}
	if _, ok := fake.records["stale.db.apps.example.com"]; ok {
		t.Fatalf("stale record not deleted: %+v", fake.records)
	}
	if ip := fake.records["a.db.apps.example.com"]; ip != "1.1.1.1" {
		t.Fatalf("unchanged record touched: %+v", fake.records)
	}
	unchangedCalls := 0
	for _, c := range fake.calls {
		if c == "upsert:a.db.apps.example.com" {
			unchangedCalls++
		}
	}
	if unchangedCalls != 0 {
		t.Fatalf("an already-correct record was written: %v", fake.calls)
	}

	// A write failure is logged, not fatal, and does not stop the rest.
	fake.calls = nil
	fake.fail["b.db.apps.example.com"] = errors.New("provider down")
	wanted["c.db.apps.example.com"] = "3.3.3.3"
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.records["c.db.apps.example.com"] != "3.3.3.3" {
		t.Fatalf("a failing write stopped the rest of the batch: %+v calls=%v", fake.records, fake.calls)
	}

	// The 20-writes-per-call cap: build a batch of 30 changes and confirm only 20 land.
	delete(fake.fail, "b.db.apps.example.com")
	big := map[string]string{}
	for i := range 30 {
		big[sprintfName(i)] = "4.4.4.4"
	}
	m.cfg.DBRecordsWanted = func(context.Context) (map[string]string, error) { return big, nil }
	fake.records = map[string]string{}
	fake.calls = nil
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.records) != 20 {
		t.Fatalf("writes this round = %d, want the 20-per-call cap", len(fake.records))
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fake.records) != 30 {
		t.Fatalf("remaining writes did not catch up on the next sync: %d", len(fake.records))
	}
}

func sprintfName(i int) string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	return string(letters[i%len(letters)]) + string(letters[(i/len(letters))%len(letters)]) + ".db.apps.example.com"
}

func TestReconcileTCPRecords(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	m := NewWithIssuer(Config{BaseDomain: "apps.example.com"}, st, fakeKeys{}, &countRoutes{}, &fakeIssuer{})
	provider, err := m.SaveDNSProvider(ctx, "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetPlatformDNSProvider(ctx, provider); err != nil {
		t.Fatal(err)
	}
	setZones(t, st, provider, []string{"apps.example.com"})
	fake := &fakeProviderRecords{records: map[string]string{
		"stale.tcp.apps.example.com": "9.9.9.9",
		"keep.db.apps.example.com":   "8.8.8.8", // db namespace must not be touched by TCP reconcile
	}, fail: map[string]error{}}
	m.newRecords = func(DNSCredentials) (providerRecords, error) { return fake, nil }

	wanted := map[string]string{
		"acme-mc.tcp.apps.example.com": "203.0.113.10",
	}
	m.cfg.TCPRecordsWanted = func(context.Context) (map[string]string, error) { return wanted, nil }
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if fake.records["acme-mc.tcp.apps.example.com"] != "203.0.113.10" {
		t.Fatalf("tcp record not upserted: %+v", fake.records)
	}
	if _, exists := fake.records["stale.tcp.apps.example.com"]; exists {
		t.Fatalf("stale tcp record not deleted: %+v", fake.records)
	}
	if fake.records["keep.db.apps.example.com"] != "8.8.8.8" {
		t.Fatalf("db record touched by tcp reconcile: %+v", fake.records)
	}
	// CheckGeneratedName refuses tcp.<base>.
	if _, err := CheckGeneratedName("apps.example.com", "acme-mc.tcp.apps.example.com"); err == nil {
		t.Fatal("CheckGeneratedName should reject *.tcp.<base>")
	}
}
