package certs

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// fakeZoneRecords is a provider's records, shared by every client built for it.
type fakeZoneRecords struct {
	mu      sync.Mutex
	next    int
	records map[string][]typedRecord // zone|name -> records
	denied  error                    // returned by every call when set
	calls   []string                 // "list name", "create name TYPE value", "delete id"
	creds   []string                 // the token or key secret each client was built with
}

func (f *fakeZoneRecords) client(c DNSCredentials) (recordAPI, error) {
	f.mu.Lock()
	f.creds = append(f.creds, c.Token+c.KeySecret)
	f.mu.Unlock()
	return fakeRecordClient{f}, nil
}

func (f *fakeZoneRecords) put(zone, name, typ, value string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := fmt.Sprintf("rec%d", f.next)
	f.records[zone+"|"+name] = append(f.records[zone+"|"+name], typedRecord{id: id, typ: typ, value: value})
	return id
}

func (f *fakeZoneRecords) at(zone, name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.records[zone+"|"+name] {
		out = append(out, r.typ+" "+r.value)
	}
	sort.Strings(out)
	return out
}

func (f *fakeZoneRecords) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

func (f *fakeZoneRecords) writes() int {
	n := 0
	for _, c := range f.takeCalls() {
		if !strings.HasPrefix(c, "list ") {
			n++
		}
	}
	return n
}

type fakeRecordClient struct{ f *fakeZoneRecords }

func (c fakeRecordClient) recordsAt(_ context.Context, zone, name string) ([]typedRecord, error) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.calls = append(c.f.calls, "list "+name)
	if c.f.denied != nil {
		return nil, c.f.denied
	}
	return slices.Clone(c.f.records[zone+"|"+name]), nil
}

func (c fakeRecordClient) createRecord(_ context.Context, zone, name, typ, value string) (string, error) {
	c.f.mu.Lock()
	c.f.calls = append(c.f.calls, "create "+name+" "+typ+" "+value)
	denied := c.f.denied
	c.f.mu.Unlock()
	if denied != nil {
		return "", denied
	}
	return c.f.put(zone, name, typ, value), nil
}

func (c fakeRecordClient) deleteRecord(_ context.Context, zone, id string) error {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.calls = append(c.f.calls, "delete "+id)
	if c.f.denied != nil {
		return c.f.denied
	}
	for k, rs := range c.f.records {
		c.f.records[k] = slices.DeleteFunc(rs, func(r typedRecord) bool { return r.id == id })
	}
	return nil
}

type customDNSWorld struct {
	t    *testing.T
	ctx  context.Context
	st   *memstore.Store
	m    *Manager
	f    *fakeZoneRecords
	now  *time.Time
	prov string
}

func newCustomDNSWorld(t *testing.T) *customDNSWorld {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	w := &customDNSWorld{t: t, ctx: ctx, st: memstore.New(), now: &now, f: &fakeZoneRecords{records: map[string][]typedRecord{}}}
	clk := func() time.Time { return *w.now }
	iss := &fakeIssuer{now: clk, validity: 90 * 24 * time.Hour, fail: map[string]error{}}
	w.m = NewWithIssuer(Config{Now: clk}, w.st, fakeKeys{}, &failingRoutes{}, iss)
	w.m.checker = &DomainDNSChecker{ExtraAddresses: []string{"203.0.113.10", "2001:db8::10"}}
	w.m.customRecords = w.f.client
	var err error
	if w.prov, err = w.m.SaveDNSProvider(ctx, "org1", "", "CF main", DNSCredentials{Kind: "cloudflare", Token: "org1-token"}); err != nil {
		t.Fatal(err)
	}
	w.setZones("org1", w.prov, "example.com")
	return w
}

