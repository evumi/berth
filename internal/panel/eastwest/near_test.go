package eastwest

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// nearOf renders node's near backends per alias: "alias=near1,near2".
func nearOf(sets map[string][]*agentpb.EnvProxy, node string) string {
	var parts []string
	for _, e := range sets[node] {
		for _, s := range e.GetServices() {
			parts = append(parts, s.GetAlias()+"="+strings.Join(s.GetNearBackends(), ","))
		}
	}
	return strings.Join(parts, " ")
}

// A proxy's backends in the region of the node it is computed for are marked near; the list of
// backends itself stays what it was, so older agents balance over all of them.
func TestComputeNearBackends(t *testing.T) {
	const h = core.InstanceHealthy
	services := map[string]core.Service{"svc_api": svc("svc_api", "org1", "prj1", "api", 8080), "svc_app": svc("svc_app", "org1", "prj1", "app", 3000)}
	insts := []core.Instance{
		inst("a1", "org1", "svc_api", "prod", "tokyo2", "100.64.0.2:32001", h, 100),
		inst("a2", "org1", "svc_api", "prod", "sg1", "100.64.0.3:32001", h, 100),
		inst("a3", "org1", "svc_api", "prod", "tokyo3", "100.64.0.4:32001", h, 100),
		inst("c1", "org1", "svc_app", "prod", "tokyo1", "100.64.0.1:32002", h, 100), // the client's node
	}
	regions := map[string]string{"tokyo1": "tokyo", "tokyo2": "tokyo", "tokyo3": "tokyo", "sg1": "sg", "sg2": "sg"}
	in := Input{Instances: insts, Services: services, Nodes: []string{"tokyo1", "sg1", "sg2"}, Regions: regions}
	sets := Compute(in)
	// tokyo1 runs app; api is remote: the two tokyo backends are near, the sg one is not.
	if got, want := nearOf(sets, "tokyo1"), "api=100.64.0.2:32001,100.64.0.4:32001"; got != want {
		t.Errorf("tokyo1 near = %q, want %q", got, want)
	}
	if got := render(sets, "tokyo1"); !strings.Contains(got, "api:8080=100.64.0.2:32001,100.64.0.3:32001,100.64.0.4:32001") {
		t.Errorf("the backends changed: %s", got)
	}
	// sg1 hosts an api instance (local: no proxy) and has app remote in tokyo: every backend of
	// app is far, so there is nothing to prefer. Same for sg2.
	if got := nearOf(sets, "sg1"); got != "app=" {
		t.Errorf("sg1 near = %q", got)
	}
	// The single backend of sg2's api is in sg: all near is no preference either.
	in.Instances = append(in.Instances, inst("s2", "org1", "svc_app", "prod", "sg2", "100.64.0.5:32002", h, 100))
	for _, n := range []string{"tokyo2", "tokyo3"} {
		in.Nodes = append(in.Nodes, n)
	}
	sets = Compute(in)
	if got := nearOf(sets, "sg2"); got != "api=100.64.0.3:32001" {
		t.Errorf("sg2 near = %q: its sg backend is one of three, so it is the near one", got)
	}
	// Without regions nothing is near, and the set is the one the older panel computed.
	in.Regions = nil
	if got := nearOf(Compute(in), "sg2"); got != "api=" {
		t.Errorf("no regions: near = %q", got)
	}
	// A node without a region has no near backends either.
	in.Regions = map[string]string{"tokyo2": "tokyo", "sg1": "sg"}
	if got := nearOf(Compute(in), "sg2"); got != "api=" {
		t.Errorf("node without a region: near = %q", got)
	}
}
