package routing

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/core"
)

func staticInput() Input {
	return Input{
		Services: map[string]core.Service{
			"svc_static": {
				ID:     "svc_static",
				OrgID:  "org_1",
				Kind:   core.ServiceKindStatic,
				Public: true,
				Static: &core.StaticConfig{
					OutputDir:    "dist",
					SPAFallback:  true,
					CleanURLs:    true,
					NotFoundPage: "/404.html",
				},
			},
		},
		Domains: []core.Domain{{
			ID:            "dom_static",
			OrgID:         "org_1",
			ServiceID:     "svc_static",
			EnvironmentID: "env_prod",
			Hostname:      "docs.example.org",
		}},
		StaticDeployments: map[[2]string]core.LiveStaticDeployment{
			{"svc_static", "env_prod"}: {
				OrgID:         "org_1",
				ServiceID:     "svc_static",
				EnvironmentID: "env_prod",
				DeploymentID:  "dep_1",
				BundleID:      "dep_1",
				SHA256:        "abcdef123456",
				RulesJSON:     `{"redirects":[{"from":"/old","to":"/new","status":301}]}`,
			},
		},
	}
}

func TestRenderStaticSiteThroughEdge(t *testing.T) {
	in := staticInput()
	in.Edge = &EdgeInput{
		PanelURL: "https://panel.example.org",
		Hosts: map[string]EdgeHost{
			"dom_static": {
				Protected: true,
				Toolbar:   true,
				Analytics: &core.AnalyticsProfile{ScriptURL: "https://a.example.org/s.js", DataDomain: "docs.example.org", DataAPI: "https://a.example.org/e"},
			},
		},
	}

	out, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Edge == nil {
		t.Fatal("expected edge table for static site")
	}
	h := edgeHost(out.Edge, "docs.example.org")
	if h == nil || h.GetStatic() == nil {
		t.Fatalf("missing static EdgeHost: %+v", out.Edge)
	}
	if h.GetStatic().GetBundleId() != "dep_1" || h.GetStatic().GetSha256() != "abcdef123456" || !h.GetStatic().GetSpaFallback() {
		t.Fatalf("unexpected EdgeStatic: %+v", h.GetStatic())
	}
	// Edge features (gate, toolbar, analytics) remain intact on static sites!
	if !h.GetProtected() || !h.GetToolbar() || h.GetAnalytics() == nil {
		t.Fatalf("edge features stripped from static host: %+v", h)
	}
	if got := routerServices(t, out.YAML)[DomainRouterPrefix+"dom_static"]; got != EdgeService {
		t.Fatalf("router service = %q, want %q", got, EdgeService)
	}
}

func TestRenderStaticSiteFailClosedWithoutStaticEdge(t *testing.T) {
	for _, tc := range []struct {
		name string
		opt  Options
	}{
		{"NoStaticEdge", Options{NodeID: "n1", NoStaticEdge: true}},
		{"NoEdge", Options{NodeID: "n1", NoEdge: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Render(staticInput(), tc.opt)
			if err != nil {
				t.Fatal(err)
			}
			if out.Edge != nil && edgeHost(out.Edge, "docs.example.org") != nil {
				t.Fatalf("static host should not be added to edge table when %s", tc.name)
			}
			got := routerServices(t, out.YAML)[DomainRouterPrefix+"dom_static"]
			if got == EdgeService || got == "" {
				t.Fatalf("expected fail-closed 503 error service, got %q", got)
			}
		})
	}
}

