package waf

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func TestEdgeInputCarriesEnabledRules(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	must(db.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil))
	os := db.Org("org")
	project := &core.Project{ID: "project", Slug: "app"}
	env, e := os.CreateProject(ctx, project)
	must(e)
	svc := &core.Service{ID: "svc", ProjectID: project.ID, Slug: "web"}
	must(os.CreateService(ctx, svc))
	d := core.Domain{ID: "dom", OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "example.com"}
	must(os.CreateDomain(ctx, &d))

	mk := func(code int, scope string, enabled bool) core.WAFRule {
		return core.WAFRule{ID: fmt.Sprintf("wfr_%d", code), Code: code, Name: "n", Enabled: enabled, Action: "block", Scope: scope,
			Conditions: []core.WAFCondition{{Field: "path", Op: "under", Values: []string{"/wp-admin"}}}}
	}
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.Rules = []core.WAFRule{mk(970000, "all", true), mk(970001, "previews", true), mk(970002, "production", false)}
	s.NextRuleCode = 970003
	must(os.PutWAFSettings(ctx, project.ID, s))
	m := New(Config{Store: db, Edge: emptyEdge{}})
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	must(m.Put(ctx, p))

	in, e := m.EdgeInput(ctx, []core.Domain{d})
	must(e)
	prof := in.Hosts[d.ID].WAF
	if prof == nil || len(prof.Rules) != 1 || prof.Rules[0].Code != 970000 || prof.Rules[0].Name != "" {
		t.Fatalf("production profile rules: %+v", prof)
	}
	id := prof.ID
	// Editing a rule leaves the profile ID, hence the engine's compiled instance, alone.
	s.Rules[0].Action = "log"
	s.Rules = append(s.Rules, mk(970003, "all", true))
	s.NextRuleCode = 970004
	must(os.PutWAFSettings(ctx, project.ID, s))
	in, e = m.EdgeInput(ctx, []core.Domain{d})
	must(e)
	if got := in.Hosts[d.ID].WAF; got.ID != id || len(got.Rules) != 2 {
		t.Fatalf("after edit: id %s (was %s), rules %+v", got.ID, id, got.Rules)
	}
}

type ruleAgents struct{ supported map[string]bool }

func (a ruleAgents) Connected(string) bool { return true }
func (ruleAgents) Send(context.Context, string, *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	return &agentpb.CommandResult{}, nil
}
func (ruleAgents) LastHeartbeat(string) (*agentpb.Heartbeat, bool) { return nil, false }
func (a ruleAgents) SupportsWAFRules(n string) bool                { return a.supported[n] }

// rateAgents also tells which agents count requests.
type rateAgents struct {
	ruleAgents
	rate map[string]bool
}

func (a rateAgents) SupportsWAFRateLimit(n string) bool { return a.rate[n] }

func TestRulesUnsupportedNodes(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	for _, n := range []*core.Node{{ID: "old", Ingress: true}, {ID: "new", Ingress: true}, {ID: "app", Ingress: false}} {
		if err := st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	m := New(Config{Store: st, Agents: ruleAgents{supported: map[string]bool{"new": true}}})
	got, err := m.RulesUnsupported(ctx)
	if err != nil || !slices.Equal(got, []string{"old"}) {
		t.Fatalf("%v %v", got, err)
	}
	v, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]bool{}
	for _, n := range v.Nodes {
		flags[n.Node] = n.RulesUnsupported
	}
	if !flags["old"] || flags["new"] || len(flags) != 2 {
		t.Fatalf("view flags %v", flags)
	}
	// Agents that cannot answer the question (no capability source) are never reported.
	m2 := New(Config{Store: st, Agents: nil})
	if got, err := m2.RulesUnsupported(ctx); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}

// Rate rules need their own capability: an agent that evaluates rules but does not count requests
// is reported, and shows it on its status.
func TestRateUnsupportedNodes(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	for _, n := range []*core.Node{{ID: "old", Ingress: true}, {ID: "mid", Ingress: true}, {ID: "new", Ingress: true}, {ID: "app", Ingress: false}} {
		if err := st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	agents := rateAgents{ruleAgents{supported: map[string]bool{"mid": true, "new": true}}, map[string]bool{"new": true}}
	m := New(Config{Store: st, Agents: agents})
	got, err := m.RateUnsupported(ctx)
	if err != nil || !slices.Equal(got, []string{"mid", "old"}) && !slices.Equal(got, []string{"old", "mid"}) {
		t.Fatalf("%v %v", got, err)
	}
	v, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]bool{}
	for _, n := range v.Nodes {
		flags[n.Node] = n.RateUnsupported
	}
	if !flags["old"] || !flags["mid"] || flags["new"] {
		t.Fatalf("view flags %v", flags)
	}
	// A source that cannot answer the question reports nobody.
	m2 := New(Config{Store: st, Agents: ruleAgents{supported: map[string]bool{}}})
	if got, err := m2.RateUnsupported(ctx); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}
