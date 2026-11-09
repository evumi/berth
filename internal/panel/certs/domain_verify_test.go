package certs

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// scriptedDNS is a DomainDNS checker whose answer per host the test sets; unknown hosts are
// not_found. block, when set, holds every check until it is closed.
type scriptedDNS struct {
	mu    sync.Mutex
	res   map[string]core.DomainDNS
	calls []string
	block chan struct{}
}

func newScriptedDNS() *scriptedDNS { return &scriptedDNS{res: map[string]core.DomainDNS{}} }

func (s *scriptedDNS) set(host, status string, found ...string) {
	st := core.DomainDNS{Status: status, Message: "DNS says " + status, Expected: []core.DomainDNSRecord{}, Found: []core.DomainDNSRecord{}}
	if status == core.DomainDNSNotFound {
		st.Reason = "nxdomain"
	}
	if status == core.DomainDNSInvalid {
		st.Reason = "mismatch"
	}
	for _, f := range found {
		st.Found = append(st.Found, core.DomainDNSRecord{Type: "A", Name: "@", Value: f})
	}
	s.mu.Lock()
	s.res[host] = st
	s.mu.Unlock()
}

func (s *scriptedDNS) check(ctx context.Context, host string) core.DomainDNS {
	s.mu.Lock()
	s.calls = append(s.calls, host)
	block := s.block
	res, ok := s.res[host]
	s.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
		}
	}
	if !ok {
		res = core.DomainDNS{Status: core.DomainDNSNotFound, Reason: "nxdomain", Message: "no such host"}
	}
	return res
}

func (s *scriptedDNS) takeCalls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.calls
	s.calls = nil
	sort.Strings(c)
	return c
}

