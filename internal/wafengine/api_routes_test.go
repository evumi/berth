package wafengine

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func routesEngine(t *testing.T, edit func(*core.WAFSettings)) (*Engine, core.WAFProfile) {
	t.Helper()
	plat := core.DefaultWAFPlatform()
	plat.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled, s.Production.Mode = true, "block"
	edit(&s)
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	p := *core.EffectiveWAF(plat, s, core.EnvProduction, nil)
	e := New("test", 2)
	t.Cleanup(e.Close)
	if failed, err := e.Configure(context.Background(), []core.WAFProfile{p}); err != nil || len(failed) != 0 {
		t.Fatalf("configure: %v %+v", err, failed)
	}
	return e, p
}

var eventRoute = core.WAFAPIRoute{Enabled: true, Scope: "all", Path: "/api/event", Match: core.WAFPathExact, Methods: []string{"POST"}, ContentTypes: []string{"text/plain"}, Body: core.WAFBodyJSON}

const pageview = `{"n":"pageview","u":"https://shop.example.com/products/blue-shirt?utm_source=news&utm_medium=mail","d":"shop.example.com","r":"https://www.example.org/","p":{"plan":"free","title":"Blue shirt, size M"}}`

func plain(ct string) map[string]string { return map[string]string{"Content-Type": ct} }

// The false positive: trackers post JSON as text/plain, and the rule set knows neither.
func TestTextPlainJSONWithoutARoute(t *testing.T) {
	e, p := routesEngine(t, func(*core.WAFSettings) {})
	v, err := e.Inspect(context.Background(), probe{method: "POST", uri: "/api/event", body: pageview, headers: plain("text/plain;charset=UTF-8")}.request(p.ID))
	if err != nil || v.Action != "block" || !slices.Contains(v.Matches, core.WAFMatch{RuleID: 920420}) {
		t.Fatalf("%+v %v", v, err)
	}
	if k := core.WAFEventKind(v.Matches); k != core.WAFKindProtocol {
		t.Fatalf("kind %q of %+v", k, v.Matches)
	}
}

