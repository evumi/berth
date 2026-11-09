package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// domainDNSWriter is how the certificate manager reaches UpdateDomainDNS (not on store.OrgStore).
type domainDNSWriter interface {
	UpdateDomainDNS(ctx context.Context, id string, st *core.DomainDNS) error
}

func dnsWriter(t *testing.T, db *DB, org string) domainDNSWriter {
	t.Helper()
	w, ok := db.Org(org).(domainDNSWriter)
	if !ok {
		t.Fatal("org store does not implement UpdateDomainDNS")
	}
	return w
}

func sampleDNS() *core.DomainDNS {
	at := time.Date(2026, 11, 9, 8, 30, 0, 123456789, time.UTC)
	return &core.DomainDNS{
		Status: core.DomainDNSInvalid, Reason: "mismatch", Message: "app.customer.net points to 198.51.100.7, not to Berth.",
		Apex:      false,
		Expected:  []core.DomainDNSRecord{{Type: "CNAME", Name: "app", Value: "ingress.berth.test"}, {Type: "A", Name: "app", Value: "203.0.113.1", Node: "entry"}},
		Found:     []core.DomainDNSRecord{{Type: "A", Name: "app", Value: "198.51.100.7"}},
		Warnings:  []core.DomainDNSWarning{{Code: "aaaa_lookup_failed", Message: "The AAAA lookup failed."}},
		CheckedAt: at, NextCheckAt: at.Add(20 * time.Second),
	}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	must(t, err)
	return string(b)
}

func TestDomainDNSRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "round", 1)
	os := db.Org(g.org.ID)
	want := sampleDNS()
	d := &core.Domain{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Hostname: "App.Customer.net", CertStatus: "waiting_dns", DNS: want}
	must(t, os.CreateDomain(ctx, d))

	byID := func(ds []core.Domain) *core.Domain {
		for i := range ds {
			if ds[i].ID == d.ID {
				return &ds[i]
			}
		}
		t.Fatalf("domain %s missing", d.ID)
		return nil
	}
	ds, err := os.Domains(ctx, g.service.ID, "")
	must(t, err)
	all, err := db.System().AllDomains(ctx)
	must(t, err)
	for name, got := range map[string]*core.Domain{"Domains": byID(ds), "AllDomains": byID(all)} {
		if got.DNS == nil || jsonOf(t, got.DNS) != jsonOf(t, want) {
			t.Fatalf("%s: dns %+v, want %+v", name, got.DNS, want)
		}
		if got.CertStatus != "waiting_dns" || got.Hostname != "app.customer.net" {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	// The fixture's domain was created without DNS state and stays without it.
	if fx := ds[0]; fx.ID == g.domain.ID && fx.DNS != nil {
		t.Fatalf("domain created without dns reads back %+v", fx.DNS)
	}

	// A malformed cached state only loses the cache; the row still loads.
	_, err = db.db.ExecContext(ctx, `UPDATE domains SET dns_state = '{not json' WHERE id = ?`, d.ID)
	must(t, err)
	ds, err = os.Domains(ctx, g.service.ID, "")
	must(t, err)
	if got := byID(ds); got.DNS != nil || got.CertStatus != "waiting_dns" {
		t.Fatalf("malformed dns_state: %+v", got)
	}
}

// The DNS verifier and the certificate sync write disjoint columns of the same row; neither
// may overwrite the other's fields.
func TestDomainDNSAndCertStatusDoNotClobber(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "clobber", 1)
	os := db.Org(g.org.ID)
	w := dnsWriter(t, db, g.org.ID)
	d := &core.Domain{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Hostname: "shop.customer.net", CertStatus: "waiting_dns",
		DNS: &core.DomainDNS{Status: core.DomainDNSVerifying, Expected: []core.DomainDNSRecord{}, Found: []core.DomainDNSRecord{}}}
	must(t, os.CreateDomain(ctx, d))
	load := func() core.Domain {
		t.Helper()
		ds, err := os.Domains(ctx, g.service.ID, g.prod.ID)
		must(t, err)
		for _, x := range ds {
			if x.ID == d.ID {
				return x
			}
		}
		t.Fatal("domain missing")
		return core.Domain{}
	}

	st := sampleDNS()
	must(t, w.UpdateDomainDNS(ctx, d.ID, st))
	// A stale copy of the row (DNS still "verifying") updates the certificate fields only.
	stale := *d
	stale.CertStatus, stale.CertError = "failed", "acme: too many failed authorizations"
	must(t, os.UpdateDomain(ctx, &stale))
	got := load()
	if got.CertStatus != "failed" || got.CertError != stale.CertError {
		t.Fatalf("cert fields not written: %+v", got)
	}
	if got.DNS == nil || jsonOf(t, got.DNS) != jsonOf(t, st) {
		t.Fatalf("UpdateDomain clobbered dns_state: %+v", got.DNS)
	}

	st2 := sampleDNS()
	st2.Status, st2.Reason, st2.Verification = core.DomainDNSValid, "", "direct"
	must(t, w.UpdateDomainDNS(ctx, d.ID, st2))
	got = load()
	if got.CertStatus != "failed" || got.CertError != stale.CertError {
		t.Fatalf("UpdateDomainDNS clobbered cert fields: %+v", got)
	}
	if got.DNS == nil || got.DNS.Status != core.DomainDNSValid || got.DNS.Verification != "direct" {
		t.Fatalf("dns not written: %+v", got.DNS)
	}

	// nil clears the cached state.
	must(t, w.UpdateDomainDNS(ctx, d.ID, nil))
	if got = load(); got.DNS != nil || got.CertStatus != "failed" {
		t.Fatalf("clear: %+v", got)
	}
	if err := w.UpdateDomainDNS(ctx, "dom_missing", st); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing domain: %v", err)
	}
}

