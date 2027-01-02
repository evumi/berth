package edge

import (
	"context"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/wafplugin"
	"github.com/evumi/berth/internal/core"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	// Aligned to a window start for every window the tests use (60 s, 10 s), so the numbers
	// below are easy to follow.
	return &fakeClock{t: time.Unix(1_800_000_000, 0)}
}
func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func ip(s string) netip.Addr { return netip.MustParseAddr(s) }

func TestWAFRateLimiterLimitAndWindowReset(t *testing.T) {
	clk := newFakeClock()
	l := newWAFRateLimiter(clk.Now)
	c := ip("203.0.113.5")
	for i := 1; i <= 3; i++ {
		if limited, _ := l.hit("", 1, 3, 10, c); limited {
			t.Fatalf("request %d limited", i)
		}
	}
	limited, retry := l.hit("", 1, 3, 10, c)
	if !limited {
		t.Fatal("4th request in the window not limited")
	}
	if retry < 1 || retry > 20 {
		t.Fatalf("retry-after %d", retry)
	}
	// Refused requests are not counted: the count stays at the limit however often it is hit.
	for range 50 {
		l.hit("", 1, 3, 10, c)
	}
	// One full window later the earlier window still weighs (3 of 3 admitted there), so the
	// client is admitted again once enough of it has slid out, not at the boundary itself.
	clk.Advance(10 * time.Second)
	if limited, _ := l.hit("", 1, 3, 10, c); !limited {
		t.Fatal("the whole earlier window still counts at the boundary")
	}
	clk.Advance(4 * time.Second) // 40% in: 3*0.6 + 1 = 2.8 <= 3
	if limited, _ := l.hit("", 1, 3, 10, c); limited {
		t.Fatal("not admitted after part of the window slid out")
	}
	// Two windows of silence: a clean slate.
	clk.Advance(30 * time.Second)
	for i := 1; i <= 3; i++ {
		if limited, _ := l.hit("", 1, 3, 10, c); limited {
			t.Fatalf("request %d after a quiet period limited", i)
		}
	}
	if limited, _ := l.hit("", 1, 3, 10, c); !limited {
		t.Fatal("limit not enforced again")
	}
}

// The retry-after the limiter gives is honest: waiting that long gets the next request through,
// waiting a second less does not (apart from the rounding up).
func TestWAFRateLimiterRetryAfter(t *testing.T) {
	for _, tt := range []struct{ requests, window int }{{10, 60}, {1, 30}, {5, 60}, {600, 60}, {3, 10}} {
		t.Run(fmt.Sprintf("%dper%d", tt.requests, tt.window), func(t *testing.T) {
			clk := newFakeClock()
			l := newWAFRateLimiter(clk.Now)
			c := ip("198.51.100.7")
			for range tt.requests {
				l.hit("", 1, tt.requests, tt.window, c)
			}
			clk.Advance(time.Duration(tt.window) * time.Second / 3)
			limited, retry := l.hit("", 1, tt.requests, tt.window, c)
			if !limited {
				t.Fatal("not limited")
			}
			if retry < 1 || retry > 2*tt.window {
				t.Fatalf("retry-after %d out of range", retry)
			}
			clk.Advance(time.Duration(retry) * time.Second)
			if limited, _ := l.hit("", 1, tt.requests, tt.window, c); limited {
				t.Fatalf("still limited after the advised %d s", retry)
			}
		})
	}
}

