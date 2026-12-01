package routing

import (
	"testing"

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
	// Not ready when no live static deployment exists.
	in := staticInput()
	in.StaticDeployments = nil
	out, err := Render(in, Options{NodeID: "n1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := routerServices(t, out.YAML)[NotReadyRouterPrefix+"dom_static"]; !ok {
		t.Fatalf("expected notready router when no live static deployment: %v", routerServices(t, out.YAML))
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