func TestDomainDNSCrossTenant(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 111)
	b := buildGraph(t, db, "bravo", 222)
	st := sampleDNS()
	must(t, dnsWriter(t, db, a.org.ID).UpdateDomainDNS(ctx, a.domain.ID, st))
	must(t, db.Org(a.org.ID).UpdateDomain(ctx, &core.Domain{ID: a.domain.ID, CertStatus: "issued"}))

	wb := dnsWriter(t, db, b.org.ID)
	for name, upd := range map[string]*core.DomainDNS{
		"overwrite": {Status: core.DomainDNSValid, Verification: "direct", Message: "hijacked"},
		"clear":     nil,
	} {
		if err := wb.UpdateDomainDNS(ctx, a.domain.ID, upd); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("%s: org B updated org A's domain: %v", name, err)
		}
	}
	// B can still update its own domain.
	must(t, wb.UpdateDomainDNS(ctx, b.domain.ID, &core.DomainDNS{Status: core.DomainDNSNotFound, Reason: "nxdomain"}))

	ds, err := db.Org(a.org.ID).Domains(ctx, a.service.ID, "")
	must(t, err)
	if len(ds) != 1 || ds[0].CertStatus != "issued" || ds[0].DNS == nil || jsonOf(t, ds[0].DNS) != jsonOf(t, st) {
		t.Fatalf("org A's domain changed: %+v", ds)
	}
	bs, err := db.Org(b.org.ID).Domains(ctx, b.service.ID, "")
	must(t, err)
	if len(bs) != 1 || bs[0].DNS == nil || bs[0].DNS.Status != core.DomainDNSNotFound {
		t.Fatalf("org B's own domain: %+v", bs)
	}
}