func (w *customDNSWorld) setZones(org, id string, zones ...string) {
	w.t.Helper()
	if err := w.m.mutateHTTPS(w.ctx, org, func(c *store.HTTPSConfig) error {
		for i := range c.Providers {
			if c.Providers[i].ID == id {
				c.Providers[i].Zones = zones
				return nil
			}
		}
		return core.ErrNotFound
	}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *customDNSWorld) addDomain(org, id, host string) core.Domain {
	w.t.Helper()
	d := &core.Domain{ID: id, ServiceID: "svc_" + org, EnvironmentID: "env", Hostname: host}
	if err := w.st.Org(org).CreateDomain(w.ctx, d); err != nil {
		w.t.Fatal(err)
	}
	return w.domain(org, id)
}

func (w *customDNSWorld) domain(org, id string) core.Domain {
	w.t.Helper()
	ds, err := w.st.Org(org).Domains(w.ctx, "svc_"+org, "")
	if err != nil {
		w.t.Fatal(err)
	}
	for _, d := range ds {
		if d.ID == id {
			return d
		}
	}
	w.t.Fatalf("domain %s not found", id)
	return core.Domain{}
}

func (w *customDNSWorld) state(org, id string) *core.DomainDNSAuto {
	w.t.Helper()
	st := w.domain(org, id).DNSAuto
	if st == nil {
		w.t.Fatalf("domain %s has no dns_auto", id)
	}
	return st
}

func (w *customDNSWorld) sync() {
	w.t.Helper()
	if err := w.m.SyncCustomDNS(w.ctx); err != nil {
		w.t.Fatal(err)
	}
}

func (w *customDNSWorld) owned(org string) []string {
	w.t.Helper()
	rs, err := w.st.Org(org).OwnedDNSRecords(w.ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, r := range rs {
		out = append(out, r.Hostname+" "+r.Type+" "+r.Value)
	}
	sort.Strings(out)
	return out
}

func TestCustomDNSCreatesAndKeepsRecords(t *testing.T) {
	w := newCustomDNSWorld(t)
	w.addDomain("org1", "dom1", "app.example.com")
	w.sync()

	want := []string{"A 203.0.113.10", "AAAA 2001:db8::10"}
	if got := w.f.at("example.com", "app.example.com"); !slices.Equal(got, want) {
		t.Fatalf("records at the provider: %v", got)
	}
	if got := w.owned("org1"); len(got) != 2 {
		t.Fatalf("owned records: %v", got)
	}
	st := w.state("org1", "dom1")
	if st.Status != core.DNSAutoCreated || st.ProviderID != w.prov || st.ProviderName != "CF main" || st.ProviderKind != "cloudflare" || st.Zone != "example.com" || len(st.Records) != 2 {
		t.Fatalf("state: %+v", st)
	}
	if !slices.Equal(w.f.creds, []string{"org1-token"}) {
		t.Fatalf("credentials used: %v", w.f.creds)
	}
	w.f.takeCalls()

	// Nothing changed: no provider call until the records are due to be read back.
	w.sync()
	if c := w.f.takeCalls(); len(c) != 0 {
		t.Fatalf("calls without a change: %v", c)
	}
	*w.now = w.now.Add(customDNSVerify + time.Second)
	w.sync()
	if c := w.f.takeCalls(); !slices.Equal(c, []string{"list app.example.com"}) {
		t.Fatalf("verification calls: %v", c)
	}

	// The ingress address changes: the new record is added before the old one goes.
	w.m.checker.ExtraAddresses = []string{"203.0.113.20", "2001:db8::10"}
	*w.now = w.now.Add(customDNSVerify + time.Second)
	w.sync()
	calls := w.f.takeCalls()
	if len(calls) != 3 || !strings.HasPrefix(calls[1], "create app.example.com A 203.0.113.20") || !strings.HasPrefix(calls[2], "delete ") {
		t.Fatalf("calls for a changed address: %v", calls)
	}
	if got := w.f.at("example.com", "app.example.com"); !slices.Equal(got, []string{"A 203.0.113.20", "AAAA 2001:db8::10"}) {
		t.Fatalf("records after the change: %v", got)
	}
	if got := w.owned("org1"); !slices.Equal(got, []string{"app.example.com A 203.0.113.20", "app.example.com AAAA 2001:db8::10"}) {
		t.Fatalf("owned after the change: %v", got)
	}
}

func TestCustomDNSWritesTheCNAMETarget(t *testing.T) {
	w := newCustomDNSWorld(t)
	w.m.checker.CNAMETarget = "edge.berth.example.net."
	w.addDomain("org1", "dom1", "app.example.com")
	w.sync()
	if got := w.f.at("example.com", "app.example.com"); !slices.Equal(got, []string{"CNAME edge.berth.example.net"}) {
		t.Fatalf("records: %v", got)
	}
	// The apex cannot be a CNAME: addresses there.
	w.addDomain("org1", "dom2", "example.com")
	w.sync()
	if got := w.f.at("example.com", "example.com"); !slices.Equal(got, []string{"A 203.0.113.10", "AAAA 2001:db8::10"}) {
		t.Fatalf("apex records: %v", got)
	}
}

// Records someone else made are never touched.
func TestCustomDNSLeavesOtherRecordsAlone(t *testing.T) {
	w := newCustomDNSWorld(t)
	w.f.put("example.com", "right.example.com", "A", "203.0.113.10")
	w.f.put("example.com", "right.example.com", "AAAA", "2001:db8::10")
	w.f.put("example.com", "other.example.com", "CNAME", "elsewhere.example.org")
	w.addDomain("org1", "right", "right.example.com")
	w.addDomain("org1", "other", "other.example.com")
	w.sync()

	if st := w.state("org1", "right"); st.Status != core.DNSAutoExisting || len(st.Records) != 2 {
		t.Fatalf("matching records: %+v", st)
	}
	st := w.state("org1", "other")
	if st.Status != core.DNSAutoConflict || len(st.Conflicts) != 1 || st.Conflicts[0].Value != "elsewhere.example.org" {
		t.Fatalf("conflicting record: %+v", st)
	}
	if got := w.f.at("example.com", "other.example.com"); !slices.Equal(got, []string{"CNAME elsewhere.example.org"}) {
		t.Fatalf("a foreign record was changed: %v", got)
	}
	if w.owned("org1") != nil {
		t.Fatalf("owned: %v", w.owned("org1"))
	}

	// Deleting the existing domain does not delete records Berth did not create.
	if err := w.st.Org("org1").DeleteDomain(w.ctx, "right"); err != nil {
		t.Fatal(err)
	}
	w.sync()
	if got := w.f.at("example.com", "right.example.com"); len(got) != 2 {
		t.Fatalf("records someone else made were deleted: %v", got)
	}

	// The conflicting record removed by hand: a Retry writes Berth's.
	w.f.mu.Lock()
	w.f.records["example.com|other.example.com"] = nil
	w.f.mu.Unlock()
	st, err := w.m.SetDomainDNSAuto(w.ctx, w.domain("org1", "other"), true)
	if err != nil || st.Status != core.DNSAutoCreated {
		t.Fatalf("retry after the conflict: %+v %v", st, err)
	}
}

func TestCustomDNSPermissionDenied(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		reason string
	}{
		{"edit", ErrDNSDenied{Kind: "cloudflare"}, "edit"},
		{"zone", fmt.Errorf("lookup: %w", ErrDNSDenied{Kind: "cloudflare", Zone: true}), "zone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCustomDNSWorld(t)
			w.f.denied = tc.err
			w.addDomain("org1", "dom1", "app.example.com")
			w.sync()
			st := w.state("org1", "dom1")
			if st.Status != core.DNSAutoNoPermission || st.Reason != tc.reason || st.ProviderName != "CF main" || st.Zone != "example.com" {
				t.Fatalf("state: %+v", st)
			}
			if strings.Contains(st.Message, "org1-token") {
				t.Fatal("the message holds the credential")
			}
			w.f.takeCalls()

			// Held: the provider is not asked again every minute.
			*w.now = w.now.Add(customDNSInterval)
			w.sync()
			if c := w.f.takeCalls(); len(c) != 0 {
				t.Fatalf("calls during the hold: %v", c)
			}
			// Fixed and retried by a member: written at once.
			w.f.denied = nil
			st, err := w.m.SetDomainDNSAuto(w.ctx, w.domain("org1", "dom1"), true)
			if err != nil || st.Status != core.DNSAutoCreated || st.Reason != "" {
				t.Fatalf("retry: %+v %v", st, err)
			}
		})
	}
}

