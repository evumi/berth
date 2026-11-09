package memstore

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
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
