package routing

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestRenderGeoBackendRegionsRemainServiceScoped(t *testing.T) {
	in := edgeInput()
	in.Edge.NodeRegions = map[string]string{"prod": "us", "preview": "sg", "api": "hk"}
	for i := range in.Instances {
		n := "preview"
		if in.Instances[i].EnvironmentID == "env_prod" {
			n = "prod"
		}
		if in.Instances[i].ServiceID == "svc_api" {
			n = "api"
		}
		in.Instances[i].NodeID = n
	}
	h := in.Edge.Hosts["dom_shop"]
	h.Geo = &core.GeoProfile{DefaultNode: "prod", ClientIP: core.WAFClientIP{Mode: "cloudflare"}}
	in.Edge.Hosts["dom_shop"] = h
	out, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, host := range out.Edge.GetHosts() {
		if host.GetServiceId() == "svc_web" && host.GetEnvId() == "env_prod" {
			found = true
			if len(host.GetGeoProfileJson()) == 0 {
				t.Fatal("missing geo profile")
			}
			for _, b := range host.GetBackends() {
				if b.GetNodeId() != "prod" || b.GetRegion() != "us" {
					t.Fatalf("cross environment backend %+v", b)
				}
			}
		} else if len(host.GetGeoProfileJson()) > 0 {
			t.Fatal("geo leaked into another environment")
		}
	}
	if !found {
		t.Fatal("no geo host")
	}
}
