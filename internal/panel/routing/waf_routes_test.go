package routing

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// An agent that does not know API routes, exact exclusions or gateway keys gets none of them: it
// would refuse the profile, or read an exact path as a prefix.
func TestRenderWithoutAPIRoutes(t *testing.T) {
	plat := core.DefaultWAFPlatform()
	plat.Enabled = true
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.Exclusions = []core.WAFExclusion{{ID: "wfx_1", RuleID: 942100, PathPrefix: "/exact", PathMatch: core.WAFPathExact}, {ID: "wfx_2", RuleID: 942110, PathPrefix: "/prefix"}}
	s.APIRoutes = []core.WAFAPIRoute{{ID: "wfa_1", Enabled: true, Scope: "all", ServiceID: "svc_1", Path: "/api/event", Match: core.WAFPathExact, Methods: []string{"POST"}, ContentTypes: []string{"text/plain"}}}
	p := core.EffectiveServiceWAF(plat, s, core.EnvProduction, "svc_1", nil)
	in := edgeInput()
	in.Edge.Hosts["dom_api"] = EdgeHost{WAF: p, Gateway: &core.WAFGatewayProfile{Keys: []core.WAFEventKey{{ID: "wgk_1", Secret: strings.Repeat("s", 32)}}}}
	for _, old := range []bool{false, true} {
		out, err := Render(in, Options{NoWAFAPIRoutes: old})
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(out.Edge.GetHosts(), func(h *agentpb.EdgeHost) bool { return h.GetHost() == "api.example.org" })
		if i < 0 {
			t.Fatal("no host")
		}
		h := out.Edge.GetHosts()[i]
		var got core.WAFProfile
		if err := json.Unmarshal(h.GetWafProfileJson(), &got); err != nil {
			t.Fatal(err)
		}
		if (len(h.GetWafGatewayJson()) == 0) != old || (len(got.APIRoutes) == 0) != old || strings.Contains(string(h.GetWafProfileJson()), "/exact") == old || !strings.Contains(string(h.GetWafProfileJson()), "/prefix") || (got.ID == p.ID) == old {
			t.Fatalf("old=%v: %s", old, h.GetWafProfileJson())
		}
		if strings.Contains(string(h.GetWafProfileJson()), "ssss") {
			t.Fatal("a secret in the profile")
		}
	}
}