func TestRenderStaticSitePausedAndNotReady(t *testing.T) {
	// A waiting site uses the same edge host and access checks as a live site.
	in := staticInput()
	in.StaticDeployments = nil
	out, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Edge == nil || !edgeHost(out.Edge, "docs.example.org").GetStatic().GetWaiting() || routerServices(t, out.YAML)[DomainRouterPrefix+"dom_static"] != EdgeService {
		t.Fatalf("expected waiting edge route for empty site: %v", out.Edge)
	}

	legacy, err := Render(in, Options{NodeID: "old", NoStaticWaiting: true})
	if err != nil {
		t.Fatal(err)
	}
	if (legacy.Edge != nil && edgeHost(legacy.Edge, "docs.example.org") != nil) || routerServices(t, legacy.YAML)[NotReadyRouterPrefix+"dom_static"] == "" {
		t.Fatal("legacy ingress must retain the not-ready page")
	}
	withBundle, err := Render(staticInput(), Options{NodeID: "old", NoStaticWaiting: true})
	if err != nil || withBundle.Edge == nil || edgeHost(withBundle.Edge, "docs.example.org").GetStatic().GetBundleId() == "" {
		t.Fatalf("legacy ingress lost live site: %v", err)
	}

	// Paused static site renders ServicePaused.
	in2 := staticInput()
	sv := in2.Services["svc_static"]
	sv.Paused = true
	in2.Services["svc_static"] = sv
	out2, err := Render(in2, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := routerServices(t, out2.YAML)[NotReadyRouterPrefix+"dom_static"]; !ok {
		t.Fatalf("expected paused router under notready prefix: %v", routerServices(t, out2.YAML))
	}
}

func TestStaticArtifactProxies(t *testing.T) {
	in := staticInput()
	site := in.Services["svc_static"]
	site.ProjectID = "prj_a"
	site.Static.ArtifactKind = "gallery"
	site.Static.StateEnabled = true
	site.Static.ProxyRoutes = []core.StaticProxyRoute{
		{Prefix: "/api/", ServiceID: "svc_api", StripPrefix: true},
		{Prefix: "/api/jobs/", ServiceID: "svc_worker"},
		{Prefix: "/external/", ServiceID: "https://external.test"},
		{Prefix: "/other/", ServiceID: "other"},
		{Prefix: "/loop/", ServiceID: site.ID},
	}
	in.Services[site.ID] = site
	dst := core.Service{ID: "svc_api", OrgID: site.OrgID, ProjectID: site.ProjectID, Kind: core.ServiceHTTP, Port: 3000}
	in.Services[dst.ID] = dst
	worker := dst
	worker.ID = "svc_worker"
	worker.Source.Type = core.SourceWorker
	in.Services[worker.ID] = worker
	other := dst
	other.ProjectID, other.ID = "prj_other", "other"
	in.Services[other.ID] = other
	for _, addr := range []string{"10.0.0.1:8080", "other.test:123", "https://example.org", "169.254.169.254:80", "127.0.0.1:8888"} {
		in.Instances = append(in.Instances, core.Instance{EnvironmentID: "env_prod", ServiceID: dst.ID, OrgID: site.OrgID, NodeID: "n2", State: core.InstanceHealthy, Weight: 100, BackendAddr: addr})
	}
	for _, v := range []core.Instance{
		{EnvironmentID: "env_other", ServiceID: dst.ID, OrgID: site.OrgID},
		{EnvironmentID: "env_prod", ServiceID: dst.ID, OrgID: "another_org"},
		{EnvironmentID: "env_prod", ServiceID: worker.ID, OrgID: site.OrgID},
	} {
		v.State, v.Weight, v.BackendAddr = core.InstanceHealthy, 100, "10.0.0.2:80"
		in.Instances = append(in.Instances, v)
	}
	out, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	sc := edgeHost(out.Edge, "docs.example.org").Static
	if !sc.StateEnabled || sc.ArtifactKind != "gallery" || len(sc.ProxyRoutes) != 2 {
		t.Fatal(sc)
	}
	a, b := sc.ProxyRoutes[0], sc.ProxyRoutes[1]
	if a.Prefix != "/api/jobs/" || len(a.Backends) != 1 || b.Prefix != "/api/" || !b.StripPrefix || len(b.Backends) != 1 || b.Backends[0].Url != "http://10.0.0.1:8080" {
		t.Fatalf("proxy routes: %v", sc.ProxyRoutes)
	}
	worker.Paused = true
	in.Services[worker.ID] = worker
	routes := artifactProxies(in, Options{NodeID: "n1"}, site, "env_prod", site.Static.ProxyRoutes)
	if len(routes) != 2 || routes[0].Prefix != "/api/jobs/" || len(routes[0].Backends) != 0 {
		t.Fatalf("paused Worker must still reserve its prefix: %v", routes)
	}
}

type artifactUpstream struct{ requests []string }

func (u *artifactUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	u.requests = append(u.requests, r.URL.String())
	return &http.Response{Request: r, StatusCode: http.StatusNoContent, Header: make(http.Header), Body: http.NoBody}, nil
}

func TestStaticProxyReservesPrefixAfterTargetDeletion(t *testing.T) {
	in := staticInput()
	site := in.Services["svc_static"]
	site.ProjectID = "prj_a"
	site.Static.ProxyRoutes = []core.StaticProxyRoute{
		{Prefix: "/api/", ServiceID: "svc_a"},
		{Prefix: "/api/private/", ServiceID: "svc_b", StripPrefix: true},
	}
	in.Services[site.ID] = site
	key := [2]string{site.ID, "env_prod"}
	live := in.StaticDeployments[key]
	live.SHA256 = strings.Repeat("a", 64)
	in.StaticDeployments[key] = live
	for id, addr := range map[string]string{"svc_a": "10.0.0.1:8080", "svc_b": "10.0.0.2:8080"} {
		in.Services[id] = core.Service{ID: id, OrgID: site.OrgID, ProjectID: site.ProjectID, Kind: core.ServiceHTTP, Port: 8080}
		// Stale instances must not outlive their service's eligibility.
		in.Instances = append(in.Instances, core.Instance{
			ServiceID: id, OrgID: site.OrgID, EnvironmentID: "env_prod", NodeID: "n1",
			State: core.InstanceHealthy, Weight: 100, BackendAddr: addr,
		})
	}
	upstream := &artifactUpstream{}
	server := edge.New(edge.Config{Transport: upstream})
	check := func(t *testing.T, path string, status int, want string) {
		t.Helper()
		upstream.requests = nil
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "https://docs.example.org"+path, nil)
		server.ServeHTTP(rec, req)
		if rec.Code != status || strings.Join(upstream.requests, ",") != want {
			t.Fatalf("%s: got %d, forwarded to %v, want %d %q", path, rec.Code, upstream.requests, status, want)
		}
	}
	for _, state := range []string{"live", "deleting", "deleted"} {
		t.Run(state, func(t *testing.T) {
			switch state {
			case "deleting":
				b := in.Services["svc_b"]
				b.Deleting = true
				in.Services[b.ID] = b
			case "deleted":
				delete(in.Services, "svc_b")
			}
			out, err := Render(in, Options{NodeID: "n1"})
			if err != nil {
				t.Fatal(err)
			}
			if err := server.Apply(out.Edge); err != nil {
				t.Fatal(err)
			}
			check(t, "/api/items", http.StatusNoContent, "http://10.0.0.1:8080/api/items")
			if state == "live" {
				check(t, "/api/private/items", http.StatusNoContent, "http://10.0.0.2:8080/items")
			} else {
				check(t, "/api/private/items", http.StatusServiceUnavailable, "")
			}
		})
	}
}
