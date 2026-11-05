package waf

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// fakeCloudflareTransport answers every request (regardless of URL/host) the same way, so
// refreshRanges's hardcoded Cloudflare URL can be exercised without a real network call.
type fakeCloudflareTransport struct {
	status int
	body   []byte
	err    error
	calls  int
}

func (f *fakeCloudflareTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &http.Response{StatusCode: f.status, Body: io.NopCloser(bytes.NewReader(f.body)), Header: make(http.Header)}, nil
}

func rangesDoc(ipv4, ipv6 []string) []byte {
	b, _ := json.Marshal(map[string]any{"success": true, "result": map[string]any{"ipv4_cidrs": ipv4, "ipv6_cidrs": ipv6}})
	return b
}

type fakeRoutes struct {
	called      int
	deadline    time.Time
	hasDeadline bool
}

func (f *fakeRoutes) RefreshRoutes(ctx context.Context) error {
	f.called++
	f.deadline, f.hasDeadline = ctx.Deadline()
	return nil
}

func newTestManager(t *testing.T, transport http.RoundTripper, routes *fakeRoutes) *Manager {
	t.Helper()
	db := memstore.New()
	cfg := Config{Store: db, Edge: emptyEdge{}, HTTP: &http.Client{Transport: transport}}
	if routes != nil {
		cfg.Routes = routes
	}
	return New(cfg)
}

// A list that lost more than half its ranges looks like a bad or truncated fetch, not Cloudflare
// actually shedding most of their network in one update. The previous, good list must survive.
func TestRefreshRangesRejectsDrasticShrink(t *testing.T) {
	routes := &fakeRoutes{}
	full := defaultRanges().CIDRs // 15 IPv4 + 7 IPv6 = 22 entries, both families present
	tr := &fakeCloudflareTransport{}
	m := newTestManager(t, tr, routes)
	m.mu.Lock()
	before := m.ranges // the built-in default list, seeded by New
	m.mu.Unlock()

	// Shrink to under half of that (22/2 = 11): keep both families represented (5 IPv4 + 2
	// IPv6 = 7), so this fails the shrink guard specifically, not validRanges's own
	// family-presence check.
	tr.status, tr.body = 200, rangesDoc(full[:5], full[15:17])
	m.refreshRanges(context.Background())

	if tr.calls != 1 {
		t.Fatalf("fetch called %d times, want 1", tr.calls)
	}
	if routes.called != 0 {
		t.Fatal("routes must not be refreshed when the shrunken list is rejected")
	}
	m.mu.Lock()
	got := m.ranges
	m.mu.Unlock()
	if len(got.CIDRs) != len(before.CIDRs) || got.Source != before.Source {
		t.Fatalf("ranges changed despite a rejected shrink: %+v", got)
	}
	if got.Error == "" {
		t.Fatal("a rejected shrink should be recorded as an error, not silently ignored")
	}
}

// A real, modest update (or the first-ever fetch) must still go through.
func TestRefreshRangesAcceptsModestChange(t *testing.T) {
	routes := &fakeRoutes{}
	full := defaultRanges().CIDRs
	// Drop a couple of ranges relative to the built-in default, not more than half: legitimate.
	tr := &fakeCloudflareTransport{status: 200, body: rangesDoc(full[:13], full[15:])}
	m := newTestManager(t, tr, routes)

	m.refreshRanges(context.Background())

	m.mu.Lock()
	got := m.ranges
	m.mu.Unlock()
	if got.Source != "fetched" || len(got.CIDRs) != 20 {
		t.Fatalf("legitimate update was not applied: %+v", got)
	}
	if routes.called != 1 {
		t.Fatalf("routes refreshed %d times, want 1", routes.called)
	}
}

func TestSyncRefreshesRangesWhenWAFDisabled(t *testing.T) {
	full := defaultRanges().CIDRs
	tr := &fakeCloudflareTransport{status: 200, body: rangesDoc(full[:13], full[15:])}
	routes := &fakeRoutes{}
	m := newTestManager(t, tr, routes)
	m.sync(context.Background())
	if tr.calls != 1 || routes.called != 1 {
		t.Fatalf("fetches = %d, route refreshes = %d; want one each", tr.calls, routes.called)
	}
	out, err := m.EdgeInput(context.Background(), nil)
	if err != nil || out.ClientIPPolicy == nil || len(out.ClientIPPolicy.TrustedCIDRs) != 20 {
		t.Fatalf("updated policy = %+v, error = %v", out, err)
	}
}

// The route refresh after a successful fetch must run under its own context, not the fetch's
// short (10 s) deadline: route refresh can legitimately take longer, touching every domain.
func TestRefreshRangesRouteRefreshHasItsOwnDeadline(t *testing.T) {
	routes := &fakeRoutes{}
	full := defaultRanges().CIDRs
	tr := &fakeCloudflareTransport{status: 200, body: rangesDoc(full[:15], full[15:])}
	m := newTestManager(t, tr, routes)

	m.refreshRanges(context.Background())

	if routes.called != 1 {
		t.Fatalf("routes refreshed %d times, want 1", routes.called)
	}
	if !routes.hasDeadline {
		t.Fatal("route refresh should still be bounded, just not by the fetch's deadline")
	}
	// Comfortably more than the fetch's 10 s budget: proves it is a separate, longer-lived
	// context rather than the same one the Cloudflare fetch was bounded by.
	if time.Until(routes.deadline) < 15*time.Second {
		t.Fatalf("route refresh deadline is %s out, looks reused from the fetch's 10s budget", time.Until(routes.deadline))
	}
}
