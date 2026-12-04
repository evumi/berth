package certs

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func seedSandboxPreview(t *testing.T, st *memstore.Store, orgID, sbxID string, ports []core.SandboxPreviewPort) {
	t.Helper()
	ctx := context.Background()
	_ = st.System().CreateOrg(ctx, &core.Org{ID: orgID, Slug: orgID, Name: orgID}, "usr_1", &core.OrgKey{})
	sbx := &core.Sandbox{
		ID:           sbxID,
		OrgID:        orgID,
		Image:        "node:22-slim",
		NodeID:       "nod_1",
		Status:       core.SandboxRunning,
		PreviewPorts: ports,
		CreatedAt:    time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := st.Org(orgID).CreateSandbox(ctx, sbx); err != nil {
		t.Fatal(err)
	}
}

func TestSandboxPreviewCertsDNS01Wildcard(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	seedSandboxPreview(t, st, "org_a", "sbx_1", []core.SandboxPreviewPort{
		{ContainerPort: 5173, BackendAddr: "100.64.0.2:41001", Hostname: "abcd1234-5173.acme.preview.apps.example.com", Protected: true},
		{ContainerPort: 3000, BackendAddr: "100.64.0.2:41002", Hostname: "abcd1234-3000.acme.preview.apps.example.com", Protected: false},
	})
	// Stopped sandbox must not trigger certificate issuance.
	_ = st.System().CreateOrg(ctx, &core.Org{ID: "org_stopped", Slug: "stopped", Name: "Stopped"}, "usr_1", &core.OrgKey{})
	if err := st.Org("org_stopped").CreateSandbox(ctx, &core.Sandbox{
		ID:     "sbx_stopped",
		OrgID:  "org_stopped",
		Image:  "node:22-slim",
		Status: core.SandboxStopped,
		PreviewPorts: []core.SandboxPreviewPort{
			{ContainerPort: 8080, BackendAddr: "100.64.0.2:41099", Hostname: "deadbeef-8080.stopped.preview.apps.example.com"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	iss := &fakeIssuer{dns: true, fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: nowFn}
	routes := &countRoutes{}
	var statusMu sync.Mutex
	reported := map[string]HostStatus{}
	m := NewWithIssuer(Config{
		BaseDomain: "apps.example.com",
		ExtraHosts: []string{"panel.example.com"},
		Now:        nowFn,
		OnHostStatus: func(host string, st HostStatus) {
			statusMu.Lock()
			reported[host] = st
			statusMu.Unlock()
		},
	}, st, fakeKeys{}, routes, iss)

	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"*.acme.preview.apps.example.com|dns", "panel.example.com"}
	if got := iss.takeCalls(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("orders = %v, want %v", got, want)
	}
	if routes.n != 1 {
		t.Fatalf("routes refreshed %d times, want 1", routes.n)
	}

	// Issued wildcard cert must be selectable by routing (OrgID == "") for both sandbox preview hosts.
	certs, err := st.System().Certificates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{
		"abcd1234-5173.acme.preview.apps.example.com",
		"abcd1234-3000.acme.preview.apps.example.com",
	} {
		if c := core.SelectCertificate(certs, "", "", host, now); c == nil {
			t.Fatalf("SelectCertificate did not match %s in %+v", host, certs)
		}
	}
	statusMu.Lock()
	defer statusMu.Unlock()
	if _, polluted := reported["*.acme.preview.apps.example.com"]; polluted {
		t.Fatalf("OnHostStatus polluted by sandbox wildcard cert: %+v", reported)
	}
}

func TestSandboxPreviewCertsHTTP01NoDNSGatePerOrgQuotaAndNoHostStatus(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	// Two sslip.io preview hosts (including IPv6) for org_a and one for org_b.
	hA1 := "aaaa1111-5173.203.0.113.10.sslip.io"
	hA2 := "aaaa1111-3000.2001-db8-0-0-0-0-0-1.sslip.io"
	hB1 := "bbbb2222-8080.203.0.113.10.sslip.io"
	seedSandboxPreview(t, st, "org_a", "sbx_a", []core.SandboxPreviewPort{
		{ContainerPort: 5173, BackendAddr: "100.64.0.2:41001", Hostname: hA1, Protected: true},
		{ContainerPort: 3000, BackendAddr: "100.64.0.2:41002", Hostname: hA2, Protected: false},
	})
	seedSandboxPreview(t, st, "org_b", "sbx_b", []core.SandboxPreviewPort{
		{ContainerPort: 8080, BackendAddr: "100.64.0.3:41003", Hostname: hB1, Protected: true},
	})

	iss := &fakeIssuer{dns: false, fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: nowFn}
	// Install a strict DomainDNS checker that fails everything, verifying sandbox preview hosts
	// bypass the custom-domain DNS verifier gate (just like generated platform domains).
	chk := newScriptedDNS()
	routes := &countRoutes{}
	var statusMu sync.Mutex
	reported := map[string]HostStatus{}

	m := NewWithIssuer(Config{
		Now:                    nowFn,
		DomainDNS:              chk.check,
		ExtraHosts:             []string{"panel.berth.test"},
		MaxOrdersPerHour:       10,
		MaxOrdersPerOrgPerHour: 1, // org_a gets 1 per hour, org_b still gets 1
		OnHostStatus: func(host string, st HostStatus) {
			statusMu.Lock()
			reported[host] = st
			statusMu.Unlock()
		},
	}, st, fakeKeys{}, routes, iss)

	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	certs, err := st.System().Certificates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, c := range certs {
		for _, d := range c.Domains {
			have[d] = true
		}
	}
	if !have["panel.berth.test"] {
		t.Fatalf("panel host not issued: %v", have)
	}
	orgACount := 0
	if have[hA1] {
		orgACount++
	}
	if have[hA2] {
		orgACount++
	}
	if orgACount != 1 {
		t.Fatalf("expected org_a per-org cap of 1 (and no custom DNS gate block), got %d issued (%v)", orgACount, have)
	}
	if !have[hB1] {
		t.Fatalf("expected org_b sandbox preview host %s issued immediately without DNS gate: %v", hB1, have)
	}
	// Selectable by routing with org="".
	if c := core.SelectCertificate(certs, "", "", hB1, now); c == nil {
		t.Fatalf("SelectCertificate did not match %s", hB1)
	}

	// OnHostStatus must NOT be called for sandbox preview hosts.
	statusMu.Lock()
	defer statusMu.Unlock()
	if _, ok := reported["panel.berth.test"]; !ok {
		t.Fatal("expected panel host reported via OnHostStatus")
	}
	for _, h := range []string{hA1, hA2, hB1} {
		if st, polluted := reported[h]; polluted {
			t.Fatalf("OnHostStatus polluted with sandbox preview host %s: %+v", h, st)
		}
	}
}
