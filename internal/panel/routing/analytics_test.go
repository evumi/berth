package routing

import (
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Only a host with a profile in the edge table gets it in the table, and never in a preview
// environment; a host without one keeps no analytics entry.
func TestRenderAnalyticsProfile(t *testing.T) {
	profile := &core.AnalyticsProfile{ScriptURL: "https://evumi.example/js/script.js", DataDomain: "shop.example.org", DataAPI: "https://evumi.example/api/event", Version: "v1"}
	in := edgeInput()
	in.Previews = map[string]bool{"env_pr1": true, "env_pr2": true}
	in.Edge.Hosts["dom_shop"] = EdgeHost{Analytics: profile, Deployment: &agentpb.EdgeDeployment{EnvName: "production", EnvKind: "production"}}
	in.Edge.Hosts["dom_pr1"] = EdgeHost{Analytics: profile, Protected: true, Toolbar: true, Deployment: &agentpb.EdgeDeployment{EnvName: "pr-1", EnvKind: "preview"}}
	r, err := Render(in, Options{PanelHost: "panel.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	byHost := map[string]*agentpb.EdgeHost{}
	for _, h := range r.Edge.Hosts {
		byHost[h.Host] = h
	}
	shop := byHost["shop.example.org"]
	if shop == nil {
		t.Fatal("production host missing from the edge table")
	}
	if a := shop.Analytics; a == nil || a.ScriptUrl != profile.ScriptURL || a.DataDomain != profile.DataDomain || a.DataApi != profile.DataAPI || a.Version != profile.Version {
		t.Fatalf("production analytics = %v", a)
	}
	if pr := byHost["web-pr-1.acme.preview.example.com"]; pr == nil || pr.Analytics != nil {
		t.Fatalf("preview host analytics = %v", pr)
	}
	if api := byHost["api.example.org"]; api != nil {
		t.Fatalf("host without an edge entry is in the table: %v", api)
	}
}