func TestWAFRateLimiterSeparateKeys(t *testing.T) {
	clk := newFakeClock()
	l := newWAFRateLimiter(clk.Now)
	a, b := ip("203.0.113.1"), ip("203.0.113.2")
	l.hit("", 1, 1, 60, a)
	if limited, _ := l.hit("", 1, 1, 60, a); !limited {
		t.Fatal("a not limited")
	}
	if limited, _ := l.hit("", 1, 1, 60, b); limited {
		t.Fatal("another client shares a's count")
	}
	if limited, _ := l.hit("", 2, 1, 60, a); limited {
		t.Fatal("another rule shares the count")
	}
	// Editing the limit starts again: the count is under the old numbers.
	if limited, _ := l.hit("", 1, 2, 60, a); limited {
		t.Fatal("a changed limit kept the old count")
	}
	// IPv4-mapped IPv6 is the same client as its IPv4 address.
	if limited, _ := l.hit("", 1, 1, 60, ip("::ffff:203.0.113.1")); !limited {
		t.Fatal("mapped address counted separately")
	}
	// IPv6 clients are a /56: a rotated low half and another /64 of the same /56 are the same
	// client (a /56 holder cannot multiply the limit by hopping /64s), another /56 is not.
	l.hit("", 3, 1, 60, ip("2001:db8:1:200::1"))
	if limited, _ := l.hit("", 3, 1, 60, ip("2001:db8:1:200:ffff::9")); !limited {
		t.Fatal("same /64 counted separately")
	}
	if limited, _ := l.hit("", 3, 1, 60, ip("2001:db8:1:2ff::1")); !limited {
		t.Fatal("another /64 of the same /56 counted separately")
	}
	if limited, _ := l.hit("", 3, 1, 60, ip("2001:db8:1:300::1")); limited {
		t.Fatal("another /56 shares the count")
	}
	// No address, no limit: everyone would share one count.
	for range 5 {
		if limited, _ := l.hit("", 4, 1, 60, netip.Addr{}); limited {
			t.Fatal("unknown client limited")
		}
	}
}

func TestWAFRateLimiterEvictionBound(t *testing.T) {
	clk := newFakeClock()
	l := newWAFRateLimiter(clk.Now)
	capacity := l.perShard * wafRateShards
	fill := func(base, n int) {
		for i := range n {
			n := base + i
			l.hit("", 1, 100, 60, netip.AddrFrom4([4]byte{10, byte(n >> 16), byte(n >> 8), byte(n)}))
		}
	}
	fill(0, capacity*2)
	if got := l.Keys(); got > capacity {
		t.Fatalf("%d keys held, bound %d", got, capacity)
	}
	if l.Overflow() == 0 {
		t.Fatal("no overflow counted past the bound")
	}
	// A client the table is full for is let through, not refused.
	if limited, _ := l.hit("", 1, 1, 60, ip("192.0.2.1")); limited {
		t.Fatal("a key with no room was limited")
	}
	// Expired records make room: after two quiet windows a shard purges them on demand.
	clk.Advance(3 * time.Minute)
	before := l.Overflow()
	fill(capacity*2, 1000)
	if l.Overflow() != before {
		t.Fatalf("expired keys were not purged: overflow +%d", l.Overflow()-before)
	}
	if got := l.Keys(); got > capacity {
		t.Fatalf("%d keys held, bound %d", got, capacity)
	}
}

func TestWAFRateLimiterConcurrent(t *testing.T) {
	clk := newFakeClock()
	l := newWAFRateLimiter(clk.Now)
	const limit, workers, perWorker = 100, 16, 100
	var admitted atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWorker {
				// One shared client (the limit must hold exactly) and own clients (no cross talk).
				if limited, _ := l.hit("", 1, limit, 60, ip("203.0.113.9")); !limited {
					admitted.Add(1)
				}
				if limited, _ := l.hit("", 2, 1000, 60, netip.AddrFrom4([4]byte{10, 0, byte(w), byte(i)})); limited {
					t.Error("own client limited")
				}
			}
		}()
	}
	wg.Wait()
	if got := admitted.Load(); got != limit {
		t.Fatalf("%d admitted for a limit of %d", got, limit)
	}
}

// ---- through the edge ----

func rateRule(code int, action string, requests, window int, cs ...core.WAFCondition) core.WAFRule {
	r := rule(code, action, cs...)
	r.Rate = &core.WAFRate{Requests: requests, WindowSeconds: window}
	return r
}

