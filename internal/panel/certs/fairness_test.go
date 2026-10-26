package certs

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// One org adding many domains must not starve other orgs' first certificates or anyone's
// renewals: renewals go first, new names are taken one org at a time, and one org gets at most
// MaxOrdersPerOrgPerHour first issuances per hour.
func TestOrderFairness(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	clk := &clock{t: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
	iss := &fakeIssuer{fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: clk.now}
	add := func(org, id, host string) {
		d := core.Domain{ID: id, OrgID: org, ServiceID: "s_" + org, EnvironmentID: "e_" + org, Hostname: host, CertStatus: "pending"}
		if err := st.Org(org).CreateDomain(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}
	add("org_c", "c1", "renew.c.example")
	m := NewWithIssuer(Config{MaxOrdersPerHour: 4, MaxOrdersPerOrgPerHour: 2, Now: clk.now}, st, fakeKeys{}, nil, iss)
	_ = m.Sync(ctx)
	iss.takeCalls()

	// Two months later org_c's certificate is due while org_a floods new domains (their names
	// sort first) and org_b adds one.
	clk.t = clk.t.Add(61 * 24 * time.Hour)
	for i := 0; i < 30; i++ {
		add("org_a", fmt.Sprintf("a%02d", i), fmt.Sprintf("a%02d.a.example", i))
	}
	add("org_b", "b1", "zz.b.example")
	_ = m.Sync(ctx)
	got := iss.takeCalls()
	joined := strings.Join(got, ",")
	if len(got) != 4 || !strings.Contains(joined, "renew.c.example") || !strings.Contains(joined, "zz.b.example") {
		t.Fatalf("orders = %v; want the renewal, org_b's name and two of org_a's", got)
	}
	nA := 0
	for _, g := range got {
		if strings.HasSuffix(g, ".a.example") {
			nA++
		}
	}
	if nA != 2 {
		t.Fatalf("org_a got %d orders, cap 2: %v", nA, got)
	}
	// The per-org cap holds org_a back even when the global cap has room.
	clk.t = clk.t.Add(10 * time.Minute)
	_ = m.Sync(ctx)
	if got := iss.takeCalls(); len(got) != 0 {
		t.Fatalf("org_a over its hourly cap: %v", got)
	}
	clk.t = clk.t.Add(time.Hour)
	_ = m.Sync(ctx)
	if got := iss.takeCalls(); len(got) != 2 {
		t.Fatalf("next hour = %v", got)
	}
}
