package wafengine

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

// attackEngine is an engine in block mode with the default rules.
func attackEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	plat := core.DefaultWAFPlatform()
	plat.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled, s.Production.Mode = true, "block"
	p := *core.EffectiveWAF(plat, s, core.EnvProduction, nil)
	e := New("test", 1)
	t.Cleanup(e.Close)
	if failed, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil || len(failed) != 0 {
		t.Fatal(err, failed)
	}
	return e, p.ID
}

func post(t *testing.T, e *Engine, profile, kind, body string) string {
	t.Helper()
	v, err := e.Inspect(context.Background(), wafwire.Request{ProfileID: profile, Method: "POST", URI: "/", Protocol: "HTTP/1.1", Host: "shop.example", ClientIP: "203.0.113.7",
		Headers: http.Header{"User-Agent": {"Mozilla/5.0"}, "Accept": {"*/*"}, "Content-Type": {kind}}, Body: []byte(body)})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(v.Action, v.Matches)
}

// Names are compared without case: each spelling carries a value the application may read.
func TestParametersThatDifferInCaseAreAllInspected(t *testing.T) {
	e, p := attackEngine(t)
	const form, attack = "application/x-www-form-urlencoded", "%3Cscript%3Ealert(1)%3C/script%3E"
	for range 20 {
		for _, body := range []string{"q=" + attack + "&Q=blue", "Q=" + attack + "&q=blue", "q=blue&Q=" + attack, "Q=blue&q=" + attack} {
			if got := post(t, e, p, form, body); !strings.HasPrefix(got, "block") {
				t.Fatalf("%s: %s", body, got)
			}
		}
		for _, body := range []string{`{"q":"<script>alert(1)</script>","Q":"blue"}`, `{"Q":"<script>alert(1)</script>","q":"blue"}`} {
			if got := post(t, e, p, "application/json", body); !strings.HasPrefix(got, "block") {
				t.Fatalf("%s: %s", body, got)
			}
		}
	}
}

// The same request has the same verdict and the same matches, also where a rule compares what
// another one captured (942130 and 942131 did not).
func TestVerdictsAreRepeatable(t *testing.T) {
	e, p := attackEngine(t)
	form := url.Values{"a": {"1' OR '1'='1", "x=x or 2=3"}, "b": {"river=river", "blue = green and 1=1"}, "c": {"alert the customer's union"}, "d": {"1 or 5=5", "a<>b"}}
	var want string
	for i := range 300 {
		got := post(t, e, p, "application/x-www-form-urlencoded", form.Encode())
		if i == 0 {
			want = got
		}
		if got != want {
			t.Fatalf("inspection %d: %s, the first: %s", i, got, want)
		}
	}
	t.Log(want)
}

// Upstream Coraza could show a rule another value of a parameter that is given more than once, and
// then missed the one with the attack, now and then (third_party/coraza/README.md).
func TestRepeatedParametersAreAllInspected(t *testing.T) {
	e, p := attackEngine(t)
	form := url.Values{"q": {"blue shirt", "<script>alert(1)</script>", "green", "house"}}
	for i := range 8 {
		form.Set(fmt.Sprintf("f%d", i), "river")
	}
	const want = "block[{920180} {941100} {941110} {941160} {941390}]"
	for i := range 300 {
		if got := post(t, e, p, "application/x-www-form-urlencoded", form.Encode()); got != want {
			t.Fatalf("inspection %d: %s, want %s", i, got, want)
		}
	}
}
