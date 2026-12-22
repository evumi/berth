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
