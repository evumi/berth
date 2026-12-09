package deploy

import (
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// The engine's network aliases are the bare slug and the service hostnames only. The
// search-domain form `<slug>.agent.berth.internal` is answered by the agent's DNS, never by an
// engine alias: the engine would answer ahead of it with its local container, a draining or
// starting copy included, for 600 s, and the bare slug (searched through that name) with it.
func TestServiceNetworkAliasesNeverCarrySearchDomainName(t *testing.T) {
	env := &core.Environment{ID: "env_a", Kind: core.EnvProduction, DNSCode: "abcdef"}
	svc := &core.Service{ID: "svc_x", Slug: "pg"}
	got := serviceNetworkAliases([]string{"pg"}, svc, env)
	want := append([]string{"pg"}, svc.ServiceHostnames(*env)...)
	if !slices.Equal(got, want) {
		t.Errorf("aliases %v, want %v", got, want)
	}
	for _, a := range got {
		if strings.HasSuffix(a, "."+databases.AgentSearchDomain) {
			t.Errorf("alias %q is in the agent's search domain", a)
		}
	}
	if member := serviceNetworkAliases([]string{databases.MemberAlias("pg", 1)}, svc, env); len(member) != 1 {
		t.Errorf("member alias list %v must stay untouched", member)
	}
}
