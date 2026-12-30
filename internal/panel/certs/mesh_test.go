package certs

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// The mesh's certificate is issued next to one for the same name, and never leaves with the
// routes.
func TestMeshCertificate(t *testing.T) {
	ctx := context.Background()
	for _, dns := range []bool{false, true} {
		m, iss, st, _, _ := newTestManager(t, dns, 0)
		var hosts []string
		m.cfg.MeshHostsFunc = func() []string { return hosts }
		if err := m.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		iss.takeCalls()
		if c, err := m.MeshCertificate(ctx, "panel.example.com"); err != nil || c.CertPEM != nil {
			t.Fatalf("the panel's own certificate is not the mesh's: %+v %v", c, err)
		}
		// One outside the platform domain, one inside: DNS-01 only where the provider reaches.
		hosts = []string{"panel.example.com", "mesh.apps.example.com", "not a name"}
		if err := m.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		want := []string{"mesh.apps.example.com", "panel.example.com"}
		if dns {
			want[0] += "|dns"
		}
		if got := iss.takeCalls(); !slices.Equal(slices.Sorted(slices.Values(got)), want) {
			t.Fatalf("orders %v, want %v", got, want)
		}
		c, err := m.MeshCertificate(ctx, "Mesh.apps.example.com")
		if err != nil || len(c.CertPEM) == 0 || len(c.KeyPEM) == 0 || c.NotAfter.IsZero() || c.Error != "" {
			t.Fatalf("%+v %v", c, err)
		}
		all, _ := st.System().Certificates(ctx)
		n := 0
		for _, c := range all {
			if c.Purpose == PurposeMesh {
				n++
			} else if slices.Contains(c.Domains, "mesh.apps.example.com") {
				t.Fatal("it can serve routes")
			}
		}
		if n != 2 {
			t.Fatalf("%d certificates for the mesh", n)
		}
	}
}

func TestMeshCertificateFailureAndRetry(t *testing.T) {
	ctx := context.Background()
	m, iss, _, _, _ := newTestManager(t, false, 0)
	m.cfg.MeshHostsFunc = func() []string { return []string{"mesh.example.com"} }
	iss.fail["mesh.example.com"] = errors.New("port 80 is closed")
	_ = m.Sync(ctx)
	c, err := m.MeshCertificate(ctx, "mesh.example.com")
	if err != nil || c.Error == "" || c.CertPEM != nil || c.RetryAt.IsZero() {
		t.Fatalf("%+v %v", c, err)
	}
	delete(iss.fail, "mesh.example.com")
	_ = m.Sync(ctx)
	if c, _ = m.MeshCertificate(ctx, "mesh.example.com"); c.CertPEM != nil {
		t.Fatal("the backoff was ignored")
	}
	m.RetryMesh("mesh.example.com")
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if c, _ = m.MeshCertificate(ctx, "mesh.example.com"); c.CertPEM == nil || c.Error != "" {
		t.Fatalf("%+v", c)
	}
}

type meshRecordsAPI struct {
	*fakeProviderRecords
	*fakeSets
}

func TestEnsureMeshRecord(t *testing.T) {
	ctx := context.Background()
	m, _, st, provider := dbTestManager(t, Config{BaseDomain: "apps.example.com"})
	setZones(t, st, provider, []string{"example.com"})
	sets := &fakeSets{recs: map[string][]aRecord{"taken.apps.example.com": {{id: "x", ip: "198.51.100.1"}}}}
	m.newRecords = func(DNSCredentials) (providerRecords, error) {
		return meshRecordsAPI{&fakeProviderRecords{}, sets}, nil
	}

	if !m.MeshRecordManaged(ctx, "mesh.apps.example.com") || m.MeshRecordManaged(ctx, "mesh.other.org") || m.MeshRecordManaged(ctx, "apps.example.com") {
		t.Fatal("which names are covered")
	}
	for range 2 { // the second time it is there
		if err := m.EnsureMeshRecord(ctx, "mesh.apps.example.com", "203.0.113.5"); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.EnsureMeshRecord(ctx, "taken.apps.example.com", "203.0.113.5"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("another record: %v", err)
	}
	if err := m.EnsureMeshRecord(ctx, "mesh.other.org", "203.0.113.5"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another domain: %v", err)
	}
	if !slices.Equal(sets.ops, []string{"create:203.0.113.5"}) {
		t.Fatalf("%v", sets.ops)
	}
}
