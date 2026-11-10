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

func limitsEngine(t *testing.T, block bool) (*Engine, core.WAFProfile) {
	t.Helper()
	p := testProfile()
	p.Block = block
	e := New("test", 2)
	if failed, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil || len(failed) != 0 {
		t.Fatalf("configure: %v %v", failed, err)
	}
	return e, p
}

func inspect(t *testing.T, e *Engine, r wafwire.Request) wafwire.Verdict {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if r.Method == "" {
		r.Method = "GET"
	}
	r.Protocol, r.Host, r.ClientIP = "HTTP/1.1", "app.example.com", "203.0.113.7"
	if r.Headers == nil {
		r.Headers = http.Header{}
	}
	v, err := e.Inspect(ctx, r)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	return v
}

func padded(n int, last string) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "p%d=1&", i)
	}
	return b.String() + last
}

// The engine keeps the first 1000 arguments and drops the rest. Without the limit rules a
// request padded with harmless arguments was inspected without the one that carries the attack.
func TestPaddingArgumentsDoesNotHideAnAttack(t *testing.T) {
	e, p := limitsEngine(t, true)
	attack := "id=" + url.QueryEscape("1' OR '1'='1")
	form := func(profile string, n int, last string) wafwire.Request {
		body := []byte(padded(n, last))
		return wafwire.Request{ProfileID: profile, URI: "/api/items", Method: "POST", Body: body,
			Headers: http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Content-Length": {fmt.Sprint(len(body))}}}
	}
	// 1000 was where the engine used to stop looking.
	for _, n := range []int{0, 999, 1000, 1500} {
		if v := inspect(t, e, wafwire.Request{ProfileID: p.ID, URI: "/api/items?" + padded(n, attack)}); v.Action != "block" {
			t.Errorf("%d padding arguments in the query: %s", n, v.Action)
		}
	}
	for _, n := range []int{0, 999, 1000, 3900, argumentsLimit, argumentsLimit + 500} {
		if v := inspect(t, e, form(p.ID, n, attack)); v.Action != "block" {
			t.Errorf("%d padding arguments in a form: %s", n, v.Action)
		}
	}
	// Many harmless arguments are inspected and allowed up to the limit. Beyond it nothing
	// more can be inspected: refused, with a rule the events show and an exclusion can name.
	if v := inspect(t, e, form(p.ID, 3000, "x=1")); v.Action != "allow" {
		t.Errorf("3000 harmless arguments: %s %v", v.Action, v.Matches)
	}
	v := inspect(t, e, form(p.ID, argumentsLimit+500, "x=1"))
	if v.Action != "block" || len(v.Matches) == 0 || v.Matches[0].RuleID != RuleArgumentsLimit+1 {
		t.Errorf("past the limit: %s %v", v.Action, v.Matches)
	}
	// Log-only mode never blocks, and records it.
	le, lp := limitsEngine(t, false)
	if v := inspect(t, le, form(lp.ID, argumentsLimit+500, attack)); v.Action != "log" {
		t.Errorf("log mode: %s", v.Action)
	}
	// An application that really posts more excludes the rule for its path.
	xp := testProfile()
	xp.Exclusions = []core.WAFExclusion{{RuleID: RuleArgumentsLimit + 1, PathPrefix: "/api/bulk"}}
	xe := New("test", 2)
	if failed, err := xe.Configure(context.Background(), []core.WAFProfile{xp}); err != nil || len(failed) != 0 {
		t.Fatalf("configure with the exclusion: %v %v", failed, err)
	}
	bulk := form(xp.ID, argumentsLimit+500, "x=1")
	bulk.URI = "/api/bulk"
	if v := inspect(t, xe, bulk); v.Action != "allow" {
		t.Errorf("excluded path: %s %v", v.Action, v.Matches)
	}
	if v := inspect(t, xe, form(xp.ID, argumentsLimit+500, "x=1")); v.Action != "block" {
		t.Errorf("outside the excluded path: %s", v.Action)
	}
}

// A body cut at the inspection limit is inspected in part and never refused for its size: a
// JSON document cut in the middle does not parse, which the engine's "failed to parse the
// request body" rule would deny.
func TestTruncatedBodyIsNotRefusedForItsSize(t *testing.T) {
	e, p := limitsEngine(t, true)
	item := `{"title":"an ordinary item","tags":["a","b"],"n":12345},`
	cut := []byte(`{"items":[` + strings.Repeat(item, 400)) // no closing brackets: cut mid-document
	req := func(truncated bool, hdr http.Header) wafwire.Request {
		h := http.Header{"Content-Type": {"application/json"}, "Content-Length": {"200000"}}
		for k, v := range hdr {
			h[k] = v
		}
		return wafwire.Request{ProfileID: p.ID, URI: "/api/import", Method: "POST", Body: cut, Truncated: truncated, Headers: h}
	}
	if v := inspect(t, e, req(true, nil)); v.Action != "allow" {
		t.Fatalf("a harmless JSON body cut at the limit: %s %v", v.Action, v.Matches)
	}
	// The same bytes as a complete body are a malformed document: still refused.
	if v := inspect(t, e, req(false, nil)); v.Action != "block" {
		t.Fatalf("a malformed JSON body: %s", v.Action)
	}
	// A client cannot claim the cut itself to get a malformed body through.
	if v := inspect(t, e, req(false, http.Header{truncatedHeader: {"1"}})); v.Action != "block" {
		t.Fatalf("a client-sent truncation marker was honoured: %s", v.Action)
	}
	if v := inspect(t, e, req(false, http.Header{strings.ToLower(truncatedHeader): {"1"}})); v.Action != "block" {
		t.Fatalf("a client-sent truncation marker (lower case) was honoured: %s", v.Action)
	}
	// What is in the inspected part still counts.
	attack := append([]byte(`{"q":"<script>alert(1)</script>","items":[`), cut...)
	r := req(true, nil)
	r.Body = attack
	if v := inspect(t, e, r); v.Action == "allow" {
		t.Fatal("an attack in the inspected part of a cut body passed")
	}
}

// A request beyond what the engine inspects at all is refused by a verdict. As an error it was
// "WAF unavailable", which the default fail-open passes on: 101 headers switched the WAF off.
func TestRequestsBeyondTheEngineLimitsAreRefused(t *testing.T) {
	attack := "/api/items?id=" + url.QueryEscape("1' OR '1'='1")
	many := http.Header{}
	for i := 0; i < 101; i++ {
		many[fmt.Sprintf("X-Pad-%d", i)] = []string{"1"}
	}
	for name, r := range map[string]wafwire.Request{
		"101 headers": {URI: attack, Headers: many},
		"17 KiB URI":  {URI: "/" + strings.Repeat("a", 17000) + "?id=" + url.QueryEscape("1' OR '1'='1")},
		"long method": {URI: attack, Method: strings.Repeat("M", 40)},
	} {
		e, p := limitsEngine(t, true)
		r.ProfileID = p.ID
		if v := inspect(t, e, r); v.Action != "block" {
			t.Errorf("%s in block mode: %s", name, v.Action)
		}
		le, lp := limitsEngine(t, false)
		r.ProfileID = lp.ID
		if v := inspect(t, le, r); v.Action != "log" {
			t.Errorf("%s in log mode: %s", name, v.Action)
		}
	}
	// At the limits a request is inspected as any other.
	e, p := limitsEngine(t, true)
	hundred := http.Header{}
	for i := 0; i < 100; i++ {
		hundred[fmt.Sprintf("X-Pad-%d", i)] = []string{"1"}
	}
	if v := inspect(t, e, wafwire.Request{ProfileID: p.ID, URI: "/api/items?page=2", Headers: hundred}); v.Action != "allow" {
		t.Errorf("100 headers: %s", v.Action)
	}
}