func rated(srv *Server, e *hostEntry, path, remote string) (*httptest.ResponseRecorder, bool) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "http://example.com"+path, nil)
	r.RemoteAddr = remote + ":4000"
	return w, srv.inspectWAF(w, r, e, "rid")
}

func TestInspectWAFRateLimitBlocks429(t *testing.T) {
	clk := newFakeClock()
	f := &countingWAF{fakeWAF: fakeWAF{action: "allow"}}
	srv := New(Config{WAF: f, Now: clk.Now})
	e := hostWith(t, srv, true, false, rateRule(970010, "block", 2, 60, pc("equals", false, "/login")))
	for i := 1; i <= 2; i++ {
		if w, ok := rated(srv, e, "/login", "203.0.113.5"); !ok || w.Code != 200 {
			t.Fatalf("request %d refused: %d", i, w.Code)
		}
	}
	w, ok := rated(srv, e, "/login", "203.0.113.5")
	if ok || w.Code != 429 {
		t.Fatalf("3rd request: ok=%v code=%d", ok, w.Code)
	}
	if ra, err := strconv.Atoi(w.Header().Get("Retry-After")); err != nil || ra < 1 || ra > 120 {
		t.Fatalf("Retry-After %q", w.Header().Get("Retry-After"))
	}
	if !strings.Contains(w.Body.String(), "WAF_RATE_LIMITED") || w.Header().Get("X-Berth-Error") != "WAF_RATE_LIMITED" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("not the standard error page: %v %s", w.Header(), w.Body.String())
	}
	// JSON clients get the JSON form of the same page.
	jr := httptest.NewRequest("POST", "http://example.com/login", nil)
	jr.Header.Set("Accept", "application/json")
	jr.RemoteAddr = "203.0.113.5:1"
	jw := httptest.NewRecorder()
	srv.inspectWAF(jw, jr, e, "rid")
	if jw.Code != 429 || !strings.Contains(jw.Body.String(), `"code":"WAF_RATE_LIMITED"`) {
		t.Fatalf("json %d %s", jw.Code, jw.Body.String())
	}
	// The engine never saw the refused requests; the event and counter record them.
	if f.blocked != 2 {
		t.Fatalf("blocked counter %d", f.blocked)
	}
	if len(f.events) < 1 || f.events[0].Action != "block" || f.events[0].Matches[0].RuleID != 970010 {
		t.Fatalf("events %+v", f.events)
	}
	// Another client and another path are unaffected; non-matching requests are not counted.
	if _, ok := rated(srv, e, "/login", "203.0.113.6"); !ok {
		t.Fatal("another client limited")
	}
	for range 20 {
		if _, ok := rated(srv, e, "/home", "203.0.113.5"); !ok {
			t.Fatal("a request the conditions do not match was limited")
		}
	}
	// Time brings the client back.
	clk.Advance(2 * time.Minute)
	if _, ok := rated(srv, e, "/login", "203.0.113.5"); !ok {
		t.Fatal("still limited after the window")
	}
}

func TestInspectWAFRateLimitLogModeOnlyRecords(t *testing.T) {
	for _, tt := range []struct {
		name   string
		block  bool // the environment blocks
		action string
	}{{"log rule in a blocking environment", true, "log"}, {"block rule in a log environment", false, "block"}} {
		t.Run(tt.name, func(t *testing.T) {
			clk := newFakeClock()
			f := &countingWAF{fakeWAF: fakeWAF{action: "allow"}}
			srv := New(Config{WAF: f, Now: clk.Now})
			e := hostWith(t, srv, tt.block, false, rateRule(970010, tt.action, 2, 60, pc("under", false, "/api")))
			for i := range 6 {
				w, ok := rated(srv, e, "/api/x", "203.0.113.5")
				if !ok || w.Code != 200 || w.Header().Get("Retry-After") != "" {
					t.Fatalf("request %d: ok=%v code=%d", i, ok, w.Code)
				}
			}
			// Hits 3..6 are recorded as log events, none counted as a block.
			if f.blocked != 0 || f.logged != 4 {
				t.Fatalf("blocked=%d logged=%d", f.blocked, f.logged)
			}
			logs := 0
			for _, ev := range f.events {
				if ev.Action != "log" || len(ev.Matches) == 0 || ev.Matches[0].RuleID != 970010 {
					t.Fatalf("event %+v", ev)
				}
				logs++
			}
			if logs != 4 {
				t.Fatalf("%d events", logs)
			}
		})
	}
}