// 0074 adds domains.dns_state to existing rows: every domain survives with no DNS state and
// unchanged certificate fields, so issued certificates keep serving and nothing is re-ordered
// by the upgrade itself.
func TestDomainDNSStateMigrationKeepsExistingDomains(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := Open(path)
	must(t, err)
	g := buildGraph(t, db, "upgrade", 1)
	os := db.Org(g.org.ID)
	issued := &core.Domain{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Hostname: "issued.customer.net"}
	waiting := &core.Domain{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Hostname: "waiting.customer.net"}
	failed := &core.Domain{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Hostname: "failed.customer.net"}
	gen := &core.Domain{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Hostname: "web-production.upgrade.berth.test", Generated: true}
	for _, d := range []*core.Domain{issued, waiting, failed, gen} {
		must(t, os.CreateDomain(ctx, d))
	}
	must(t, os.UpdateDomain(ctx, &core.Domain{ID: issued.ID, CertStatus: "issued"}))
	must(t, os.UpdateDomain(ctx, &core.Domain{ID: waiting.ID, CertStatus: "waiting_dns", CertError: "Waiting for the first DNS check."}))
	must(t, os.UpdateDomain(ctx, &core.Domain{ID: failed.ID, CertStatus: "failed", CertError: "acme: urn:ietf:params:acme:error:unauthorized"}))
	must(t, os.UpdateDomain(ctx, &core.Domain{ID: gen.ID, CertStatus: "issued"}))

	// Back to the schema before 0074, then write one more row the way an old panel did.
	_, err = db.db.ExecContext(ctx, `ALTER TABLE domains DROP COLUMN dns_state`)
	must(t, err)
	_, err = db.db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = '0074_domain_dns_state'`)
	must(t, err)
	_, err = db.db.ExecContext(ctx, `INSERT INTO domains(id, org_id, service_id, environment_id, hostname, generated, cert_status, cert_error, created_at, storage_bucket, storage_endpoint, storage_custom)
		VALUES ('dom_oldgen', ?, ?, ?, 'web-pr-7.upgrade.berth.test', 1, 'pending', '', ?, '', 0, 0)`, g.org.ID, g.service.ID, g.preview.ID, time.Now().UnixNano())
	must(t, err)
	type certFields struct {
		hostname, status, certErr string
		generated                 bool
	}
	snapshot := func() map[string]certFields {
		rows, err := db.db.QueryContext(ctx, `SELECT id, hostname, cert_status, cert_error, generated FROM domains`)
		must(t, err)
		defer rows.Close()
		out := map[string]certFields{}
		for rows.Next() {
			var id string
			var f certFields
			must(t, rows.Scan(&id, &f.hostname, &f.status, &f.certErr, &f.generated))
			out[id] = f
		}
		must(t, rows.Err())
		return out
	}
	before := snapshot()
	if len(before) != 6 { // fixture domain + 4 + the old panel's row
		t.Fatalf("old schema rows: %+v", before)
	}
	must(t, db.Close())

	db, err = Open(path)
	must(t, err)
	t.Cleanup(func() { db.Close() })
	var applied int
	must(t, db.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = '0074_domain_dns_state'`).Scan(&applied))
	if applied != 1 {
		t.Fatal("0074 not recorded")
	}
	if after := snapshot(); !reflect.DeepEqual(after, before) {
		t.Fatalf("rows changed:\nbefore %+v\nafter  %+v", before, after)
	}
	all, err := db.System().AllDomains(ctx)
	must(t, err)
	if len(all) != len(before) {
		t.Fatalf("AllDomains = %d rows, want %d", len(all), len(before))
	}
	for _, d := range all {
		b := before[d.ID]
		if d.DNS != nil {
			t.Errorf("%s: dns %+v after upgrade, want nil", d.Hostname, d.DNS)
		}
		if d.CertStatus != b.status || d.CertError != b.certErr || d.Generated != b.generated || d.Hostname != b.hostname {
			t.Errorf("%s: %+v, was %+v", d.ID, d, b)
		}
	}
	// The upgraded rows take DNS state like new ones.
	must(t, dnsWriter(t, db, g.org.ID).UpdateDomainDNS(ctx, waiting.ID, &core.DomainDNS{Status: core.DomainDNSValid}))
	ds, err := db.Org(g.org.ID).Domains(ctx, g.service.ID, g.prod.ID)
	must(t, err)
	for _, d := range ds {
		if d.ID == waiting.ID && (d.DNS == nil || d.DNS.Status != core.DomainDNSValid || d.CertStatus != "waiting_dns") {
			t.Fatalf("upgraded row: %+v", d)
		}
	}
}
