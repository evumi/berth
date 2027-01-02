package api

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/panel/waf"
)

type routesWAF struct{ fakeWAFManager }

func (routesWAF) APIRoutesUnsupported(context.Context) ([]string, error) { return []string{"n9"}, nil }
func (routesWAF) Health(_ context.Context, org string, services []string) ([]waf.ServiceHealth, []string, error) {
	return []waf.ServiceHealth{{ServiceID: org + "/" + strings.Join(services, ",")}}, nil, nil
}

func beaconRoute(svc string) map[string]any {
	return map[string]any{"enabled": true, "service_id": svc, "path": "/api/event/", "methods": []string{"post"}, "content_types": []string{"Text/Plain"}, "body": "json"}
}

func TestWAFAPIRoutes(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = routesWAF{}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"
	var v struct {
		core.WAFSettings `json:"settings"`
		Warning          string `json:"api_routes_warning"`
	}
	put := func(code int, routes ...map[string]any) {
		t.Helper()
		v.APIRoutes, v.Warning = nil, ""
		var out any
		if code == 200 {
			out = &v
		}
		w.owner.must(code, "PUT", base, map[string]any{"api_routes": routes}, out)
	}
	put(200, beaconRoute(w.svc))
	if len(v.APIRoutes) != 1 || !strings.Contains(v.Warning, "n9") || v.APICompat {
		t.Fatalf("%+v", v)
	}
	r := v.APIRoutes[0]
	if !strings.HasPrefix(r.ID, "wfa_") || r.Path != "/api/event" || r.Match != core.WAFPathExact || r.Methods[0] != "POST" || r.ContentTypes[0] != "text/plain" {
		t.Fatalf("not normalized: %+v", r)
	}
	// An ID the server did not hand out is replaced, a stored one kept.
	forged := beaconRoute(w.svc)
	forged["id"] = "wfa_mine"
	kept := beaconRoute("")
	kept["id"], kept["enabled"] = r.ID, false
	put(200, forged, kept)
	if v.APIRoutes[0].ID == "wfa_mine" || v.APIRoutes[1].ID != r.ID || v.APIRoutes[1].Enabled {
		t.Fatalf("%+v", v.APIRoutes)
	}
	// A PUT that says nothing of the routes keeps them.
	w.owner.must(200, "PUT", base, map[string]any{"anomaly_threshold": 7}, &v)
	if len(v.APIRoutes) != 2 {
		t.Fatalf("routes lost: %+v", v.APIRoutes)
	}
	var other struct {
		Project core.Project `json:"project"`
	}
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/projects", map[string]string{"name": "Other"}, &other)
	w.owner.must(404, "PUT", "/orgs/"+w.orgA+"/projects/"+other.Project.ID+"/waf", map[string]any{"api_routes": []any{beaconRoute(w.svc)}}, nil)
	bad := beaconRoute("")
	bad["path"] = "/api/(.*)?x"
	put(422, bad)
	trace := beaconRoute("")
	trace["methods"] = []string{"TRACE"}
	put(422, trace)

	preview := func(body map[string]any) (p core.WAFAPIRoutePreview) {
		t.Helper()
		w.owner.must(200, "POST", base+"/api-routes/preview", body, &p)
		return p
	}
	in := map[string]any{"api_routes": []any{beaconRoute(w.svc)}, "service_id": w.svc, "method": "POST", "path": "/api/event?site=1", "content_type": "text/plain;charset=UTF-8"}
	if p := preview(in); !p.TypeAllowed || !p.MethodAllowed || !p.AsJSON {
		t.Fatalf("%+v", p)
	}
	in["path"] = "/api/event-other"
	if p := preview(in); p.TypeAllowed || p.AsJSON {
		t.Fatalf("a neighbour is covered: %+v", p)
	}
	w.owner.must(422, "POST", base+"/api-routes/preview", map[string]any{"path": "x"}, nil)

	r2 := w.owner.must(200, "GET", base+"/health", nil, nil)
	if s := string(r2.body); !strings.Contains(s, w.orgA+"/") || !strings.Contains(s, w.svc) || !strings.Contains(s, `"window_minutes":60`) {
		t.Fatal(s)
	}
}