// The limiter state belongs to the server, so a route-table update with the same rule keeps
// each client's count, and one with a changed limit starts again.
func TestInspectWAFRateLimitSurvivesTableUpdate(t *testing.T) {
	clk := newFakeClock()
	f := &countingWAF{fakeWAF: fakeWAF{action: "allow"}}
	srv := New(Config{WAF: f, Now: clk.Now})
	mk := func(requests int) *hostEntry {
		return hostWith(t, srv, true, false, rateRule(970010, "block", requests, 60, pc("equals", false, "/login")))
	}
	e := mk(2)
	rated(srv, e, "/login", "203.0.113.5")
	rated(srv, e, "/login", "203.0.113.5")
	e = mk(2) // same rule, new table
	if _, ok := rated(srv, e, "/login", "203.0.113.5"); ok {
		t.Fatal("a table update reset the count")
	}
	e = mk(3) // edited limit
	if _, ok := rated(srv, e, "/login", "203.0.113.5"); !ok {
		t.Fatal("an edited rule kept the old count")
	}
}

// Behind Cloudflare the client is the address the edge resolved, not the connecting one.
func TestInspectWAFRateLimitUsesResolvedClientIP(t *testing.T) {
	clk := newFakeClock()
	f := &countingWAF{fakeWAF: fakeWAF{action: "allow"}}
	srv := New(Config{WAF: f, Now: clk.Now})
	e := hostWith(t, srv, true, false, rateRule(970010, "block", 1, 60, pc("equals", false, "/login")))
	send := func(remote, xff string) bool {
		r := httptest.NewRequest("POST", "http://example.com/login", nil)
		r.RemoteAddr = remote + ":1"
		if xff != "" {
			r.Header.Set("CF-Connecting-IP", xff)
			r.Header.Set("X-Forwarded-For", xff)
		}
		return srv.inspectWAF(httptest.NewRecorder(), r, e, "rid")
	}
	// Untrusted peers cannot choose their own client address with a header.
	if !send("203.0.113.5", "") || send("203.0.113.5", "198.51.100.1") {
		t.Fatal("a spoofed header reset or shifted the count")
	}
	if !send("203.0.113.6", "") {
		t.Fatal("another peer shares a count")
	}
}

func TestInspectWAFRateRuleOrderAndScope(t *testing.T) {
	clk := newFakeClock()
	f := &countingWAF{fakeWAF: fakeWAF{action: "allow"}}
	srv := New(Config{WAF: f, Now: clk.Now})
	// A block rule ahead of the rate rule answers 403 and the rate rule does not count.
	e := hostWith(t, srv, true, false,
		rule(970001, "block", pc("equals", false, "/blocked")),
		rateRule(970002, "block", 1, 60, pc("under", false, "/")))
	w, ok := rated(srv, e, "/blocked", "203.0.113.5")
	if ok || w.Code != 403 {
		t.Fatalf("code %d", w.Code)
	}
	if _, ok := rated(srv, e, "/other", "203.0.113.5"); !ok {
		t.Fatal("the rate rule counted a request an earlier rule blocked")
	}
	if w, ok := rated(srv, e, "/other", "203.0.113.5"); ok || w.Code != 429 {
		t.Fatalf("2nd request: %d", w.Code)
	}
}

