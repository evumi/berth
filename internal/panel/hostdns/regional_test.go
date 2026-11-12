package hostdns

import (
	"maps"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// Issue #104 regression: ingress nodes in US West, Singapore and EU, the panel's own node (an
// ingress too, as installed) in US East, a service only in Singapore. The generated hostname
// resolves to Singapore ingress nodes only, never to the panel's node.
func TestWantedIssue104NeverThePanelRegion(t *testing.T) {
	var (
		panel  = core.Node{ID: "n_use", Name: "panel", Region: "us-east", Status: core.NodeOnline, Ingress: true, Worker: true, PublicIP: "3.0.0.1"}
		usw    = core.Node{ID: "n_usw", Name: "usw", Region: "us-west", Status: core.NodeOnline, Ingress: true, Worker: true, PublicIP: "45.0.0.1"}
		sgIng  = core.Node{ID: "n_sg", Name: "sg", Region: "sg", Status: core.NodeOnline, Ingress: true, Worker: true, PublicIP: "43.0.0.2"}
		sgIng2 = core.Node{ID: "n_sg2", Name: "sg2", Region: "sg", Status: core.NodeOnline, Ingress: true, PublicIP: "43.0.0.4"}
		sgWork = core.Node{ID: "n_sgw", Name: "sgw", Region: "sg", Status: core.NodeOnline, Worker: true, PublicIP: "43.0.0.9"}
		eu     = core.Node{ID: "n_eu", Name: "eu", Region: "eu", Status: core.NodeOnline, Ingress: true, Worker: true, PublicIP: "51.0.0.1"}
		down   = func(n core.Node) core.Node { n.Status = core.NodeOffline; return n }
	)
	host := "web-production.acme." + base
	d := []core.Domain{dom(host, "web")}
	cases := []struct {
		name      string
		nodes     []core.Node
		instances []core.Instance
		want      []string // nil: no own record, the wildcard answers
	}{
		{"service on the Singapore ingress: only Singapore", []core.Node{panel, usw, sgIng, eu}, []core.Instance{inst("i1", "web", "n_sg")}, []string{"43.0.0.2"}},
		{"service on a Singapore worker: the Singapore ingress nodes", []core.Node{panel, usw, sgIng, sgIng2, eu, sgWork}, []core.Instance{inst("i1", "web", "n_sgw")}, []string{"43.0.0.2", "43.0.0.4"}},
		{"a Singapore ingress goes down: the other one remains", []core.Node{panel, usw, down(sgIng), sgIng2, eu, sgWork}, []core.Instance{inst("i1", "web", "n_sgw")}, []string{"43.0.0.4"}},
		{"no ingress in Singapore: no own record", []core.Node{panel, usw, eu, sgWork}, []core.Instance{inst("i1", "web", "n_sgw")}, nil},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got := Wanted(base, d, tt.instances, tt.nodes)
			want := map[string][]string{}
			if tt.want != nil {
				want[host] = tt.want
			}
			if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
				t.Fatalf("got %v, want %v", got, want)
			}
			if slices.Contains(got[host], panel.PublicIP) {
				t.Fatal("the panel's node is on the data path")
			}
		})
	}
}
