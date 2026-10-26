package certs

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// The panel domain set from the UI (ExtraHostsFunc) is ordered with the panel's own names,
// reports its status through OnHostStatus (pending, failed with the CA's error and a backoff,
// issued with the expiry), is renewed while listed and no longer once removed.
func TestDynamicPanelHosts(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	clk := &clock{t: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
	iss := &fakeIssuer{fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: clk.now}
	var mu sync.Mutex
	hosts := []string{"panel.example.com"}
	reports := map[string][]HostStatus{}
	m := NewWithIssuer(Config{Now: clk.now,
		ExtraHostsFunc: func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), hosts...) },
		OnHostStatus:   func(h string, s HostStatus) { mu.Lock(); reports[h] = append(reports[h], s); mu.Unlock() },
	}, st, fakeKeys{}, &countRoutes{}, iss)
	last := func(h string) HostStatus {
		mu.Lock()
		defer mu.Unlock()
		r := reports[h]
		if len(r) == 0 {
			return HostStatus{}
		}
		return r[len(r)-1]
	}

	iss.fail["panel.example.com"] = errors.New("acme: error: 400 :: urn:ietf:params:acme:error:connection :: Timeout during connect")
	_ = m.Sync(ctx)
	s := last("panel.example.com")
	if s.Status != "failed" || s.Error == "" || !s.RetryAt.Equal(clk.t.Add(5*time.Minute)) {
		t.Fatalf("after failure: %+v", s)
	}
	// Kicks (a save, a domain change) inside the backoff do not order again.
	_ = m.Sync(ctx)
	if got := iss.takeCalls(); len(got) != 1 {
		t.Fatalf("orders = %v", got)
	}
	if s := last("panel.example.com"); s.Status != "failed" || s.Error == "" {
		t.Fatalf("held by backoff: %+v", s)
	}
	delete(iss.fail, "panel.example.com")
	clk.t = clk.t.Add(6 * time.Minute)
	_ = m.Sync(ctx)
	if s := last("panel.example.com"); s.Status != "issued" || s.NotAfter.IsZero() || s.Error != "" {
		t.Fatalf("issued: %+v", s)
	}
	iss.takeCalls()

	// The admin changes the domain: the new name is ordered, the old one is never renewed.
	mu.Lock()
	hosts = []string{"next.example.com"}
	mu.Unlock()
	_ = m.Sync(ctx)
	if got := iss.takeCalls(); len(got) != 1 || got[0] != "next.example.com" {
		t.Fatalf("orders after change = %v", got)
	}
	clk.t = clk.t.Add(80 * 24 * time.Hour) // past both renewal points
	_ = m.Sync(ctx)
	if got := iss.takeCalls(); len(got) != 1 || got[0] != "next.example.com" {
		t.Fatalf("renewals = %v (the removed name must not renew)", got)
	}
}