func TestCustomDNSFailureIsRetried(t *testing.T) {
	w := newCustomDNSWorld(t)
	w.f.denied = errors.New("Cloudflare request failed (HTTP 500)")
	w.addDomain("org1", "dom1", "app.example.com")
	w.sync()
	if st := w.state("org1", "dom1"); st.Status != core.DNSAutoFailed || st.Message == "" {
		t.Fatalf("state: %+v", st)
	}
	w.f.denied = nil
	*w.now = w.now.Add(customDNSRetry + time.Second)
	w.sync()
	if st := w.state("org1", "dom1"); st.Status != core.DNSAutoCreated {
		t.Fatalf("after the retry: %+v", st)
	}
}

func TestCustomDNSOffAndDelete(t *testing.T) {
	w := newCustomDNSWorld(t)
	d := w.addDomain("org1", "dom1", "app.example.com")
	w.sync()
	w.f.takeCalls()

	st, err := w.m.SetDomainDNSAuto(w.ctx, d, false)
	if err != nil || st.Status != core.DNSAutoOff || !st.Off {
		t.Fatalf("off: %+v %v", st, err)
	}
	if got := w.f.at("example.com", "app.example.com"); len(got) != 0 || w.owned("org1") != nil {
		t.Fatalf("records after off: %v, owned %v", got, w.owned("org1"))
	}
	// Passes leave a domain that is off alone.
	*w.now = w.now.Add(time.Hour)
	w.sync()
	if got := w.f.at("example.com", "app.example.com"); len(got) != 0 || w.state("org1", "dom1").Status != core.DNSAutoOff {
		t.Fatalf("a pass wrote records for a domain that is off: %v", got)
	}

	// On again, then the domain is deleted: its records go with it.
	if st, err := w.m.SetDomainDNSAuto(w.ctx, w.domain("org1", "dom1"), true); err != nil || st.Status != core.DNSAutoCreated || st.Off {
		t.Fatalf("on: %+v %v", st, err)
	}
	if err := w.st.Org("org1").DeleteDomain(w.ctx, "dom1"); err != nil {
		t.Fatal(err)
	}
	w.sync()
	if got := w.f.at("example.com", "app.example.com"); len(got) != 0 || w.owned("org1") != nil {
		t.Fatalf("records after the domain was deleted: %v, owned %v", got, w.owned("org1"))
	}
}