// newDNSTestManager is newTestManager with the DNS gate on (seedDomains: d1 shop.example.org
// is the only custom name).
func newDNSTestManager(t *testing.T, chk *scriptedDNS, dns01 bool) (*Manager, *fakeIssuer, *memstore.Store, *clock) {
	t.Helper()
	st := memstore.New()
	seedDomains(t, st)
	clk := &clock{t: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
	iss := &fakeIssuer{dns: dns01, fail: map[string]error{}, validity: 90 * 24 * time.Hour, now: clk.now}
	m := NewWithIssuer(Config{BaseDomain: "apps.example.com", ExtraHosts: []string{"panel.example.com"}, ExtraHostsFunc: func() []string { return []string{"console.example.net"} },
		Now: clk.now, DomainDNS: chk.check}, st, fakeKeys{}, nil, iss)
	return m, iss, st, clk
}

// verify runs one verifier pass to completion.
func verify(t *testing.T, m *Manager) {
	t.Helper()
	wait, err := m.verifier.dispatch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wait()
}

func sync1(t *testing.T, m *Manager) {
	t.Helper()
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func kicked(m *Manager) bool {
	select {
	case <-m.kick:
		return true
	default:
		return false
	}
}

func nextCheck(m *Manager, host string) time.Duration {
	m.verifier.mu.Lock()
	defer m.verifier.mu.Unlock()
	return m.verifier.hosts[host].next.Sub(m.cfg.Now())
}

func dnsAudit(t *testing.T, st store.Store, org, action string) []map[string]any {
	t.Helper()
	es, err := st.Org(org).AuditLog(context.Background(), 1000, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	sort.SliceStable(es, func(i, j int) bool { return es[i].At.Before(es[j].At) })
	var out []map[string]any
	for _, e := range es {
		if e.Action != action {
			continue
		}
		if e.ActorID != "" || !strings.HasPrefix(e.Target, "domain:") {
			t.Fatalf("audit entry %+v", e)
		}
		meta := map[string]any{}
		if err := json.Unmarshal([]byte(e.Meta), &meta); err != nil {
			t.Fatal(err)
		}
		out = append(out, meta)
	}
	return out
}

func TestDomainVerifierChecksOnlyCustomHTTP01Names(t *testing.T) {
	chk := newScriptedDNS()
	m, _, st, _ := newDNSTestManager(t, chk, false)
	ctx := context.Background()
	for _, d := range []core.Domain{
		{ID: "s3", OrgID: "org1", Hostname: "s3.apps.example.com", StorageEndpoint: true},
		{ID: "s3c", OrgID: "org1", Hostname: "Files.Example.net", StorageEndpoint: true, StorageCustom: true},
	} {
		if err := st.Org(d.OrgID).CreateDomain(ctx, &d); err != nil {
			t.Fatal(err)
		}
	}
	sync1(t, m)
	verify(t, m)
	if got := chk.takeCalls(); !slices.Equal(got, []string{"files.example.net", "shop.example.org"}) {
		t.Fatalf("checked %v", got)
	}
	// Not due again yet.
	verify(t, m)
	if got := chk.takeCalls(); len(got) != 0 {
		t.Fatalf("rechecked at once: %v", got)
	}
	// The verifier forgets deleted domains.
	if err := st.Org("org1").DeleteDomain(ctx, "s3c"); err != nil {
		t.Fatal(err)
	}
	verify(t, m)
	m.verifier.mu.Lock()
	_, kept := m.verifier.hosts["files.example.net"]
	m.verifier.mu.Unlock()
	if kept {
		t.Fatal("state of a deleted domain kept")
	}
	if _, err := m.RefreshDomainDNS(ctx, core.Domain{ID: "d2", OrgID: "org1", Hostname: "web-production.acme.apps.example.com", Generated: true}); !errors.Is(err, ErrDNSNotApplicable) {
		t.Fatalf("refresh of a generated name: %v", err)
	}
	plain, _, _, _, _ := newTestManager(t, false, 0)
	if _, err := plain.RefreshDomainDNS(ctx, core.Domain{Hostname: "shop.example.org"}); !errors.Is(err, ErrDNSUnavailable) {
		t.Fatalf("refresh without verifier: %v", err)
	}
}

func TestDomainVerifierBackoff(t *testing.T) {
	chk := newScriptedDNS()
	chk.set("shop.example.org", core.DomainDNSInvalid, "192.0.2.1")
	m, _, _, clk := newDNSTestManager(t, chk, false)
	sync1(t, m)
	want := []time.Duration{10, 20, 40, 80, 160, 320, 640, 1280, 2560, 3600, 3600, 3600}
	for i, w := range want {
		verify(t, m)
		if got := chk.takeCalls(); len(got) != 1 {
			t.Fatalf("check %d: calls %v", i, got)
		}
		if got := nextCheck(m, "shop.example.org"); got != w*time.Second {
			t.Fatalf("check %d: next in %v, want %v", i, got, w*time.Second)
		}
		// Nothing runs before it is due.
		clk.t = clk.t.Add(w*time.Second - time.Second)
		verify(t, m)
		if got := chk.takeCalls(); len(got) != 0 {
			t.Fatalf("check %d: ran early", i)
		}
		clk.t = clk.t.Add(time.Second)
	}
	st := m.DomainDNSState(core.Domain{Hostname: "Shop.Example.org"})
	if st == nil || st.Status != core.DomainDNSInvalid || st.CheckedAt.IsZero() || !st.NextCheckAt.Equal(st.CheckedAt.Add(time.Hour)) {
		t.Fatalf("state %+v", st)
	}
}

func TestDomainVerifierBackoffResets(t *testing.T) {
	const host = "shop.example.org"
	d1 := core.Domain{ID: "d1", OrgID: "org1", Hostname: "Shop.Example.org"}
	type step struct {
		advance time.Duration
		status  string
		found   string
		refresh bool
		calls   int
		next    time.Duration
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{"refresh restarts a failing backoff", []step{
			{status: core.DomainDNSInvalid, found: "192.0.2.1", calls: 1, next: 10 * time.Second},
			{advance: 10 * time.Second, status: core.DomainDNSInvalid, found: "192.0.2.1", calls: 1, next: 20 * time.Second},
			{advance: 20 * time.Second, status: core.DomainDNSInvalid, found: "192.0.2.1", calls: 1, next: 40 * time.Second},
			{advance: 6 * time.Second, status: core.DomainDNSInvalid, found: "192.0.2.1", refresh: true, calls: 1, next: 10 * time.Second},
			{advance: 10 * time.Second, status: core.DomainDNSInvalid, found: "192.0.2.1", calls: 1, next: 20 * time.Second},
		}},
		{"passing refresh rechecks hourly", []step{
			{status: core.DomainDNSNotFound, calls: 1, next: 10 * time.Second},
			{advance: 10 * time.Second, status: core.DomainDNSNotFound, calls: 1, next: 20 * time.Second},
			{advance: 6 * time.Second, status: core.DomainDNSValid, found: "203.0.113.1", refresh: true, calls: 1, next: time.Hour},
			{advance: time.Hour, status: core.DomainDNSValid, found: "203.0.113.1", calls: 1, next: time.Hour},
		}},
		{"a refresh within 5 s returns the last result", []step{
			{status: core.DomainDNSNotFound, calls: 1, next: 10 * time.Second},
			{advance: 4 * time.Second, status: core.DomainDNSValid, refresh: true, calls: 0, next: 6 * time.Second},
			{advance: 2 * time.Second, status: core.DomainDNSValid, refresh: true, calls: 1, next: time.Hour},
		}},
		{"changed records look again soon", []step{
			{status: core.DomainDNSInvalid, found: "192.0.2.1", calls: 1, next: 10 * time.Second},
			{advance: 10 * time.Second, status: core.DomainDNSInvalid, found: "192.0.2.1", calls: 1, next: 20 * time.Second},
			{advance: 20 * time.Second, status: core.DomainDNSInvalid, found: "192.0.2.1", calls: 1, next: 40 * time.Second},
			{advance: 40 * time.Second, status: core.DomainDNSInvalid, found: "192.0.2.2", calls: 1, next: 10 * time.Second},
			{advance: 10 * time.Second, status: core.DomainDNSInvalid, found: "192.0.2.2", calls: 1, next: 20 * time.Second},
		}},
		{"passing then failing starts fast", []step{
			{status: core.DomainDNSValid, found: "203.0.113.1", calls: 1, next: time.Hour},
			{advance: time.Hour, status: core.DomainDNSInvalid, found: "192.0.2.1", calls: 1, next: 10 * time.Second},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chk := newScriptedDNS()
			m, _, _, clk := newDNSTestManager(t, chk, false)
			sync1(t, m)
			for i, s := range tt.steps {
				clk.t = clk.t.Add(s.advance)
				if s.found != "" {
					chk.set(host, s.status, s.found)
				} else {
					chk.set(host, s.status)
				}
				var got *core.DomainDNS
				if s.refresh {
					var err error
					if got, err = m.RefreshDomainDNS(context.Background(), d1); err != nil {
						t.Fatal(err)
					}
				} else {
					verify(t, m)
					got = m.DomainDNSState(d1)
				}
				if calls := chk.takeCalls(); len(calls) != s.calls {
					t.Fatalf("step %d: %d checks, want %d", i, len(calls), s.calls)
				}
				if n := nextCheck(m, host); n != s.next || !got.NextCheckAt.Equal(clk.t.Add(s.next)) {
					t.Fatalf("step %d: next in %v (result says %v), want %v", i, n, got.NextCheckAt.Sub(clk.t), s.next)
				}
			}
		})
	}
}

// A record that appears after NXDOMAIN passes on the next check and wakes the certificate
// queue at once; until then no ACME order is placed for the name.
func TestDNSGateWaitsThenOrders(t *testing.T) {
	chk := newScriptedDNS()
	m, iss, st, clk := newDNSTestManager(t, chk, false)
	sync1(t, m)
	if got := iss.takeCalls(); slices.Contains(got, "shop.example.org") || !slices.Contains(got, "panel.example.com") || !slices.Contains(got, "console.example.net") {
		t.Fatalf("orders before the first check: %v", got)
	}
	if s := domainStatus(t, st)["d1"]; s != "waiting_dns:Waiting for the first DNS check; it runs automatically within seconds." {
		t.Fatalf("d1 = %q", s)
	}
	verify(t, m)
	kicked(m)
	sync1(t, m)
	if got := iss.takeCalls(); len(got) != 0 {
		t.Fatalf("ordered while NXDOMAIN: %v", got)
	}
	if s := domainStatus(t, st)["d1"]; s != "waiting_dns:no such host" {
		t.Fatalf("d1 = %q", s)
	}
	chk.set("shop.example.org", core.DomainDNSValid, "203.0.113.1")
	clk.t = clk.t.Add(10 * time.Second)
	verify(t, m)
	if !kicked(m) {
		t.Fatal("passing check did not wake the certificate queue")
	}
	sync1(t, m)
	if got := iss.takeCalls(); !slices.Equal(got, []string{"shop.example.org"}) {
		t.Fatalf("orders = %v", got)
	}
	if s := domainStatus(t, st)["d1"]; s != "issued" {
		t.Fatalf("d1 = %q", s)
	}
	// A recheck that still passes is not a transition: no extra wake-up.
	clk.t = clk.t.Add(time.Hour)
	verify(t, m)
	if kicked(m) {
		t.Fatal("unchanged passing check woke the queue")
	}
}

func TestDNSGateProxiedPasses(t *testing.T) {
	chk := newScriptedDNS()
	chk.set("shop.example.org", core.DomainDNSProxied, "104.21.1.1")
	m, iss, _, _ := newDNSTestManager(t, chk, false)
	sync1(t, m)
	verify(t, m)
	iss.takeCalls()
	sync1(t, m)
	if got := iss.takeCalls(); !slices.Equal(got, []string{"shop.example.org"}) {
		t.Fatalf("orders = %v", got)
	}
}

func TestDomainVerifierAudit(t *testing.T) {
	chk := newScriptedDNS()
	m, _, st, clk := newDNSTestManager(t, chk, false)
	sync1(t, m)
	for _, s := range []struct {
		status  string
		advance time.Duration
	}{
		{core.DomainDNSNotFound, 0},
		{core.DomainDNSNotFound, time.Hour}, // unchanged: no entry
		{core.DomainDNSInvalid, time.Hour},
		{core.DomainDNSValid, time.Hour},
		{core.DomainDNSValid, time.Hour},
	} {
		clk.t = clk.t.Add(s.advance)
		chk.set("shop.example.org", s.status)
		verify(t, m)
	}
	got := dnsAudit(t, st, "org1", "domain.dns_status")
	want := []string{":not_found:nxdomain", "not_found:invalid:mismatch", "invalid:valid:"}
	if len(got) != len(want) {
		t.Fatalf("audit = %v", got)
	}
	for i, meta := range got {
		keys := []string{}
		for k := range meta {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if !slices.Equal(keys, []string{"from", "hostname", "reason", "to"}) || meta["hostname"] != "Shop.Example.org" {
			t.Fatalf("audit meta %v", meta)
		}
		if s := meta["from"].(string) + ":" + meta["to"].(string) + ":" + meta["reason"].(string); s != want[i] {
			t.Fatalf("audit %d = %s, want %s", i, s, want[i])
		}
	}
}

// DNS checks (with their probes) can take seconds; they must never hold the certificate sync.
func TestDomainVerifierRunsOutsideSync(t *testing.T) {
	chk := newScriptedDNS()
	chk.block = make(chan struct{})
	m, _, st, _ := newDNSTestManager(t, chk, false)
	sync1(t, m)
	wait, err := m.verifier.dispatch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(chk.takeCalls()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("check did not start")
		}
		time.Sleep(time.Millisecond)
	}
	done := make(chan error, 1)
	go func() { done <- m.Sync(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Sync blocked behind a running DNS check")
	}
	if s := domainStatus(t, st)["d1"]; !strings.HasPrefix(s, "waiting_dns:") {
		t.Fatalf("d1 = %q", s)
	}
	close(chk.block)
	wait()
}

// The ACME failure backoff protects the CA's failed-validation limits; a passing DNS check
// (automatic or the user's Refresh) does not prove the CA will now succeed.
func TestDNSRefreshKeepsACMEBackoff(t *testing.T) {
	chk := newScriptedDNS()
	chk.set("shop.example.org", core.DomainDNSValid, "203.0.113.1")
	m, iss, st, clk := newDNSTestManager(t, chk, false)
	iss.fail["shop.example.org"] = errors.New("acme: 403 unauthorized")
	sync1(t, m)
	verify(t, m)
	iss.takeCalls()
	sync1(t, m)
	if got := iss.takeCalls(); !slices.Equal(got, []string{"shop.example.org"}) {
		t.Fatalf("orders = %v", got)
	}
	retry := m.DomainRetryAt(core.Domain{Hostname: "shop.example.org"})
	if !retry.Equal(clk.t.Add(5 * time.Minute)) {
		t.Fatalf("retry at %v", retry)
	}
	delete(iss.fail, "shop.example.org")
	clk.t = clk.t.Add(time.Minute)
	if _, err := m.RefreshDomainDNS(context.Background(), core.Domain{ID: "d1", OrgID: "org1", Hostname: "shop.example.org"}); err != nil {
		t.Fatal(err)
	}
	kicked(m)
	sync1(t, m)
	if got := iss.takeCalls(); len(got) != 0 {
		t.Fatalf("refresh bypassed the ACME backoff: %v", got)
	}
	if !m.DomainRetryAt(core.Domain{Hostname: "shop.example.org"}).Equal(retry) {
		t.Fatal("ACME backoff changed")
	}
	if s := domainStatus(t, st)["d1"]; s != "failed:acme: 403 unauthorized" {
		t.Fatalf("d1 = %q", s)
	}
	clk.t = retry
	sync1(t, m)
	if got := iss.takeCalls(); !slices.Equal(got, []string{"shop.example.org"}) {
		t.Fatalf("orders after backoff = %v", got)
	}
}

// A still valid certificate always renews whatever DNS says, and the operator hears about it
// once per certificate rather than on every retry.
func TestDNSGateNeverBlocksRenewal(t *testing.T) {
	chk := newScriptedDNS()
	chk.set("shop.example.org", core.DomainDNSValid, "203.0.113.1")
	m, iss, st, clk := newDNSTestManager(t, chk, false)
	sync1(t, m)
	verify(t, m)
	sync1(t, m)
	iss.takeCalls()
	if s := domainStatus(t, st)["d1"]; s != "issued" {
		t.Fatalf("d1 = %q", s)
	}
	clk.t = clk.t.Add(61 * 24 * time.Hour) // past renew_after (day 60), still valid
	chk.set("shop.example.org", core.DomainDNSInvalid, "192.0.2.1")
	verify(t, m)
	iss.fail["shop.example.org"] = errors.New("acme: 403 unauthorized")
	for i := range 3 {
		sync1(t, m)
		got := iss.takeCalls()
		if !slices.Contains(got, "shop.example.org") {
			t.Fatalf("sync %d: renewal held by DNS: %v", i, got)
		}
		if s := domainStatus(t, st)["d1"]; s != "issued" {
			t.Fatalf("sync %d: d1 = %q", i, s)
		}
		clk.t = clk.t.Add(24 * time.Hour) // past the ACME backoff
		verify(t, m)
	}
	warns := dnsAudit(t, st, "org1", "domain.certificate_renewal_dns_warning")
	if len(warns) != 1 || warns[0]["dns_status"] != core.DomainDNSInvalid || warns[0]["hostname"] != "Shop.Example.org" {
		t.Fatalf("renewal warnings = %v", warns)
	}
	delete(iss.fail, "shop.example.org")
	sync1(t, m)
	if got := iss.takeCalls(); !slices.Contains(got, "shop.example.org") {
		t.Fatalf("renewal = %v", got)
	}
}

func TestDNSGatePanelNamesNeverGated(t *testing.T) {
	chk := newScriptedDNS()
	m, iss, _, _ := newDNSTestManager(t, chk, false)
	sync1(t, m)
	got := iss.takeCalls()
	for _, h := range []string{"panel.example.com", "console.example.net", "web-production.acme.apps.example.com"} {
		if !slices.Contains(got, h) {
			t.Fatalf("%s not ordered: %v", h, got)
		}
	}
	verify(t, m)
	for _, h := range chk.takeCalls() {
		if h != "shop.example.org" {
			t.Fatalf("checked %s", h)
		}
	}
}

// newDNS01Project is a custom domain covered by an org DNS provider's wildcard request.
func newDNS01Project(t *testing.T, chk *scriptedDNS) (*Manager, *fakeIssuer, *memstore.Store) {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	p := &core.Project{ID: "p", Name: "App", Slug: "app"}
	env, err := st.Org("org1").CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "s", ProjectID: p.ID}
	if err = st.Org("org1").CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	for _, d := range []*core.Domain{
		{ID: "dw", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "web.evumi.example.com", CertStatus: "pending"},
		{ID: "dh", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "shop.example.org", CertStatus: "pending"},
	} {
		if err = st.Org("org1").CreateDomain(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	iss := &fakeIssuer{now: func() time.Time { return now }, validity: 90 * 24 * time.Hour, fail: map[string]error{}}
	m := NewWithIssuer(Config{Now: func() time.Time { return now }, DomainDNS: chk.check}, st, fakeKeys{}, nil, iss)
	id, err := m.SaveDNSProvider(ctx, "org1", "", "DNS", DNSCredentials{Kind: "cloudflare", Token: "secret-test-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.RequestCertificatesWithProject(ctx, "org1", p.ID, id, []string{"*.evumi.example.com"}); err != nil {
		t.Fatal(err)
	}
	return m, iss, st
}

func TestDNSGateExemptsDNS01(t *testing.T) {
	chk := newScriptedDNS() // every name fails DNS
	m, iss, _ := newDNS01Project(t, chk)
	sync1(t, m)
	if got := iss.takeCalls(); !slices.Equal(got, []string{"*.evumi.example.com|dns"}) {
		t.Fatalf("orders = %v", got)
	}
	verify(t, m)
	if got := chk.takeCalls(); !slices.Equal(got, []string{"shop.example.org"}) {
		t.Fatalf("checked %v", got)
	}
	st, err := m.RefreshDomainDNS(context.Background(), core.Domain{ID: "dw", OrgID: "org1", Hostname: "web.evumi.example.com"})
	if err != nil || st.Status != core.DomainDNSExempt {
		t.Fatalf("refresh = %+v, %v", st, err)
	}
	if got := chk.takeCalls(); len(got) != 0 {
		t.Fatalf("refresh checked %v", got)
	}
}

// At startup the verifier must not check a DNS-01 name before the first sync has said which
// names use DNS-01 (it would probe it and audit a bogus status change on every restart).
func TestDomainVerifierWaitsForExemptions(t *testing.T) {
	chk := newScriptedDNS()
	m, iss, _ := newDNS01Project(t, chk)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = m.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		chk.mu.Lock()
		n := len(chk.calls)
		chk.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no DNS check ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := chk.takeCalls(); slices.Contains(got, "web.evumi.example.com") {
		t.Fatalf("DNS-01 name checked at startup: %v", got)
	}
	if got := iss.takeCalls(); !slices.Contains(got, "*.evumi.example.com|dns") {
		t.Fatalf("orders = %v", got)
	}
}

// A host that moves to DNS-01 after a failing HTTP check shows the persisted exempt state, not
// the cached failure (until now only a restart cleared it).
func TestDomainVerifierExemptAfterHTTPCheck(t *testing.T) {
	chk := newScriptedDNS()
	chk.set("shop.example.org", core.DomainDNSInvalid, "192.0.2.99")
	m, _, st, _ := newDNSTestManager(t, chk, false)
	sync1(t, m)
	verify(t, m)
	load := func() core.Domain {
		ds, err := st.System().AllDomains(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range ds {
			if strings.EqualFold(d.Hostname, "shop.example.org") {
				return d
			}
		}
		t.Fatal("domain missing")
		return core.Domain{}
	}
	if got := m.DomainDNSState(load()); got == nil || got.Status != core.DomainDNSInvalid {
		t.Fatalf("before = %+v", got)
	}
	m.verifier.setExempt(map[string]bool{"shop.example.org": true})
	if got := m.DomainDNSState(load()); got != nil && got.Status == core.DomainDNSInvalid {
		t.Fatalf("cached HTTP failure shadows the exemption: %+v", got)
	}
	verify(t, m)
	m.verifier.mu.Lock()
	_, cached := m.verifier.hosts["shop.example.org"]
	m.verifier.mu.Unlock()
	if cached {
		t.Fatal("the exempt host keeps its HTTP check state")
	}
	if got := m.DomainDNSState(load()); got != nil && got.Status == core.DomainDNSInvalid {
		t.Fatalf("after = %+v", got)
	}
}

// Concurrent Refreshes of one hostname share one check: repeated clicks (or a script) must not
// take every worker slot of the verifier, which checks every organization's domains.
func TestRefreshCoalescesConcurrentChecks(t *testing.T) {
	chk := newScriptedDNS()
	chk.block = make(chan struct{})
	m, _, _, _ := newDNSTestManager(t, chk, false)
	sync1(t, m)
	chk.set("shop.example.org", core.DomainDNSValid, "203.0.113.1")
	d1 := core.Domain{ID: "d1", OrgID: "org1", Hostname: "shop.example.org"}
	const n = 20
	var wg sync.WaitGroup
	res := make([]*core.DomainDNS, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i], errs[i] = m.RefreshDomainDNS(context.Background(), d1)
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		chk.mu.Lock()
		c := len(chk.calls)
		chk.mu.Unlock()
		if c > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // let every caller arrive
	close(chk.block)
	wg.Wait()
	if calls := chk.takeCalls(); len(calls) != 1 {
		t.Fatalf("%d checks for %d concurrent refreshes, want 1", len(calls), n)
	}
	for i := range n {
		if errs[i] != nil || res[i] == nil || res[i].Status != core.DomainDNSValid {
			t.Fatalf("caller %d: %+v, %v", i, res[i], errs[i])
		}
	}
}
