package wafengine

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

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
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := New("test", 2)
			p := testProfile()
			p.Block = tt.mode != "log"
			p.Exclusions = tt.xs
			if err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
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
	if e.Configure(context.Background(), ps) == nil {
		t.Fatal("unbounded profiles")
	}
	p := testProfile()
	if err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
		t.Fatal(err)
	}
	e.slots <- struct{}{}
	if _, err := e.Inspect(context.Background(), wafwire.Request{ProfileID: p.ID}); err == nil {
		t.Fatal("busy should fail")
	}
	<-e.slots
	p2 := p
	p2.Block = false
	if e.Configure(context.Background(), []core.WAFProfile{p2}) == nil {
		t.Fatal("profile identity reuse accepted")
	}
	if _, err := e.Inspect(context.Background(), wafwire.Request{ProfileID: p.ID, URI: "/" + strings.Repeat("x", 17000)}); err == nil {
		t.Fatal("oversized URI accepted")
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
		if err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
			t.Fatal(err)
		}
		token := strings.Repeat("a", 64)
		req := wafwire.Request{ProfileID: p.ID, Transaction: token, Method: "GET", URI: "/", Protocol: "HTTP/1.1", Host: "example.com", Headers: http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"text/html"}}}
		if _, err := e.Inspect(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		// Profile replacement must leave the outstanding response transaction intact.
		if err := e.Configure(context.Background(), nil); err != nil {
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
		if err = e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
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
	if err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil {
		t.Fatal(err)
	}
	request := func(token string) error {
		_, err := e.Inspect(context.Background(), wafwire.Request{Transaction: token, ProfileID: p.ID, Method: "GET", URI: "/", Protocol: "HTTP/1.1", Host: "example.com", Headers: http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"text/html"}}})
		return err
	}
	for i := 0; i < maxTransactions; i++ {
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
	if len(e.pending) != maxTransactions-1 {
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
	if len(e.pending) != maxTransactions-2 {
		t.Fatal("cancelled transaction leaked")
	}
}
