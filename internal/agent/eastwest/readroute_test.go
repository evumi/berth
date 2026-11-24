package eastwest

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

// RedisRoute.read_members becomes a second listener of the same virtual IP: the read port, a
// Reader route over the read members (nearest first) with the probe credentials of the master
// route, and its own DNAT and isolation rule. The master route keeps its members.
func TestForwarderServesTheRedisReadRoute(t *testing.T) {
	ctx := context.Background()
	h := newFwdHarness(t, DefaultReplaceGrace, "berth-env_a")
	h.m.Init(ctx)
	kv := redisSvc("kv", 6379, "100.64.0.3:32010", "100.64.0.3:32010", "100.64.0.2:32011")
	kv.Redis.ReadMembers = []string{"100.64.0.2:32011", "100.64.0.3:32010"}
	kv.Redis.ReadPort = 6381
	h.apply(t, "1", env("env_a", kv))
	routes := h.routes.byKey()
	if len(routes) != 2 {
		t.Fatalf("routes = %v", routes)
	}
	master, read := routes["env_a|kv|6379"], routes["env_a|kv|6381"]
	if master.Redis == nil || master.Redis.Reader || len(master.Redis.Members) != 2 || master.Redis.Members[0].String() != "100.64.0.3:32010" {
		t.Fatalf("the master route changed: %+v", master.Redis)
	}
	if read.Redis == nil || !read.Redis.Reader || fmt.Sprint(read.Redis.Members) != "[100.64.0.2:32011 100.64.0.3:32010]" {
		t.Fatalf("read route = %+v", read.Redis)
	}
	if read.Redis.User != probeUser || read.Redis.Password != "s3cret-probe" {
		t.Fatalf("the read route does not probe with the database's probe user: %+v", read.Redis)
	}
	if read.Listen.Addr() != master.Listen.Addr() {
		t.Fatalf("read listens on %s, master on %s: one virtual IP", read.Listen, master.Listen)
	}
	rules := string(h.fe.stdin["iptables-restore"])
	if !strings.Contains(rules, fmt.Sprintf("-d %s/32 -p tcp --dport 6381 -j DNAT --to-destination %s:%d", read.Listen.Addr(), read.Listen.Addr(), read.Listen.Port())) {
		t.Errorf("no DNAT for the read port:\n%s", rules)
	}
	if !strings.Contains(rules, fmt.Sprintf("--dport %d -m conntrack --ctorigdstport 6381 -j ACCEPT", read.Listen.Port())) {
		t.Errorf("the read port is not accepted from its bridge:\n%s", rules)
	}
}

func TestPlanForwardRedisReadRoute(t *testing.T) {
	plan := func(mut func(*agentpb.RedisRoute)) ([]FwdService, error) {
		kv := redisSvc("kv", 6379, "100.64.0.3:1", "100.64.0.3:1", "100.64.0.2:2")
		kv.Redis.ReadMembers, kv.Redis.ReadPort = []string{"100.64.0.2:2", "100.64.0.3:1"}, 6381
		if mut != nil {
			mut(kv.Redis)
		}
		return PlanForward(&agentpb.ApplyEnvProxies{Version: "1", Envs: []*agentpb.EnvProxy{env("env_a", kv)}})
	}
	got, err := plan(nil)
	if err != nil || len(got) != 1 || len(got[0].Ports) != 2 {
		t.Fatalf("plan = %+v %v", got, err)
	}
	rp := got[0].Ports[1]
	if rp.Port != 6381 || rp.Redis == nil || !rp.Redis.Reader || rp.Redis.External != nil ||
		rp.Redis.Primary != netip.MustParseAddrPort("100.64.0.3:1") || fmt.Sprint(rp.Redis.Members) != "[100.64.0.2:2 100.64.0.3:1]" {
		t.Fatalf("read port = %+v", rp)
	}
	if got[0].Ports[0].Redis.Reader || len(got[0].Ports[0].Redis.Members) != 2 {
		t.Fatalf("the master port was changed: %+v", got[0].Ports[0].Redis)
	}
	// Without read members there is no second listener (an older panel).
	if got, err := plan(func(r *agentpb.RedisRoute) { r.ReadMembers, r.ReadPort = nil, 0 }); err != nil || len(got[0].Ports) != 1 {
		t.Fatalf("no read members: %+v %v", got, err)
	}
	// The recorded primary is not forced into a route that does not list it.
	if got, _ := plan(func(r *agentpb.RedisRoute) { r.ReadMembers = []string{"100.64.0.2:2"} }); got[0].Ports[1].Redis.Primary.IsValid() {
		t.Error("a primary outside the read members was kept")
	}
	for name, mut := range map[string]func(*agentpb.RedisRoute){
		"the master's port":   func(r *agentpb.RedisRoute) { r.ReadPort = 6379 },
		"no port":             func(r *agentpb.RedisRoute) { r.ReadPort = 0 },
		"port out of range":   func(r *agentpb.RedisRoute) { r.ReadPort = 70000 },
		"a malformed member":  func(r *agentpb.RedisRoute) { r.ReadMembers = []string{"not-an-address"} },
		"an unspecified addr": func(r *agentpb.RedisRoute) { r.ReadMembers = []string{"0.0.0.0:6379"} },
	} {
		if _, err := plan(mut); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
