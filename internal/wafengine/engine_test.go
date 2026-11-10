package wafengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/corazawaf/coraza/v3"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

func profileWithThreshold(n int) core.WAFProfile {
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.Production.Mode = "block"
	s.AnomalyThreshold = n
	return *core.EffectiveWAF(p, s, core.EnvProduction, nil)
}

func testProfile() core.WAFProfile {
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.Production.Mode = "block"
	return *core.EffectiveWAF(p, s, core.EnvProduction, nil)
}
func TestInspectionAndScopedExclusions(t *testing.T) {
	tests := []struct {
		name, path, query, body, mode string
		xs                            []core.WAFExclusion
		want                          string
	}{
		{name: "clean", path: "/api/items", query: "page=2", want: "allow"},
		{name: "SQL injection", path: "/api/items", query: "id=" + url.QueryEscape("1' OR '1'='1"), want: "block"},
		{name: "XSS JSON", path: "/api/posts", body: `{"content":"<script>alert(1)</script>"}`, want: "block"},
		{name: "log only", path: "/api/items", query: "id=" + url.QueryEscape("1' OR '1'='1"), mode: "log", want: "log"},
		{name: "excluded path", path: "/api/posts", query: "content=" + url.QueryEscape("<script>alert(1)</script>"), xs: []core.WAFExclusion{{RuleID: 941100, PathPrefix: "/api/posts", Target: "ARGS:content"}, {RuleID: 941110, PathPrefix: "/api/posts", Target: "ARGS:content"}, {RuleID: 941160, PathPrefix: "/api/posts", Target: "ARGS:content"}, {RuleID: 941390, PathPrefix: "/api/posts", Target: "ARGS:content"}}, want: "allow"},
	}
	tests = append(tests, tests[len(tests)-1])
	tests[len(tests)-1].name = "outside excluded prefix"
	tests[len(tests)-1].path = "/other"
	tests[len(tests)-1].want = "block"
	// A prefix containing regexp metacharacters (QuoteMeta backslash-escapes them) must still
	// suppress the rule inside the prefix and keep blocking outside it. Coraza only unescapes
	// \" in quoted strings, so doubling backslashes (as opposed to just the quote delimiter)
	// leaves a literal backslash in the compiled @rx and the exclusion never matches.
	for _, prefix := range []string{"/api.v2/posts", "/api(v2)/posts"} {
		xs := []core.WAFExclusion{{RuleID: 941100, PathPrefix: prefix, Target: "ARGS:content"}, {RuleID: 941110, PathPrefix: prefix, Target: "ARGS:content"}, {RuleID: 941160, PathPrefix: prefix, Target: "ARGS:content"}, {RuleID: 941390, PathPrefix: prefix, Target: "ARGS:content"}}
		tests = append(tests,
			struct {
				name, path, query, body, mode string
				xs                             []core.WAFExclusion
				want                           string
			}{name: "excluded metachar prefix " + prefix, path: prefix, query: "content=" + url.QueryEscape("<script>alert(1)</script>"), xs: xs, want: "allow"},
			struct {
				name, path, query, body, mode string
				xs                             []core.WAFExclusion
				want                           string
			}{name: "outside metachar prefix " + prefix, path: "/other", query: "content=" + url.QueryEscape("<script>alert(1)</script>"), xs: xs, want: "block"},
		)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := New("test", 2)
			p := testProfile()
			p.Block = tt.mode != "log"
			p.Exclusions = tt.xs
			if _, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
				t.Fatal(err)
			}
			r := wafwire.Request{ProfileID: p.ID, Method: "GET", URI: tt.path, Protocol: "HTTP/1.1", Host: "example.com", ClientIP: "203.0.113.1", Headers: http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"text/html"}}}
			if tt.query != "" {
				r.URI += "?" + tt.query
			}
			if tt.body != "" {
				r.Method = "POST"
				r.Body = []byte(tt.body)
				r.Headers.Set("Content-Type", "application/json")
			}
			v, err := e.Inspect(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			if v.Action != tt.want {
				t.Fatalf("action=%s want=%s matches=%+v", v.Action, tt.want, v.Matches)
			}
		})
	}
}
func TestProfileAndWorkBounds(t *testing.T) {
	e := New("test", 1)
	ps := make([]core.WAFProfile, wafwire.MaxProfiles+1)
	if _, err := e.Configure(context.Background(), ps); err == nil {
		t.Fatal("unbounded profiles")
	}
	p := testProfile()
	if _, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
		t.Fatal(err)
	}
	e.slots <- struct{}{}
	if _, err := e.Inspect(context.Background(), wafwire.Request{ProfileID: p.ID}); err == nil {
		t.Fatal("busy should fail")
	}
	<-e.slots
	p2 := p
	p2.Block = false
	// Same id, different content (a hash collision stand-in): a soft per-profile failure, not
	// a hard error — the engine keeps serving every other profile.
	if failed, err := e.Configure(context.Background(), []core.WAFProfile{p2}); err != nil || len(failed) != 1 {
		t.Fatalf("profile identity reuse should be a reported failure, not accepted or a hard error: failed=%v err=%v", failed, err)
	}
	if _, err := e.Inspect(context.Background(), wafwire.Request{ProfileID: p.ID, URI: "/" + strings.Repeat("x", 17000)}); err == nil {
		t.Fatal("oversized URI accepted")
	}
}

