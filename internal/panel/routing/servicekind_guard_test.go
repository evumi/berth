package routing

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func renderDoc(t *testing.T, in Input, opt Options) doc {
	t.Helper()
	r, err := Render(in, opt)
	if err != nil {
		t.Fatal(err)
	}
	var d doc
	if err := yaml.Unmarshal(r.YAML, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// A weight split by kind keeps its canary share: {100: 2 http + 1 grpc} and {50: 1 http}
// serve 2:1 between the weights, and per instance inside the split one.
func TestRenderMixedKindCanaryShares(t *testing.T) {
	svc := core.Service{ID: "svc_k", Kind: core.ServiceGRPC, Port: 50051, Public: true}
	mk := func(id, addr string, w int, kind core.ServiceKind) core.Instance {
		i := inst(id, "svc_k", "env_p", "d"+id, addr, w)
		i.Kind = kind
		return i
	}
	d := renderDoc(t, Input{Now: now, Services: map[string]core.Service{"svc_k": svc}, Instances: []core.Instance{
		mk("i1", "10.0.0.1:1", 100, core.ServiceHTTP), mk("i2", "10.0.0.1:2", 100, core.ServiceHTTP),
		mk("i3", "10.0.0.1:3", 100, core.ServiceGRPC), mk("i4", "10.0.0.1:4", 50, core.ServiceHTTP),
	}}, Options{})
	name := ServiceName("svc_k", "env_p")
	got := map[string]int{}
	for _, ref := range d.HTTP.Services[name].Weighted.Services {
		got[ref.Name] = ref.Weight
	}
	http100, grpc100, http50 := got[name+"-w100"], got[name+"-w100-h2c"], got[name+"-w50"]
	if len(got) != 3 || grpc100 == 0 || http100 != 2*grpc100 || http100+grpc100 != 2*http50 {
		t.Fatalf("weights %v", got)
	}
}

// Whether a gRPC host fails closed does not depend on the node: one without an edge proxy
// answers EDGE_UNAVAILABLE for a blocking fail-open WAF or a fail-open script too.
func TestRenderGRPCGuardWithoutEdge(t *testing.T) {
	svc := core.Service{ID: "svc_k", Kind: core.ServiceGRPC, Port: 50051, Public: true}
	i := inst("i1", "svc_k", "env_p", "d1", "10.0.0.1:1", 100)
	i.Kind = core.ServiceGRPC
	input := func(eh EdgeHost) Input {
		eh.Deployment = &agentpb.EdgeDeployment{EnvName: "production"}
		return Input{Now: now, Instances: []core.Instance{i}, Services: map[string]core.Service{"svc_k": svc},
			Domains: []core.Domain{{ID: "dom_k", OrgID: "org1", ServiceID: "svc_k", EnvironmentID: "env_p", Hostname: "k.example.org"}},
			Edge:    &EdgeInput{Hosts: map[string]EdgeHost{"dom_k": eh}}}
	}
	for _, tc := range []struct {
		name   string
		eh     EdgeHost
		closed bool
	}{
		{"blocking fail-open waf", EdgeHost{WAF: &core.WAFProfile{Block: true}}, true},
		{"fail-open script", EdgeHost{Script: &core.ScriptProfile{VersionID: "v1"}}, true},
		{"protected", EdgeHost{Protected: true}, true},
		{"log-only waf", EdgeHost{WAF: &core.WAFProfile{}}, false},
	} {
		for _, noEdge := range []bool{false, true} {
			rt := renderDoc(t, input(tc.eh), Options{NoEdge: noEdge}).HTTP.Routers[DomainRouterPrefix+"dom_k"]
			closed := slices.Contains(rt.Middlewares, "berth-page-edge-unavailable") && rt.Service != ServiceName("svc_k", "env_p")
			if closed != tc.closed {
				t.Fatalf("%s, noEdge=%v: router %+v, want closed=%v", tc.name, noEdge, rt, tc.closed)
			}
		}
	}
}
