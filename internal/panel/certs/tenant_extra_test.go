package certs

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func TestTenantExtraHostsDNSGatePerOrgQuotaAndNoHostStatusPollution(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	var clkMu sync.Mutex
	curTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { clkMu.Lock(); defer clkMu.Unlock(); return curTime }
	advance := func(d time.Duration) { clkMu.Lock(); curTime = curTime.Add(d); clkMu.Unlock() }
	iss := &fakeIssuer{fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: nowFn}
	chk := newScriptedDNS()

	var statusMu sync.Mutex
	reported := map[string]HostStatus{}

	tenantHosts := []TenantExtraHost{
		{OrgID: "org_a", Hostname: "status1.alpha.test"},
		{OrgID: "org_a", Hostname: "status2.alpha.test"},
		{OrgID: "org_b", Hostname: "status1.bravo.test"},
	}

	m := NewWithIssuer(Config{
		Now:                    nowFn,
		DomainDNS:            chk.check,
		ExtraHosts:           []string{"panel.berth.test"},
		MaxOrdersPerHour:     10,
		MaxOrdersPerOrgPerHour: 1, // org_a gets at most 1 new order per hour; org_b still gets 1
		OnHostStatus: func(host string, st HostStatus) {
			statusMu.Lock()
			reported[host] = st
			statusMu.Unlock()
		},
		TenantExtraHostsFunc: func(context.Context) ([]TenantExtraHost, error) {
			return tenantHosts, nil
		},
	}, st, fakeKeys{}, nil, iss)

	// 1. Initial sync marks verifier ready, issues panel.berth.test, and gates tenant hosts behind DNS.
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	wait, err := m.verifier.dispatch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wait()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	// DNS checks failed (not_found) -> none of the tenant hosts may have been ordered yet.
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
	for _, th := range tenantHosts {
		if have[th.Hostname] {
			t.Fatalf("tenant host %s ordered despite failing DNS gate", th.Hostname)
		}
	}

	// 2. Make all 3 tenant hosts pass DNS and advance past backoff.
	for _, th := range tenantHosts {
		chk.set(th.Hostname, "valid", "198.51.100.1")
	}
	advance(time.Minute)
	wait, err = m.verifier.dispatch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wait()
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	certs, err = st.System().Certificates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	have = map[string]bool{}
	for _, c := range certs {
		for _, d := range c.Domains {
			have[d] = true
		}
	}
	// Per-org cap = 1: org_a should have exactly 1 issued (not both), while org_b got its 1.
	orgACount := 0
	if have["status1.alpha.test"] {
		orgACount++
	}
	if have["status2.alpha.test"] {
		orgACount++
	}
	if orgACount != 1 {
		t.Fatalf("expected org_a per-org cap of 1, got %d issued (%v)", orgACount, have)
	}
	if !have["status1.bravo.test"] {
		t.Fatalf("expected org_b tenant host to be issued despite org_a hitting cap: %v", have)
	}

	// 3. OnHostStatus must NEVER be called for tenant status-page hosts (paneldomain isolation).
	statusMu.Lock()
	defer statusMu.Unlock()
	if _, ok := reported["panel.berth.test"]; !ok {
		t.Fatal("expected panel host to report via OnHostStatus")
	}
	for _, th := range tenantHosts {
		if st, polluted := reported[th.Hostname]; polluted {
			t.Fatalf("OnHostStatus polluted with tenant status host %s: %+v", th.Hostname, st)
		}
	}
}