// A caller with a deadline should wait out a brief burst above the configured concurrency
// rather than being rejected the instant every slot is busy.
func TestInspectWaitsForSlotWithinDeadline(t *testing.T) {
	e := New("test", 1)
	p := testProfile()
	if _, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
		t.Fatal(err)
	}
	req := wafwire.Request{ProfileID: p.ID, Method: "GET", URI: "/", Protocol: "HTTP/1.1", Host: "example.com", Headers: http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"text/html"}}}

	e.slots <- struct{}{} // occupy the only slot
	go func() {
		time.Sleep(30 * time.Millisecond)
		<-e.slots // release it shortly after, well within the deadline below
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := e.Inspect(ctx, req); err != nil {
		t.Fatalf("Inspect should have waited for the freed slot: %v", err)
	}

	// A deadline shorter than the wait must still time out rather than hang forever.
	e.slots <- struct{}{}
	defer func() { <-e.slots }()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if _, err := e.Inspect(ctx2, req); err == nil {
		t.Fatal("Inspect should have timed out waiting for a slot")
	}
}
func TestResponsePhaseAndTransactionLifecycle(t *testing.T) {
	for _, block := range []bool{true, false} {
		e := New("test", 2)
		defer e.Close()
		p := testProfile()
		p.ResponseHeaders = true
		p.Paranoia = 2
		p.Block = block
		if _, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
			t.Fatal(err)
		}
		token := strings.Repeat("a", 64)
		req := wafwire.Request{ProfileID: p.ID, Transaction: token, Method: "GET", URI: "/", Protocol: "HTTP/1.1", Host: "example.com", Headers: http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"text/html"}}}
		if _, err := e.Inspect(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		// Profile replacement must leave the outstanding response transaction intact.
		if _, err := e.Configure(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		v, err := e.InspectResponse(context.Background(), wafwire.Response{ProfileID: p.ID, Transaction: token, Status: 500, Protocol: "HTTP/1.1", Headers: http.Header{"Content-Type": {"text/plain"}}})
		if err != nil {
			t.Fatal(err)
		}
		want := "log"
		if block {
			want = "block"
		}
		if v.Action != want {
			t.Fatalf("phase3 %s want %s %+v", v.Action, want, v.Matches)
		}
		if len(e.pending) != 0 {
			t.Fatal("transaction retained after response")
		}
		if _, err = e.InspectResponse(context.Background(), wafwire.Response{ProfileID: p.ID, Transaction: token, Status: 200}); err == nil {
			t.Fatal("replayed transaction")
		}
		if _, err = e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
			t.Fatal(err)
		}
		if _, err = e.Inspect(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		e.Release(wafwire.Release{Transaction: token, ProfileID: p.ID})
		e.Release(wafwire.Release{Transaction: token, ProfileID: p.ID})
		if len(e.pending) != 0 {
			t.Fatal("release leaked")
		}
	}
}
func TestResponseCapacityExpiryAndCancellation(t *testing.T) {
	e := New("test", 1)
	defer e.Close()
	p := testProfile()
	p.ResponseHeaders = true
	if _, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
		t.Fatal(err)
	}
	request := func(token string) error {
		_, err := e.Inspect(context.Background(), wafwire.Request{Transaction: token, ProfileID: p.ID, Method: "GET", URI: "/", Protocol: "HTTP/1.1", Host: "example.com", Headers: http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"text/html"}}})
		return err
	}
	for i := 0; i < e.maxPending; i++ {
		if err := request(fmt.Sprintf("%064x", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := request(strings.Repeat("f", 64)); err == nil {
		t.Fatal("unbounded retained transactions")
	}
	token := fmt.Sprintf("%064x", 0)
	v := e.pending[token]
	v.expires = time.Now().Add(-time.Second)
	e.pending[token] = v
	e.Reap()
	if len(e.pending) != e.maxPending-1 {
		t.Fatal("expiry did not release transaction")
	}
	if _, err := e.InspectResponse(context.Background(), wafwire.Response{Transaction: token, ProfileID: p.ID, Status: 200}); err == nil {
		t.Fatal("expired transaction allowed")
	}
	token = fmt.Sprintf("%064x", 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := e.InspectResponse(ctx, wafwire.Response{Transaction: token, ProfileID: p.ID, Status: 200}); err == nil {
		t.Fatal("cancelled response inspected")
	}
	if len(e.pending) != e.maxPending-2 {
		t.Fatal("cancelled transaction leaked")
	}
}

// A profile that fails to compile must not take every other profile in the same /configure
// down with it, and must never make the HTTP call itself a non-200 (which the agent would
// otherwise treat as a transport-level failure worth restarting the process over).
func TestConfigurePartialFailureAppliesGoodProfiles(t *testing.T) {
	orig := compile
	defer func() { compile = orig }()

	good := profileWithThreshold(5)
	bad := profileWithThreshold(6)
	// There is no real profile that passes Validate yet fails Coraza/CRS compilation, so inject
	// the failure for exactly the "bad" profile via the test hook.
	compile = func(p core.WAFProfile) (coraza.WAF, error) {
		if p.ID == bad.ID {
			return nil, errors.New("injected compile failure")
		}
		return orig(p)
	}

	e := New("test", 2)
	failed, err := e.Configure(context.Background(), []core.WAFProfile{good, bad})
	if err != nil {
		t.Fatalf("a per-profile failure must not be a hard error: %v", err)
	}
	if len(failed) != 1 || failed[0].ProfileID != bad.ID {
		t.Fatalf("failed = %+v, want exactly the bad profile", failed)
	}

	req := func(id string) wafwire.Request {
		return wafwire.Request{ProfileID: id, Method: "GET", URI: "/", Protocol: "HTTP/1.1", Host: "example.com", Headers: http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"text/html"}}}
	}
	if v, err := e.Inspect(context.Background(), req(good.ID)); err != nil || v.Action != "allow" {
		t.Fatalf("good profile should be active: v=%+v err=%v", v, err)
	}
	if _, err := e.Inspect(context.Background(), req(bad.ID)); err == nil {
		t.Fatal("rejected profile should not be active")
	}

	// The same call over the local HTTP protocol must answer 200 with the failure in the body,
	// not a non-200 that the agent's Client.Call would turn into a transport-level error.
	e2 := New("test", 2)
	body, _ := json.Marshal(wafwire.Configure{Profiles: []core.WAFProfile{good, bad}})
	w := httptest.NewRecorder()
	e2.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/configure", bytes.NewReader(body)))
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body)
	}
	var result wafwire.ConfigureResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Failed) != 1 || result.Failed[0].ProfileID != bad.ID {
		t.Fatalf("response body failed = %+v, want exactly the bad profile", result.Failed)
	}
}