// Exact and segment exclusions are stored without the slash at the end; "prefix" is the old kind.
func TestWAFExclusionPathMatch(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = routesWAF{}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"
	w.owner.must(201, "POST", base+"/exclusions", map[string]any{"rule_id": 942100, "path_prefix": "/a/", "path_match": "segment"}, nil)
	w.owner.must(201, "POST", base+"/exclusions", map[string]any{"rule_id": 942100, "path_prefix": "/b/", "path_match": "prefix"}, nil)
	w.owner.must(422, "POST", base+"/exclusions", map[string]any{"rule_id": 942100, "path_prefix": "/b", "path_match": "regex"}, nil)
	s, err := h.db.Org(w.orgA).WAFSettings(context.Background(), w.project)
	if err != nil {
		t.Fatal(err)
	}
	if x := s.Exclusions; len(x) != 2 || x[0].PathPrefix != "/a" || x[0].PathMatch != "segment" || x[1].PathPrefix != "/b/" || x[1].PathMatch != "" {
		t.Fatalf("%+v", s.Exclusions)
	}
}

// Suggestions come from events that had nothing but a protocol hit.
func TestWAFObservedRoutes(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = routesWAF{}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"
	ev := func(id, route string, count int, rules ...int) core.WAFEvent {
		e := core.WAFEvent{ID: id, At: time.Now().UTC(), RequestID: id, OrgID: w.orgA, ProjectID: w.project, EnvironmentID: w.prod, ServiceID: w.svc, Host: "a.example", Method: "POST", Action: "log",
			Route: route, ContentType: "text/plain", Count: count}
		for _, r := range rules {
			e.Matches = append(e.Matches, core.WAFMatch{RuleID: r})
		}
		return e
	}
	addWAFEvents(t, h.db.Org(w.orgA), ev("wfe_1", "/api/event", 30, 920420), ev("wfe_2", "/api/event", 0, 920420, 911100), ev("wfe_3", "/login", 5, 920420, 942100))
	var got struct {
		Items []observedRoute `json:"items"`
	}
	w.owner.must(200, "GET", base+"/api-routes/observed", nil, &got)
	if len(got.Items) != 1 || got.Items[0].Route != "/api/event" || got.Items[0].Events != 2 || got.Items[0].Requests != 31 || got.Items[0].Covered {
		t.Fatalf("%+v", got.Items)
	}
	w.owner.must(200, "PUT", base, map[string]any{"api_routes": []any{beaconRoute(w.svc)}}, nil)
	w.owner.must(200, "GET", base+"/api-routes/observed", nil, &got)
	if !got.Items[0].Covered {
		t.Fatal("covered by the route by now")
	}
	var events struct {
		Items []core.WAFEvent `json:"items"`
	}
	r := w.owner.must(200, "GET", base+"/events", nil, &events)
	kinds := map[string]string{}
	for _, e := range events.Items {
		kinds[e.RequestID] = e.Kind
	}
	if kinds["wfe_1"] != core.WAFKindProtocol || kinds["wfe_3"] != core.WAFKindAttack {
		t.Fatalf("%v %s", kinds, r.body)
	}
}

func addWAFEvents(t *testing.T, os store.OrgStore, es ...core.WAFEvent) {
	t.Helper()
	if err := os.AddWAFEvents(context.Background(), es); err != nil {
		b, _ := json.Marshal(es)
		t.Fatalf("%v %s", err, b)
	}
}

// A list that replaces the stored one takes nothing over from it.
func TestWAFExclusionsReplaceWholly(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.WAF = routesWAF{}
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/waf"
	w.owner.must(200, "PUT", base, map[string]any{"exclusions": []map[string]any{{"rule_id": 942100, "path_prefix": "/a", "path_match": "exact", "target": "ARGS:q", "note": "first"}}}, nil)
	w.owner.must(200, "PUT", base, map[string]any{"exclusions": []map[string]any{{"rule_id": 941100}}}, nil)
	s, err := h.db.Org(w.orgA).WAFSettings(context.Background(), w.project)
	if err != nil {
		t.Fatal(err)
	}
	if x := s.Exclusions; len(x) != 1 || x[0].RuleID != 941100 || x[0].PathPrefix != "" || x[0].PathMatch != "" || x[0].Target != "" || x[0].Note != "" {
		t.Fatalf("%+v", x)
	}
}