// Scope is applied where the profile is built: a previews-only rate rule is not in a
// production profile, so the edge never counts for it.
func TestRateRuleScopeInProfile(t *testing.T) {
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled, s.Previews.Enabled = true, true
	r := rateRule(970001, "block", 1, 60, pc("equals", false, "/login"))
	r.Scope, r.Name, r.ID = "previews", "x", "wfr_1"
	s.Rules, s.NextRuleCode = []core.WAFRule{r}, 970002
	if prof := core.EffectiveWAF(p, s, core.EnvProduction, nil); len(prof.Rules) != 0 {
		t.Fatalf("production profile carries a previews rule: %+v", prof.Rules)
	}
	prof := core.EffectiveWAF(p, s, core.EnvPreview, nil)
	if len(prof.Rules) != 1 || prof.Rules[0].Rate == nil || prof.Rules[0].Rate.Requests != 1 {
		t.Fatalf("preview profile: %+v", prof.Rules)
	}
}

func TestEdgeMetricsIncludeRateLimiter(t *testing.T) {
	srv := New(Config{})
	var b strings.Builder
	srv.writeMetrics(&b)
	for _, want := range []string{"edge_waf_rate_keys 0", "edge_waf_rate_overflow_total 0"} {
		if !strings.Contains(b.String(), want) {
			t.Fatalf("metrics lack %q:\n%s", want, b.String())
		}
	}
}

// A scanner hammering a rate-limited path leaves one event with a count, not a queue full of
// them (finding W3), and the node's block counter still counts every refused request.
func TestRateLimitedBurstIsOneEvent(t *testing.T) {
	clk := newFakeClock()
	m := wafplugin.New(context.Background(), wafplugin.Config{DataDir: t.TempDir(), Version: "v1.0.0"})
	defer m.Close()
	srv := New(Config{WAF: m, Now: clk.Now})
	e := hostWith(t, srv, true, false, rateRule(970010, "block", 2, 60, pc("equals", false, "/login")))
	const burst = 500
	for range burst {
		if w, ok := rated(srv, e, "/login", "203.0.113.5"); !ok && w.Code != 429 {
			t.Fatalf("code %d", w.Code)
		}
		clk.Advance(time.Millisecond)
	}
	events := m.Events()
	if len(events) != 1 || events[0].Action != "block" || events[0].Count != burst-2 || events[0].Matches[0].RuleID != 970010 {
		t.Fatalf("%d events: %+v", len(events), events)
	}
	st := m.Status()
	if st.Blocked != burst-2 || st.Dropped != 0 {
		t.Fatalf("blocked %d dropped %d", st.Blocked, st.Dropped)
	}
}

// A node with no plugin (rules only) judges custom rules itself. The requests that pass them
// reach the engine step, which has no engine: that is neither an inspection nor a failure, so a
// healthy rules-only node does not show every request as a failed inspection.
func TestRulesOnlyNodeCountsNoInspectionsOrFailures(t *testing.T) {
	clk := newFakeClock()
	m := wafplugin.New(context.Background(), wafplugin.Config{DataDir: t.TempDir(), Version: "v1.0.0"})
	defer m.Close()
	srv := New(Config{WAF: m, Now: clk.Now})
	e := hostWith(t, srv, true, false, rateRule(970010, "block", 1000, 60, pc("equals", false, "/login")), rule(970011, "block", pc("equals", false, "/admin")))
	for range 20 {
		if w, ok := rated(srv, e, "/home", "203.0.113.5"); !ok || w.Code != 200 {
			t.Fatalf("an unmatched request was refused: %d", w.Code)
		}
	}
	for range 5 {
		if w, ok := rated(srv, e, "/admin", "203.0.113.5"); ok || w.Code != 403 {
			t.Fatalf("a rule block: ok=%v code=%d", ok, w.Code)
		}
	}
	st := m.Status()
	if st.Inspections != 0 || st.Failures != 0 || st.Timeouts != 0 {
		t.Fatalf("a rules-only node counted engine work: %+v", st)
	}
	if st.Blocked != 5 {
		t.Fatalf("rule blocks %d, want 5", st.Blocked)
	}
}