func TestAPIRouteTextPlainJSON(t *testing.T) {
	e, p := routesEngine(t, func(s *core.WAFSettings) { s.APIRoutes = []core.WAFAPIRoute{eventRoute} })
	attack := func(v string) string { return `{"n":"pageview","u":"https://shop.example.com/","p":{"q":"` + v + `"}}` }
	runProbes(t, e, p, []probe{
		{name: "text/plain with a charset", method: "POST", uri: "/api/event", body: pageview, headers: plain("text/plain;charset=UTF-8"), want: "allow"},
		{name: "text/plain", method: "POST", uri: "/api/event", body: pageview, headers: plain("Text/Plain"), want: "allow"},
		{name: "with a query", method: "POST", uri: "/api/event?v=2", body: pageview, headers: plain("text/plain"), want: "allow"},
		{name: "JSON over several lines", method: "POST", uri: "/api/event", body: "{\r\n \"n\": \"pageview\",\r\n \"u\": \"https://shop.example.com/\"\r\n}", headers: plain("text/plain"), want: "allow"},
		{name: "application/json", method: "POST", uri: "/api/event", body: pageview, want: "allow"},
		{name: "empty beacon", method: "POST", uri: "/api/event", headers: map[string]string{"Content-Type": "text/plain", "Content-Length": "0"}, want: "allow"},

		{name: "SQL injection in the JSON", method: "POST", uri: "/api/event", body: attack("1' OR '1'='1"), headers: plain("text/plain"), want: "block"},
		{name: "XSS in the JSON", method: "POST", uri: "/api/event", body: attack("<script>alert(1)</script>"), headers: plain("text/plain"), want: "block"},
		{name: "command injection in the JSON", method: "POST", uri: "/api/event", body: attack("; cat /etc/passwd"), headers: plain("text/plain"), want: "block"},
		{name: "attack in the query", method: "POST", uri: "/api/event?q=%3Cscript%3Ealert(1)%3C/script%3E", body: pageview, headers: plain("text/plain"), want: "block"},
		{name: "not JSON", method: "POST", uri: "/api/event", body: "a=<script>alert(1)</script>", headers: plain("text/plain"), want: "block"},

		{name: "another type", method: "POST", uri: "/api/event", body: pageview, headers: plain("application/octet-stream"), want: "block"},
		{name: "another charset", method: "POST", uri: "/api/event", body: pageview, headers: plain("text/plain; charset=utf-7"), want: "block"},
		{name: "a type that starts like it", method: "POST", uri: "/api/event", body: pageview, headers: plain("text/plainx"), want: "block"},
		{name: "another method", method: "PUT", uri: "/api/event", body: pageview, headers: plain("text/plain"), want: "block"},
		{name: "a neighbour", method: "POST", uri: "/api/event-other", body: pageview, headers: plain("text/plain"), want: "block"},
		{name: "with a slash at the end", method: "POST", uri: "/api/event/", body: pageview, headers: plain("text/plain"), want: "allow"},
		{name: "an encoded slash", method: "POST", uri: "/api%2Fevent", body: pageview, headers: plain("text/plain"), want: "block"},
		{name: "a path under it", method: "POST", uri: "/api/event/1", body: pageview, headers: plain("text/plain"), want: "block"},
		{name: "a path above it", method: "POST", uri: "/x/api/event", body: pageview, headers: plain("text/plain"), want: "block"},
		{name: "a line break before it", method: "POST", uri: "/x%0A/api/event", body: pageview, headers: plain("text/plain"), want: "block"},
		{name: "a line break after it", method: "POST", uri: "/api/event%0A/x", body: pageview, headers: plain("text/plain"), want: "block"},
	})
	r := probe{method: "POST", uri: "/api/event", body: "q=1", headers: plain("text/plain")}.request(p.ID)
	r.Headers["Content-Type"] = []string{"text/plain", "application/x-www-form-urlencoded"}
	if v, err := e.Inspect(context.Background(), r); err != nil || v.Action != "block" {
		t.Errorf("two content types: %+v %v", v, err)
	}
	// What a form parser would have seen is still looked at where nothing was configured.
	r = probe{method: "POST", uri: "/api/event", body: "q=%3Cscript%3Ealert(1)%3C/script%3E", headers: plain("application/x-www-form-urlencoded")}.request(p.ID)
	if v, err := e.Inspect(context.Background(), r); err != nil || v.Action != "block" {
		t.Errorf("form: %+v %v", v, err)
	}
	_ = http.MethodPost
}

func TestAPIRouteSegmentAndMethods(t *testing.T) {
	e, p := routesEngine(t, func(s *core.WAFSettings) {
		s.APIRoutes = []core.WAFAPIRoute{{Enabled: true, Scope: "all", Path: "/v1/items", Match: core.WAFPathSegment, Methods: []string{"DELETE", "PUT"}},
			{Enabled: false, Scope: "all", Path: "/off", Match: core.WAFPathSegment, Methods: []string{"PUT"}},
			{Enabled: true, Scope: "previews", Path: "/preview", Match: core.WAFPathSegment, Methods: []string{"PUT"}}}
	})
	runProbes(t, e, p, []probe{
		{name: "PUT", method: "PUT", uri: "/v1/items/3", body: `{"a":1}`, want: "allow"},
		{name: "DELETE on the path itself", method: "DELETE", uri: "/v1/items", want: "allow"},
		{name: "PATCH is not in it", method: "PATCH", uri: "/v1/items/3", body: `{"a":1}`, want: "block"},
		{name: "a neighbour", method: "PUT", uri: "/v1/items-old", body: `{"a":1}`, want: "block"},
		{name: "out of it by dots", method: "PUT", uri: "/v1/items/%2e%2e/admin", body: `{"a":1}`, want: "block"},
		{name: "an unknown type", method: "PUT", uri: "/v1/items/3", body: "x", headers: plain("text/plain"), want: "block"},
		{name: "attack", method: "PUT", uri: "/v1/items/3", body: `{"a":"<script>alert(1)</script>"}`, want: "block"},
		{name: "a route that is off", method: "PUT", uri: "/off/1", body: `{"a":1}`, want: "block"},
		{name: "a route of previews", method: "PUT", uri: "/preview/1", body: `{"a":1}`, want: "block"},
	})
}

