package eastwest

import (
	"slices"
	"testing"

	agentew "github.com/evumi/berth/internal/agent/eastwest"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

func TestStableHostSurvivesReplacementAndRename(t *testing.T) {
	services := map[string]core.Service{
		"svc_cache": svc("svc_cache", "org1", "project1", "redis", 6379),
		"svc_app":   svc("svc_app", "org1", "project1", "app", 8080),
	}
	instances := []core.Instance{
		inst("old", "org1", "svc_cache", "env_prod", "B", "100.64.0.2:32000", core.InstanceHealthy, 100),
		inst("app", "org1", "svc_app", "env_prod", "A", "100.64.0.1:32001", core.InstanceHealthy, 100),
	}
	env := core.Environment{ID: "env_prod", OrgID: "org1", ProjectID: "project1", Kind: core.EnvProduction, DNSCode: "abc234"}
	cache := services["svc_cache"]
	cache.DNSLabel = "svc-team-abc234"
	services[cache.ID] = cache
	host := cache.ServiceHostname(env)
	for _, renamed := range []bool{false, true} {
		if renamed {
			s := services["svc_cache"]
			s.Slug = "cache-renamed"
			services[s.ID] = s
			instances[0].ID, instances[0].BackendAddr = "replacement", "100.64.0.2:33000"
		}
		sets := Compute(Input{Services: services, Instances: instances, Environments: map[string]core.Environment{env.ID: env}, Nodes: []string{"A", "B"}})
		plan, err := agentew.Plan(&agentpb.ApplyEnvProxies{Envs: sets["A"]})
		if err != nil || len(plan) != 1 || len(plan[0].Services) != 1 {
			t.Fatalf("plan: %v, %v", plan, err)
		}
		if !slices.Contains(plan[0].Aliases(), core.ServiceHostname("svc_cache", env.ID)) {
			t.Fatal("legacy alias lost")
		}
		s := plan[0].Services[0]
		if s.Hostname != host || s.Alias != services["svc_cache"].Slug || s.Backends[0].String() != instances[0].BackendAddr {
			t.Fatalf("wrong stable route: %+v", s)
		}
	}
}

func TestStableDatabaseHostTargetsProxyNotMembers(t *testing.T) {
	db := svc("svc_cache", "org", "project", "redis", 6379)
	db.Source = core.Source{Type: core.SourceDatabase, DatabaseKind: "redis"}
	services := map[string]core.Service{db.ID: db, "svc_app": svc("svc_app", "org", "project", "app", 8080)}
	instances := []core.Instance{
		inst("primary", "org", db.ID, "env_prod", "B", "100.64.0.2:32000", core.InstanceHealthy, 100),
		inst("replica", "org", db.ID, "env_prod", "C", "100.64.0.3:32000", core.InstanceHealthy, 100),
		inst("proxy", "org", db.ID, "env_prod", "B", "100.64.0.2:33000", core.InstanceHealthy, 100),
		inst("app", "org", "svc_app", "env_prod", "A", "100.64.0.1:32001", core.InstanceHealthy, 100),
	}
	instances[1].Member = 1
	instances[2].Member = databases.ProxyMember
	env := core.Environment{ID: "env_prod", OrgID: "org", ProjectID: "project", Kind: core.EnvProduction, DNSCode: "def567"}
	sets := Compute(Input{Services: services, Instances: instances, Environments: map[string]core.Environment{env.ID: env}, Nodes: []string{"A", "B", "C"}})
	plan, err := agentew.Plan(&agentpb.ApplyEnvProxies{Envs: sets["A"]})
	if err != nil {
		t.Fatal(err)
	}
	stable := 0
	for _, proxy := range plan {
		for _, route := range proxy.Services {
			if route.Hostname == "" {
				continue
			}
			stable++
			if route.Hostname != env.ServiceHostname(db.ID) || route.Alias != "redis" || len(route.Backends) != 1 || route.Backends[0].String() != instances[2].BackendAddr {
				t.Fatalf("stable address bypassed database proxy: %+v", route)
			}
		}
	}
	if stable != 1 {
		t.Fatalf("stable routes = %d, want 1", stable)
	}
}

func TestSameNameSamePortRemainEnvironmentAndProjectScoped(t *testing.T) {
	services := map[string]core.Service{
		"svc_a":     svc("svc_a", "org", "project_a", "redis", 6379),
		"svc_b":     svc("svc_b", "org", "project_b", "redis", 6379),
		"svc_app_a": svc("svc_app_a", "org", "project_a", "app", 80),
		"svc_app_b": svc("svc_app_b", "org", "project_b", "app", 80),
	}
	var instances []core.Instance
	for _, v := range []struct{ service, app, env, backend string }{
		{"svc_a", "svc_app_a", "env_prod_a", "100.64.0.2:32001"},
		{"svc_a", "svc_app_a", "env_pr_a", "100.64.0.2:32002"},
		{"svc_a", "svc_app_a", "env_pr_b", "100.64.0.2:32003"},
		{"svc_b", "svc_app_b", "env_prod_b", "100.64.0.2:32004"},
	} {
		instances = append(instances, inst(v.env+"db", "org", v.service, v.env, "B", v.backend, core.InstanceHealthy, 100),
			inst(v.env+"app", "org", v.app, v.env, "A", "100.64.0.1:33000", core.InstanceHealthy, 100))
	}
	envs := map[string]core.Environment{
		"env_prod_a": {ID: "env_prod_a", OrgID: "org", ProjectID: "project_a", Kind: core.EnvProduction, DNSCode: "abc234"},
		"env_pr_a":   {ID: "env_pr_a", OrgID: "org", ProjectID: "project_a", Kind: core.EnvPreview, DNSCode: "abc235"},
		"env_pr_b":   {ID: "env_pr_b", OrgID: "org", ProjectID: "project_a", Kind: core.EnvPreview, DNSCode: "abc236"},
		"env_prod_b": {ID: "env_prod_b", OrgID: "org", ProjectID: "project_b", Kind: core.EnvProduction, DNSCode: "abc237"},
	}
	sets := Compute(Input{Services: services, Instances: instances, Environments: envs, Nodes: []string{"A", "B"}})
	plan, err := agentew.Plan(&agentpb.ApplyEnvProxies{Envs: sets["A"]})
	if err != nil || len(plan) != 4 {
		t.Fatalf("plan: %v, %v", plan, err)
	}
	seen := map[string]bool{}
	for _, p := range plan {
		if len(p.Services) != 1 {
			t.Fatal("environments mixed")
		}
		s := p.Services[0]
		if seen[s.Hostname] {
			t.Fatal("stable hostname collision")
		}
		seen[s.Hostname] = true
		for _, i := range instances {
			if i.BackendAddr == s.Backends[0].String() && (i.EnvironmentID != p.EnvID || services[i.ServiceID].ProjectID != p.Labels["berth.project"]) {
				t.Fatal("backend crossed an environment or project")
			}
		}
	}
}

func TestDNSNamespaceRequiresEnvironmentOwnership(t *testing.T) {
	services := map[string]core.Service{
		"svc_app": svc("svc_app", "org", "project", "app", 8080),
		"svc_db":  svc("svc_db", "org", "project", "db", 5432),
	}
	instances := []core.Instance{
		inst("app", "org", "svc_app", "env_prod", "A", "100.64.0.1:32000", core.InstanceHealthy, 100),
		inst("db", "org", "svc_db", "env_prod", "B", "100.64.0.2:32000", core.InstanceHealthy, 100),
	}
	for _, environment := range []core.Environment{
		{ID: "env_prod", OrgID: "foreign", ProjectID: "project", Kind: core.EnvProduction, DNSCode: "abc234"},
		{ID: "env_prod", OrgID: "org", ProjectID: "foreign", Kind: core.EnvProduction, DNSCode: "abc234"},
	} {
		result := Compute(Input{Services: services, Instances: instances, Environments: map[string]core.Environment{environment.ID: environment}, Nodes: []string{"A", "B"}})
		if len(result["A"]) != 0 || len(result["B"]) != 0 {
			t.Fatal("foreign environment metadata granted a route")
		}
	}
}
