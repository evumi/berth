package eastwest

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// A forwarder node whose agent has db_read_routes gets the read-only route of every replicated
// Redis: every member the node can dial, nearest first (on its own node, then its region, then
// by ordinal), on databases.RedisReadPort. Nodes without the capability, and single-copy
// databases' replicas-free lists, are described in the same field set the agents ignore.
func TestComputeRedisReadRoute(t *testing.T) {
	const h = core.InstanceHealthy
	services := map[string]core.Service{"svc_r": redisSvc("svc_r", "org1", "prj1", "cache"), "svc_app": svc("svc_app", "org1", "prj1", "app", 3000)}
	insts := []core.Instance{
		member("m0", "org1", "svc_r", "env", "A", "10.0.0.1:32000", 0, h),
		member("m1", "org1", "svc_r", "env", "B", "10.0.0.2:32001", 1, h),
		member("m2", "org1", "svc_r", "env", "C", "10.0.0.3:32002", 2, h),
		member("m3", "org1", "svc_r", "env", "D", "127.0.0.1:32003", 3, h),  // loopback: its own node only
		inst("app", "org1", "svc_app", "env", "E", "10.0.0.5:3000", h, 100), // a client node with no member
	}
	in := Input{Instances: insts, Services: services, Nodes: []string{"A", "B", "C", "D", "E"},
		Forwarder: map[string]bool{"A": true, "B": true, "C": true, "D": true, "E": true},
		Regions:   map[string]string{"A": "nrt", "B": "sgp", "C": "nrt", "E": "sgp"},
		Redis:     map[string]RedisInfo{redisKey("svc_r", "env"): {Primary: 0, ProbePassword: "p"}}}
	read := func(sets map[string][]*agentpb.EnvProxy, node string) (string, int32) {
		for _, e := range sets[node] {
			for _, s := range e.GetServices() {
				if s.GetAlias() == "cache" && s.GetRedis() != nil {
					return strings.Join(s.GetRedis().GetReadMembers(), ","), s.GetRedis().GetReadPort()
				}
			}
		}
		return "-", 0
	}
	// Without the capability nothing is added.
	if m, p := read(Compute(in), "A"); m != "" || p != 0 {
		t.Fatalf("a node without db_read_routes got a read route: %q %d", m, p)
	}
	in.ReadRoutes = map[string]bool{"A": true, "B": true, "C": true, "D": true, "E": true}
	got := Compute(in)
	for node, want := range map[string]string{
		"A": "10.0.0.1:32000,10.0.0.3:32002,10.0.0.2:32001",                 // itself, then its region (nrt: C), then the rest
		"B": "10.0.0.2:32001,10.0.0.1:32000,10.0.0.3:32002",                 // itself (sgp), nothing else in sgp, then by ordinal
		"C": "10.0.0.3:32002,10.0.0.1:32000,10.0.0.2:32001",                 // itself, region nrt (A), then B
		"D": "127.0.0.1:32003,10.0.0.1:32000,10.0.0.2:32001,10.0.0.3:32002", // no region: itself, then by ordinal
		"E": "10.0.0.2:32001,10.0.0.1:32000,10.0.0.3:32002",                 // runs no member: region sgp (B) first
	} {
		m, p := read(got, node)
		if m != want || p != databases.RedisReadPort {
			t.Errorf("node %s read route %q port %d, want %q port %d", node, m, p, want, databases.RedisReadPort)
		}
	}
	// The master route is exactly what it was.
	for _, e := range got["C"] {
		for _, s := range e.GetServices() {
			if r := s.GetRedis(); r != nil && (r.GetMembers()[0] != "10.0.0.1:32000" || r.GetPrimary() != "10.0.0.1:32000") {
				t.Fatalf("master route %v", r)
			}
		}
	}
	// A loopback member of another node is not listed.
	if m, _ := read(got, "A"); strings.Contains(m, "127.0.0.1") {
		t.Fatalf("a loopback member of another node is in the read route of A: %s", m)
	}
}
