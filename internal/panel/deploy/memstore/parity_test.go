package memstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// Behaviour the sqlite store has and tests built on memstore rely on: Auto regions read as
// [], the list is not shared with the caller, and only UpdateDomainDNS writes a domain's DNS
// state (a stale copy written back by the certificate sync keeps it), scoped to the org.
func TestServiceRegionsAndDomainDNSParity(t *testing.T) {
	ctx := context.Background()
	s := New()
	for _, org := range []string{"org1", "org2"} {
		if err := s.System().CreateOrg(ctx, &core.Org{ID: org}, "usr", nil); err != nil {
			t.Fatal(err)
		}
	}
	os := s.Org("org1")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj1"})
	if err != nil {
		t.Fatal(err)
	}
	sv := &core.Service{ProjectID: "prj1", Name: "web"}
	if err := os.CreateService(ctx, sv); err != nil {
		t.Fatal(err)
	}
	got, err := os.Service(ctx, sv.ID)
	if err != nil || got.DeploymentRegions == nil || len(got.DeploymentRegions) != 0 {
		t.Fatalf("auto regions %#v, %v", got.DeploymentRegions, err)
	}
	if ls, _ := os.Services(ctx, "prj1"); len(ls) != 1 || ls[0].DeploymentRegions == nil {
		t.Fatalf("listed %+v", ls)
	}
	regions := []string{"hk"}
	got.DeploymentRegions = regions
	if err := os.UpdateService(ctx, got); err != nil {
		t.Fatal(err)
	}
	regions[0] = "changed"
	if got, _ = os.Service(ctx, sv.ID); got.DeploymentRegions[0] != "hk" {
		t.Fatalf("stored list shared with the caller: %v", got.DeploymentRegions)
	}
	got.DeploymentRegions[0] = "changed"
	if again, _ := os.Service(ctx, sv.ID); again.DeploymentRegions[0] != "hk" {
		t.Fatalf("returned list shared with the store: %v", again.DeploymentRegions)
	}

	d := &core.Domain{ServiceID: sv.ID, EnvironmentID: env.ID, Hostname: "shop.example.org"}
	if err := os.CreateDomain(ctx, d); err != nil {
		t.Fatal(err)
	}
	type dnsWriter interface {
		UpdateDomainDNS(context.Context, string, *core.DomainDNS) error
	}
	w1, ok := os.(dnsWriter)
	w2, ok2 := s.Org("org2").(dnsWriter)
	if !ok || !ok2 {
		t.Fatal("no UpdateDomainDNS: the certificate verifier's state is never stored")
	}
	stale := *d
	if err := w1.UpdateDomainDNS(ctx, d.ID, &core.DomainDNS{Status: core.DomainDNSValid}); err != nil {
		t.Fatal(err)
	}
	stale.CertStatus = "issued"
	if err := os.UpdateDomain(ctx, &stale); err != nil {
		t.Fatal(err)
	}
	ds, _ := os.Domains(ctx, sv.ID, "")
	if len(ds) != 1 || ds[0].DNS == nil || ds[0].DNS.Status != core.DomainDNSValid || ds[0].CertStatus != "issued" {
		t.Fatalf("domain %+v", ds)
	}
	if err := w2.UpdateDomainDNS(ctx, d.ID, &core.DomainDNS{Status: core.DomainDNSInvalid}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org's domain: %v", err)
	}
}

// The automatic DNS record state and the owned-record list behave as the sqlite store's do.
func TestDomainDNSAutoAndOwnedRecords(t *testing.T) {
	ctx := context.Background()
	s := New()
	for _, org := range []string{"org1", "org2"} {
		if err := s.System().CreateOrg(ctx, &core.Org{ID: org}, "usr", nil); err != nil {
			t.Fatal(err)
		}
	}
	os, other := s.Org("org1"), s.Org("org2")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj1"})
	if err != nil {
		t.Fatal(err)
	}
	sv := &core.Service{ProjectID: "prj1", Name: "web"}
	if err := os.CreateService(ctx, sv); err != nil {
		t.Fatal(err)
	}
	d := &core.Domain{ID: "dom1", ServiceID: sv.ID, EnvironmentID: env.ID, Hostname: "a.example.com",
		DNSAuto: &core.DomainDNSAuto{Status: core.DNSAutoPending}}
	if err := os.CreateDomain(ctx, d); err != nil {
		t.Fatal(err)
	}
	d.DNSAuto.Status = "mutated" // the store holds its own copy
	load := func() core.Domain {
		ds, _ := os.Domains(ctx, sv.ID, "")
		if len(ds) != 1 {
			t.Fatalf("domains %+v", ds)
		}
		return ds[0]
	}
	if got := load(); got.DNSAuto == nil || got.DNSAuto.Status != core.DNSAutoPending {
		t.Fatalf("created %+v", got.DNSAuto)
	}
	stale := *d // a copy that never saw dns_auto
	stale.DNSAuto, stale.CertStatus = nil, "active"
	if err := os.UpdateDomain(ctx, &stale); err != nil {
		t.Fatal(err)
	}
	if got := load(); got.DNSAuto == nil || got.CertStatus != "active" {
		t.Fatalf("UpdateDomain clobbered dns_auto: %+v", got)
	}
	if err := other.UpdateDomainDNSAuto(ctx, "dom1", nil); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org update: %v", err)
	}
	if err := os.UpdateDomainDNSAuto(ctx, "dom1", nil); err != nil {
		t.Fatal(err)
	}
	if got := load(); got.DNSAuto != nil {
		t.Fatalf("not cleared: %+v", got.DNSAuto)
	}

	t0 := time.Now()
	add := func(st store.OwnedDNSRecord) {
		if err := os.AddOwnedDNSRecord(ctx, &st); err != nil {
			t.Fatal(err)
		}
	}
	add(store.OwnedDNSRecord{ProviderID: "p", RecordID: "b", Hostname: "a.example.com", Value: "1", CreatedAt: t0})
	add(store.OwnedDNSRecord{ProviderID: "p", RecordID: "a", Hostname: "a.example.com", Value: "2", CreatedAt: t0})
	add(store.OwnedDNSRecord{ProviderID: "p", RecordID: "c", Hostname: "a.example.com", Value: "3", CreatedAt: t0.Add(-time.Second)})
	add(store.OwnedDNSRecord{ProviderID: "p", RecordID: "b", Hostname: "a.example.com", Value: "upserted", CreatedAt: t0})
	got, _ := os.OwnedDNSRecords(ctx)
	if len(got) != 3 || got[0].RecordID != "c" || got[1].RecordID != "a" || got[2].RecordID != "b" || got[2].Value != "upserted" || got[0].OrgID != "org1" {
		t.Fatalf("records %+v", got)
	}
	if l, _ := other.OwnedDNSRecords(ctx); len(l) != 0 {
		t.Fatalf("org2 sees %+v", l)
	}
	if err := other.DeleteOwnedDNSRecord(ctx, "p", "a"); err != nil {
		t.Fatal(err)
	}
	if l, _ := os.OwnedDNSRecords(ctx); len(l) != 3 {
		t.Fatalf("org2 deleted org1's record: %+v", l)
	}
	for _, id := range []string{"a", "a", "missing"} {
		if err := os.DeleteOwnedDNSRecord(ctx, "p", id); err != nil {
			t.Fatal(err)
		}
	}
	if l, _ := os.OwnedDNSRecords(ctx); len(l) != 2 {
		t.Fatalf("after delete %+v", l)
	}
}
