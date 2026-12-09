package eastwest

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// renderLocal prints the local services of a node: env{alias=backends ...}.
func renderLocal(sets map[string][]*agentpb.EnvProxy, node string) string {
	var parts []string
	for _, e := range sets[node] {
		var ls []string
		for _, s := range e.GetLocalServices() {
			ls = append(ls, s.GetAlias()+"="+strings.Join(s.GetBackends(), ","))
		}
		if len(ls) > 0 {
			parts = append(parts, e.GetEnvId()+"{"+strings.Join(ls, " ")+"}")
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// A forwarder node whose own routed copy carries a service's bare name (the engine's alias) is
// told that copy, so `<slug>.agent.berth.internal` resolves there too. Only routed copies on
// this node count: where the copy here is starting or draining, the service stays a remote
// entry (a VIP to the routed copies elsewhere) and has no local entry. Nothing of another
// environment or organization is ever listed.
func TestComputeLocalServices(t *testing.T) {
	const h, s, d = core.InstanceHealthy, core.InstanceStarting, core.InstanceDraining
	services := map[string]core.Service{
		"svc_app":  svc("svc_app", "org1", "prj1", "app", 3000),
		"svc_db":   svc("svc_db", "org1", "prj1", "db", 5432),
		"svc_api":  svc("svc_api", "org1", "prj1", "api", 8080),
		"svc_db2":  svc("svc_db2", "org2", "prj2", "db", 5432),
		"svc_web2": svc("svc_web2", "org2", "prj2", "web", 80),
	}
	insts := []core.Instance{
		inst("i1", "org1", "svc_app", "env_prod", "nA", "100.64.0.1:32001", h, 100),
		inst("i2", "org1", "svc_app", "env_prod", "nB", "100.64.0.2:32001", h, 100),
		inst("i3", "org1", "svc_db", "env_prod", "nB", "100.64.0.2:32002", h, 100),
		// api: routed on C, draining on A; db: starting on C
		inst("i5", "org1", "svc_api", "env_prod", "nC", "100.64.0.3:32005", h, 100),
		inst("i6", "org1", "svc_api", "env_prod", "nA", "100.64.0.1:32006", d, 0),
		inst("i7", "org1", "svc_db", "env_prod", "nC", "100.64.0.3:32007", s, 0),
		// the same slug "db" in another organization, and a preview with an app on A
		inst("o1", "org2", "svc_db2", "env_o2", "nA", "100.64.0.1:32200", h, 100),
		inst("o2", "org2", "svc_web2", "env_o2", "nA", "100.64.0.1:32201", h, 100),
		inst("p2", "org1", "svc_app", "env_pr7", "nA", "100.64.0.1:32101", h, 100),
	}
	in := Input{Instances: insts, Services: services, Nodes: []string{"nA", "nB", "nC"},
		Forwarder: map[string]bool{"nA": true, "nB": true}}
	sets := Compute(in)
	for node, want := range map[string]string{
		"nA": "env_o2{db=100.64.0.1:32200 web=100.64.0.1:32201} env_pr7{app=100.64.0.1:32101} env_prod{app=100.64.0.1:32001}",
		"nB": "env_prod{app=100.64.0.2:32001 db=100.64.0.2:32002}",
		"nC": "", // not a forwarder node: the field is never sent
	} {
		if got := renderLocal(sets, node); got != want {
			t.Errorf("%s local services:\n got %s\nwant %s", node, got, want)
		}
	}
	// The draining copy on A is no local entry; A reaches api through the remote entry.
	if got := render(sets, "nA"); !strings.Contains(got, "api:8080=100.64.0.3:32005") {
		t.Errorf("nA lost its remote api entry: %s", got)
	}
	// A starting copy on C is no local entry either; the remote entry is the routed copy.
	if got := render(sets, "nC"); !strings.Contains(got, "db:5432=100.64.0.2:32002") {
		t.Errorf("nC lost its remote db entry: %s", got)
	}
	// The remote entries do not change when local entries exist.
	in.Forwarder = nil
	without := Compute(in)
	for _, n := range in.Nodes {
		if a, b := render(proxiedOnly(sets), n), render(without, n); a != b {
			t.Errorf("%s: remote entries differ with forwarder local entries:\n%s\n%s", n, a, b)
		}
		if got := renderLocal(without, n); got != "" {
			t.Errorf("%s: local services without a forwarder: %s", n, got)
		}
	}
}

// Every local backend runs on the node it is listed for, in the environment, organization and
// service it is listed under.
func TestComputeLocalServicesNeverCrossEnvironments(t *testing.T) {
	services := map[string]core.Service{
		"a": svc("a", "org1", "p1", "db", 5432),
		"b": svc("b", "org2", "p2", "db", 5432),
		"c": svc("c", "org1", "p1", "app", 80),
		"d": svc("d", "org2", "p2", "app", 80),
	}
	var insts []core.Instance
	for n := range 4 {
		node := fmt.Sprintf("n%d", n)
		for _, e := range []struct{ org, svc, env string }{{"org1", "a", "e1"}, {"org2", "b", "e2"}, {"org1", "c", "e1"}, {"org2", "d", "e2"}, {"org1", "a", "e3"}} {
			if (n+len(e.svc)+len(e.env))%2 == 0 {
				continue
			}
			addr := fmt.Sprintf("100.64.%d.%d:3%d", n, len(insts), len(insts))
			insts = append(insts, inst(fmt.Sprintf("i%d", len(insts)), e.org, e.svc, e.env, node, addr, core.InstanceHealthy, 100))
		}
	}
	owner := map[string]core.Instance{}
	for _, i := range insts {
		owner[i.BackendAddr] = i
	}
	fwd := map[string]bool{"n0": true, "n1": true, "n2": true, "n3": true}
	var seen int
	for node, envs := range Compute(Input{Instances: insts, Services: services, Nodes: []string{"n0", "n1", "n2", "n3"}, Forwarder: fwd}) {
		for _, e := range envs {
			for _, s := range e.GetLocalServices() {
				for _, b := range s.GetBackends() {
					seen++
					o := owner[b]
					if o.NodeID != node || o.EnvironmentID != e.GetEnvId() || o.OrgID != e.GetLabels()["berth.org"] || services[o.ServiceID].Slug != s.GetAlias() {
						t.Fatalf("node %s env %s alias %s lists %s of %s/%s on %s", node, e.GetEnvId(), s.GetAlias(), b, o.OrgID, o.EnvironmentID, o.NodeID)
					}
				}
			}
		}
	}
	if seen == 0 {
		t.Fatal("no local backend was listed")
	}
}

// proxiedOnly drops the environments that carry only local services.
func proxiedOnly(sets map[string][]*agentpb.EnvProxy) map[string][]*agentpb.EnvProxy {
	out := map[string][]*agentpb.EnvProxy{}
	for n, envs := range sets {
		for _, e := range envs {
			if len(e.GetServices()) > 0 {
				out[n] = append(out[n], e)
			}
		}
	}
	return out
}
