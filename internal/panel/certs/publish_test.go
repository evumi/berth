package certs

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// orderHook runs inside every order, before the certificate is issued.
type orderHook struct {
	*fakeIssuer
	during func(name string)
}

func (h *orderHook) Obtain(ctx context.Context, names []string, dns01 bool) ([]byte, []byte, error) {
	h.during(names[0])
	return h.fakeIssuer.Obtain(ctx, names, dns01)
}

type routeFunc func() error

func (f routeFunc) RefreshRoutes(context.Context) error { return f() }

// A certificate that was issued in seconds used to wait for the slowest order of the same sync
// (up to ten minutes) before it reached the routes.
func TestIssuedCertificatesDoNotWaitForASlowOrder(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, slow time.Duration, push func() error, during func(st *memstore.Store, n int)) (*Manager, func(org string) string) {
		st := memstore.New()
		clk := &clock{t: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
		for org, host := range map[string]string{"org_a": "one.example.com", "org_b": "two.example.net"} {
			if err := st.Org(org).CreateDomain(ctx, &core.Domain{ID: "dom_" + org, OrgID: org, ServiceID: "s_" + org, EnvironmentID: "e_" + org, Hostname: host, CertStatus: "pending"}); err != nil {
				t.Fatal(err)
			}
		}
		n := 0
		iss := &orderHook{fakeIssuer: &fakeIssuer{fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: clk.now}, during: func(string) { n++; during(st, n) }}
		m := NewWithIssuer(Config{MaxOrdersPerHour: 10, MaxOrdersPerOrgPerHour: 10, SlowOrder: slow, Now: clk.now}, st, fakeKeys{}, routeFunc(push), iss)
		return m, func(org string) string {
			d, err := st.Org(org).Domains(ctx, "", "")
			if err != nil || len(d) != 1 {
				t.Fatal(d, err)
			}
			return d[0].CertStatus
		}
	}
	issued := func(st *memstore.Store) int {
		all, _ := st.System().AllDomains(ctx)
		n := 0
		for _, d := range all {
			if d.CertStatus == "issued" {
				n++
			}
		}
		return n
	}

	t.Run("the second order hangs until the first domain is live", func(t *testing.T) {
		live := false
		m, status := setup(t, time.Millisecond, func() error { return nil }, func(st *memstore.Store, n int) {
			for deadline := time.Now().Add(5 * time.Second); n == 2 && !live && time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
				live = issued(st) == 1
			}
		})
		if err := m.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		if !live {
			t.Fatal("the first certificate waited for the second order")
		}
		if a, b := status("org_a"), status("org_b"); a != "issued" || b != "issued" {
			t.Fatalf("after the sync: %q, %q", a, b)
		}
	})
	t.Run("a failed push in between is repeated after the orders", func(t *testing.T) {
		var pushes atomic.Int32
		m, status := setup(t, time.Millisecond, func() error {
			if pushes.Add(1) == 1 {
				return errors.New("no ingress confirmed")
			}
			return nil
		}, func(_ *memstore.Store, n int) {
			for deadline := time.Now().Add(5 * time.Second); n == 2 && pushes.Load() == 0 && time.Now().Before(deadline); {
				time.Sleep(2 * time.Millisecond)
			}
		})
		if err := m.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		if a, b := status("org_a"), status("org_b"); a != "issued" || b != "issued" || pushes.Load() != 2 {
			t.Fatalf("after the sync: %q, %q, %d pushes", a, b, pushes.Load())
		}
	})
	t.Run("quick orders share one push", func(t *testing.T) {
		pushes := 0
		m, _ := setup(t, time.Hour, func() error { pushes++; return nil }, func(*memstore.Store, int) {})
		if err := m.Sync(ctx); err != nil || pushes != 1 {
			t.Fatalf("%d pushes, %v", pushes, err)
		}
	})
}

// Repeated route-push failures (across early publish + final publish or across consecutive syncs)
// must keep CertError populated instead of erasing it via stale value-copy comparisons in setStatus.
func TestRepeatedPublishFailurePreservesCertError(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	clk := &clock{t: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
	for org, host := range map[string]string{"org_a": "one.example.com", "org_b": "two.example.net"} {
		if err := st.Org(org).CreateDomain(ctx, &core.Domain{
			ID: "dom_" + org, OrgID: org, ServiceID: "s_" + org, EnvironmentID: "e_" + org, Hostname: host, CertStatus: "pending",
		}); err != nil {
			t.Fatal(err)
		}
	}
	var pushes atomic.Int32
	iss := &orderHook{
		fakeIssuer: &fakeIssuer{fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: clk.now},
		during: func(name string) {
			if name == "two.example.net" {
				for deadline := time.Now().Add(5 * time.Second); pushes.Load() == 0 && time.Now().Before(deadline); {
					time.Sleep(2 * time.Millisecond)
				}
			}
		},
	}
	m := NewWithIssuer(Config{
		MaxOrdersPerHour: 10, MaxOrdersPerOrgPerHour: 10, SlowOrder: time.Millisecond, Now: clk.now,
	}, st, fakeKeys{}, routeFunc(func() error {
		pushes.Add(1)
		return errors.New("no ingress confirmed")
	}), iss)

	// First Sync: early publish fails, then final publish fails too.
	if err := m.Sync(ctx); err == nil {
		t.Fatal("expected first Sync to fail RefreshRoutes")
	}
	// Second Sync: domains load from store as deploying+CertError and RefreshRoutes fails again.
	if err := m.Sync(ctx); err == nil {
		t.Fatal("expected second Sync to fail RefreshRoutes")
	}
	for _, org := range []string{"org_a", "org_b"} {
		ds, err := st.Org(org).Domains(ctx, "", "")
		if err != nil || len(ds) != 1 {
			t.Fatalf("%s domains: %v %v", org, ds, err)
		}
		if ds[0].CertStatus != "deploying" || ds[0].CertError == "" {
			t.Fatalf("%s lost CertError after repeated publish failure: status=%q err=%q", org, ds[0].CertStatus, ds[0].CertError)
		}
	}
}
