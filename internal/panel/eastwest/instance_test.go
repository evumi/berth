package eastwest

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/duckdb"
)

// Evumi lease peers dial each other by instance alias: every live copy with a mesh address is
// listed on the other nodes of its environment (a starting holder and a draining one too), never
// on its own node, where its container carries the alias. Other services, and Evumi images not
// reviewed to accept the alias, get no such aliases.
func TestComputeInstanceAliases(t *testing.T) {
	const h, s, d = core.InstanceHealthy, core.InstanceStarting, core.InstanceDraining
	const image = "ghcr.io/evumi/evumi@sha256:aa"
	prev := duckdb.InstanceAliasImages
	duckdb.InstanceAliasImages = []string{image}
	t.Cleanup(func() { duckdb.InstanceAliasImages = prev })
	evumi := func(id, slug string, port int) core.Service {
		sv := svc(id, "org1", "prj1", slug, port)
		sv.Integration, sv.Source.Image = "evumi", image
		return sv
	}
	lease := svc("svc_an", "org1", "prj1", "analytics", 9001)
	lease.DuckDB, lease.Source.Image = &core.DuckDB{Handoff: duckdb.LeaseHandoff}, image
	app := evumi("svc_app", "app", 3000)
	old := evumi("svc_old", "old", 3005)
	old.Source.Image = "ghcr.io/evumi/evumi@sha256:bb" // a release that refuses the alias
	seeding := evumi("svc_seed", "seed", 3001)         // the app still on its volume
	seeding.Volumes = []core.Volume{{Name: "data", MountPath: "/data"}}
	services := map[string]core.Service{"svc_an": lease, "svc_app": app, "svc_old": old, "svc_seed": seeding,
		"svc_web": svc("svc_web", "org1", "prj1", "web", 8080)}
	insts := []core.Instance{
		inst("ins_us1", "org1", "svc_an", "env", "nUS", "100.64.0.1:32001", h, 100),
		inst("ins_hk1", "org1", "svc_an", "env", "nHK", "100.64.0.2:32001", s, 0),
		inst("ins_us0", "org1", "svc_an", "env", "nUS", "100.64.0.1:32000", d, 0),
		inst("ins_lo", "org1", "svc_an", "env", "nHK", "127.0.0.1:32009", h, 100), // loopback: neither local nor a backend
		inst("ins_app", "org1", "svc_app", "env", "nUS", "100.64.0.1:32002", h, 100),
		inst("ins_sd", "org1", "svc_seed", "env", "nUS", "100.64.0.1:32003", h, 100),
		inst("ins_old", "org1", "svc_old", "env", "nUS", "100.64.0.1:32005", h, 100),
		inst("ins_web", "org1", "svc_web", "env", "nUS", "100.64.0.1:32004", h, 100),
	}
	got := Compute(Input{Instances: insts, Services: services, Nodes: []string{"nUS", "nHK"}})
	want := "nUS: env[org1/prj1]{analytics--ihk1:9001=100.64.0.2:32001}\n" +
		"nHK: env[org1/prj1]{analytics:9001=100.64.0.1:32001 analytics--ius0:9001=100.64.0.1:32000 analytics--ius1:9001=100.64.0.1:32001 app:3000=100.64.0.1:32002 app--iapp:3000=100.64.0.1:32002 old:3005=100.64.0.1:32005 seed:3001=100.64.0.1:32003 web:8080=100.64.0.1:32004}\n"
	if r := render(got, "nUS", "nHK"); r != want {
		t.Fatalf("got\n%swant\n%s", r, want)
	}
	for _, p := range got["nHK"][0].GetServices() {
		if wantInstance := strings.Contains(p.GetAlias(), "--i"); p.GetInstance() != wantInstance || (wantInstance && p.GetServiceId() != "") {
			t.Errorf("%s: instance=%v service=%q", p.GetAlias(), p.GetInstance(), p.GetServiceId())
		}
	}
}

type instanceCaps struct {
	nodes
	capable map[string]bool
}

func (c instanceCaps) SupportsInstanceProxies(id string) bool { return c.capable[id] }

// An agent that would pack instance aliases with the others gets none of them (an environment
// left with nothing is dropped); the computed set is left intact.
func TestForAgentStripsInstanceAliases(t *testing.T) {
	m := New(memstore.New(), &fakeSender{}, instanceCaps{nodes{"nA", "nB"}, map[string]bool{"nA": true}}, Config{Log: quiet()})
	envs := []*agentpb.EnvProxy{
		{EnvId: "e1", Services: []*agentpb.ProxiedService{{Alias: "an--ix", Port: 9001, Instance: true}, {Alias: "redis", Port: 6379}}},
		{EnvId: "e2", Services: []*agentpb.ProxiedService{{Alias: "an--iy", Port: 9001, Instance: true}}},
	}
	if got := m.forAgent("nA", envs); len(got) != 2 || len(got[0].GetServices()) != 2 {
		t.Fatal("capable agent lost instance aliases")
	}
	got := m.forAgent("nB", envs)
	if len(got) != 1 || len(got[0].GetServices()) != 1 || got[0].GetServices()[0].GetAlias() != "redis" {
		t.Fatalf("older agent got %v", got)
	}
	if len(envs[0].GetServices()) != 2 {
		t.Fatal("computed set mutated")
	}
	if !m.warnedInstance["nB"] {
		t.Fatal("no warning recorded")
	}
}

// A started container has its address: the hook triggers a sync so instance aliases on other
// nodes follow it before it is healthy.
func TestAgentsHookTriggersAfterRun(t *testing.T) {
	fs := &fakeSender{msgs: map[string][]*agentpb.ApplyEnvProxies{}, fail: map[string]bool{}}
	m := New(memstore.New(), fs, nodes{"nA"}, Config{Log: quiet()})
	hooked := Agents{Inner: fs, EW: m}
	if _, err := hooked.Send(context.Background(), "nA", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-m.trigger:
	default:
		t.Fatal("run did not trigger a sync")
	}
}