// A record of Berth's that someone deleted by hand is written again.
func TestCustomDNSRecreatesARecordDeletedByHand(t *testing.T) {
	w := newCustomDNSWorld(t)
	w.addDomain("org1", "dom1", "app.example.com")
	w.sync()
	w.f.mu.Lock()
	w.f.records["example.com|app.example.com"] = w.f.records["example.com|app.example.com"][1:]
	w.f.mu.Unlock()
	*w.now = w.now.Add(customDNSVerify + time.Second)
	w.sync()
	if got := w.f.at("example.com", "app.example.com"); len(got) != 2 {
		t.Fatalf("records: %v", got)
	}
	if got := w.owned("org1"); len(got) != 2 {
		t.Fatalf("owned: %v", got)
	}
}

// Another organization's domains never use this organization's provider, nor a platform
// provider shared into it.
func TestCustomDNSOrganizationsAreSeparate(t *testing.T) {
	w := newCustomDNSWorld(t)
	shared, err := w.m.SaveDNSProvider(w.ctx, "", "", "Platform", DNSCredentials{Kind: "cloudflare", Token: "platform-token"})
	if err != nil {
		t.Fatal(err)
	}
	w.setZones("", shared, "example.com", "example.org")
	if err := w.m.SetProviderShares(w.ctx, shared, []string{"org2"}); err != nil {
		t.Fatal(err)
	}
	w.addDomain("org2", "dom2", "shop.example.com")
	w.addDomain("org2", "dom3", "shop.example.org")
	// Two of org1's providers with the same zone: nothing is written.
	twin, err := w.m.SaveDNSProvider(w.ctx, "org1", "", "CF twin", DNSCredentials{Kind: "cloudflare", Token: "twin-token"})
	if err != nil {
		t.Fatal(err)
	}
	w.setZones("org1", twin, "example.com")
	w.addDomain("org1", "dom1", "app.example.com")
	w.sync()

	for _, id := range []string{"dom2", "dom3"} {
		if st := w.state("org2", id); st.Status != core.DNSAutoNoProvider || st.ProviderID != "" {
			t.Fatalf("%s: %+v", id, st)
		}
	}
	if st := w.state("org1", "dom1"); st.Status != core.DNSAutoAmbiguous {
		t.Fatalf("dom1: %+v", st)
	}
	if len(w.f.creds) != 0 || len(w.f.takeCalls()) != 0 {
		t.Fatalf("a provider was used: %v", w.f.creds)
	}
	// SetDomainDNSAuto takes a domain loaded through its own organization; a domain of another
	// organization is not found there.
	other := w.domain("org2", "dom2")
	other.OrgID = "org1"
	if _, err := w.m.SetDomainDNSAuto(w.ctx, other, true); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org toggle = %v", err)
	}
}