// With api_compat on, a route adds to its lists and takes nothing away.
func TestAPIRouteWithAPICompat(t *testing.T) {
	e, p := routesEngine(t, func(s *core.WAFSettings) {
		s.APICompat = true
		r := eventRoute
		r.ContentTypes = []string{"application/x-tracker"}
		s.APIRoutes = []core.WAFAPIRoute{r}
	})
	runProbes(t, e, p, []probe{
		{name: "the route's type", method: "POST", uri: "/api/event", body: pageview, headers: plain("application/x-tracker"), want: "allow"},
		{name: "a type of api_compat on the route", method: "POST", uri: "/api/event", body: `hello`, headers: plain("text/plain"), want: "allow"},
		{name: "a method of api_compat on the route", method: "PUT", uri: "/api/event", body: pageview, want: "allow"},
		{name: "the type elsewhere", method: "POST", uri: "/other", body: pageview, headers: plain("application/x-tracker"), want: "block"},
	})
}

// An exclusion for /api/event must not open /api/event-other. Stored exclusions keep their literal
// prefix, except that a line break in the path no longer starts a new one.
func TestExclusionPathMatch(t *testing.T) {
	const q = "?q=%3Cscript%3Ealert(1)%3C/script%3E"
	for match, want := range map[string][6]string{
		"":                  {"allow", "allow", "allow", "block", "block", "allow"},
		core.WAFPathExact:   {"allow", "block", "block", "block", "block", "block"},
		core.WAFPathSegment: {"allow", "allow", "block", "block", "block", "block"},
	} {
		t.Run("match "+match, func(t *testing.T) {
			e, p := routesEngine(t, func(s *core.WAFSettings) {
				for _, id := range []int{941100, 941110, 941160, 941390} {
					s.Exclusions = append(s.Exclusions, core.WAFExclusion{RuleID: id, PathPrefix: "/api/event", PathMatch: match})
				}
			})
			runProbes(t, e, p, []probe{
				{name: "the path", uri: "/api/event" + q, want: want[0]},
				{name: "under it", uri: "/api/event/1" + q, want: want[1]},
				{name: "a neighbour", uri: "/api/event-other" + q, want: want[2]},
				{name: "elsewhere", uri: "/other" + q, want: want[3]},
				{name: "after a line break", uri: "/x%0A/api/event" + q, want: want[4]},
				{name: "with a semicolon", uri: "/api/event/;x" + q, want: want[5]},
			})
		})
	}
}

// The preview answers without an engine; it must say what the engine does.
func TestAPIRoutePreviewAgreesWithTheEngine(t *testing.T) {
	s := core.DefaultWAFSettings()
	s.Production.Enabled, s.Production.Mode = true, "block"
	r := eventRoute
	r.ID = "r1"
	s.APIRoutes = []core.WAFAPIRoute{r, {ID: "r2", Enabled: true, Scope: "all", Path: "/v1", Match: core.WAFPathSegment, Methods: []string{"PUT"}}}
	e, p := routesEngine(t, func(x *core.WAFSettings) { *x = s })
	for _, c := range []struct{ method, path, ct string }{
		{"POST", "/api/event", "text/plain;charset=UTF-8"}, {"POST", "/api/event-other", "text/plain"}, {"POST", "/api/event", "application/octet-stream"},
		{"PUT", "/v1/a", "application/json"}, {"PUT", "/v1a", "application/json"}, {"PUT", "/v1/a", "text/plain"}, {"POST", "/", "application/json"}, {"DELETE", "/v1", ""},
	} {
		got := core.PreviewWAFAPIRoute(s, core.EnvProduction, "", c.method, c.path, c.ct)
		pr := probe{method: c.method, uri: c.path, body: pageview, headers: plain(c.ct)}
		if c.ct == "" {
			pr = probe{method: c.method, uri: c.path}
		}
		v, err := e.Inspect(context.Background(), pr.request(p.ID))
		if err != nil {
			t.Fatal(err)
		}
		if allowed := got.MethodAllowed && got.TypeAllowed; allowed != (v.Action == "allow") || allowed != (got.By != "") {
			t.Errorf("%+v: preview %+v, engine %+v", c, got, v)
		}
	}
}
