package routing

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestWAFMixedAgentVersions(t *testing.T) {
	for _, closed := range []bool{false, true} {
		in := edgeInput()
		p := core.DefaultWAFPlatform()
		p.Enabled = true
		s := core.DefaultWAFSettings()
		s.Production.Enabled = true
		if closed {
			s.Production.FailMode = "closed"
		}
		in.Edge.Hosts["dom_api"] = EdgeHost{WAF: core.EffectiveWAF(p, s, core.EnvProduction, nil)}
		modern, err := Render(in, Options{})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, h := range modern.Edge.Hosts {
			if h.Host == "api.example.org" {
				found = len(h.WafProfileJson) > 0
			}
		}
		if !found {
			t.Fatal("modern agent lost WAF policy")
		}
		old, err := Render(in, Options{NoWAF: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range old.Edge.Hosts {
			if h.Host == "api.example.org" && (closed || len(h.WafProfileJson) > 0) {
				t.Fatal("unsupported policy sent to old agent")
			}
		}
		if closed && !strings.Contains(string(old.YAML), "waf-unavailable") {
			t.Fatal("closed old agent has no unavailable page")
		}
	}
}