// The engine keeps as many transactions for response inspection as its memory budget allows
// (GOMEMLIMIT, set by the agent), the same number the agent admits: it used to be 128 whatever
// the budget, so a node given more memory still refused the 129th request in flight.
func TestResponseTransactionsFollowTheMemoryBudget(t *testing.T) {
	old := debug.SetMemoryLimit(-1)
	defer debug.SetMemoryLimit(old)
	for _, tt := range []struct{ mb, want int }{{0, 128}, {64, 128}, {256, 128}, {1024, 512}, {4096, 2048}} {
		if tt.mb == 0 {
			debug.SetMemoryLimit(math.MaxInt64)
		} else {
			debug.SetMemoryLimit(int64(tt.mb) << 20)
		}
		if got := New("test", 1).maxPending; got != tt.want || got != wafwire.ResponseTransactions(tt.mb) {
			t.Errorf("%d MiB: engine keeps %d transactions, want %d (agent admits %d)", tt.mb, got, tt.want, wafwire.ResponseTransactions(tt.mb))
		}
	}
	debug.SetMemoryLimit(1024 << 20)
	e := New("test", 1)
	defer e.Close()
	p := testProfile()
	p.ResponseHeaders = true
	if _, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= 512; i++ {
		_, err := e.Inspect(context.Background(), wafwire.Request{Transaction: fmt.Sprintf("%064x", i), ProfileID: p.ID, Method: "GET", URI: "/", Protocol: "HTTP/1.1", Host: "example.com", Headers: http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"text/html"}}})
		if (err != nil) != (i == 512) {
			t.Fatalf("transaction %d of a 1024 MiB engine: %v", i+1, err)
		}
	}
}