// A domain moved to another provider (its zone now on another account): Berth's records at
// the old provider are deleted once the new ones are written.
func TestCustomDNSMovesToAnotherProvider(t *testing.T) {
	w := newCustomDNSWorld(t)
	w.addDomain("org1", "dom1", "app.example.com")
	w.sync()
	moved, err := w.m.SaveDNSProvider(w.ctx, "org1", "", "CF new", DNSCredentials{Kind: "cloudflare", Token: "new-token"})
	if err != nil {
		t.Fatal(err)
	}
	w.setZones("org1", moved, "app.example.com") // a longer zone wins
	w.sync()
	st := w.state("org1", "dom1")
	if st.Status != core.DNSAutoCreated || st.ProviderID != moved || st.Zone != "app.example.com" {
		t.Fatalf("state: %+v", st)
	}
	if got := w.f.at("example.com", "app.example.com"); len(got) != 0 {
		t.Fatalf("records left at the old provider: %v", got)
	}
	if got := w.f.at("app.example.com", "app.example.com"); len(got) != 2 {
		t.Fatalf("records at the new provider: %v", got)
	}
}

// A pass writes at most customDNSWrites records; the rest follow on the next pass.
func TestCustomDNSWriteBudget(t *testing.T) {
	w := newCustomDNSWorld(t)
	for i := range 20 {
		w.addDomain("org1", fmt.Sprintf("dom%02d", i), fmt.Sprintf("app%02d.example.com", i))
	}
	w.sync()
	if n := w.f.writes(); n > customDNSWrites {
		t.Fatalf("first pass wrote %d records", n)
	}
	for range 3 {
		w.sync()
	}
	if got := w.owned("org1"); len(got) != 40 {
		t.Fatalf("owned after the following passes: %d", len(got))
	}
}

// Records someone else made that the DNS check accepts are fine, even in another form than
// Berth would write (an A record where Berth would write the CNAME).
func TestCustomDNSAcceptsAnyValidManualForm(t *testing.T) {
	w := newCustomDNSWorld(t)
	w.m.checker.CNAMETarget = "edge.berth.example.net"
	w.f.put("example.com", "app.example.com", "A", "203.0.113.10")
	w.addDomain("org1", "dom1", "app.example.com")
	w.sync()
	st := w.state("org1", "dom1")
	if st.Status != core.DNSAutoExisting || len(st.Records) != 1 || st.Records[0].Value != "203.0.113.10" {
		t.Fatalf("state: %+v", st)
	}
	// An address that is not an ingress is a conflict.
	w.f.put("example.com", "other.example.com", "A", "198.51.100.7")
	w.addDomain("org1", "dom2", "other.example.com")
	w.sync()
	if st := w.state("org1", "dom2"); st.Status != core.DNSAutoConflict {
		t.Fatalf("foreign address: %+v", st)
	}
}

// Turning automatic records off says which of Berth's records stay when the provider refuses
// to delete them.
func TestCustomDNSOffReportsRecordsLeftBehind(t *testing.T) {
	w := newCustomDNSWorld(t)
	w.addDomain("org1", "dom1", "app.example.com")
	w.sync()
	w.f.denied = ErrDNSDenied{Kind: "cloudflare"}
	st, err := w.m.SetDomainDNSAuto(w.ctx, w.domain("org1", "dom1"), false)
	if err != nil || st.Status != core.DNSAutoOff || !strings.Contains(st.Message, "2 DNS record(s)") {
		t.Fatalf("off: %+v %v", st, err)
	}
	if w.owned("org1") != nil {
		t.Fatalf("rows of records that cannot be deleted are kept: %v", w.owned("org1"))
	}
	// Nothing is retried for them afterwards.
	w.f.takeCalls()
	*w.now = w.now.Add(time.Hour)
	w.sync()
	if c := w.f.takeCalls(); len(c) != 0 {
		t.Fatalf("calls after the records were given up: %v", c)
	}
}

// Without any ingress address, the failure is stored once per retry period, not every pass.
func TestCustomDNSNoIngressIsHeld(t *testing.T) {
	w := newCustomDNSWorld(t)
	w.m.checker.ExtraAddresses = nil
	w.addDomain("org1", "dom1", "app.example.com")
	w.sync()
	first := w.state("org1", "dom1")
	if first.Status != core.DNSAutoFailed {
		t.Fatalf("state: %+v", first)
	}
	*w.now = w.now.Add(customDNSInterval)
	w.sync()
	if st := w.state("org1", "dom1"); !st.UpdatedAt.Equal(first.UpdatedAt) {
		t.Fatalf("the failure was rewritten within its hold: %v -> %v", first.UpdatedAt, st.UpdatedAt)
	}
	// Ingress appears: written after the hold.
	w.m.checker.ExtraAddresses = []string{"203.0.113.10"}
	*w.now = w.now.Add(customDNSRetry)
	w.sync()
	if st := w.state("org1", "dom1"); st.Status != core.DNSAutoCreated {
		t.Fatalf("after ingress appeared: %+v", st)
	}
}
