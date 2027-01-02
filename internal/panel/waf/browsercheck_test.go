package waf

import (
	"context"
	"reflect"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// checkAgents are connected nodes, of which the named ones cannot grade the browser check.
type checkAgents struct {
	Agents
	offline, old map[string]bool
}

func (a checkAgents) Connected(id string) bool           { return !a.offline[id] }
func (a checkAgents) SupportsEdgeCheckV2(id string) bool { return !a.old[id] }

func TestEdgeInputGradesTheCheckOnlyOnNewNodes(t *testing.T) {
	ctx := context.Background()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	type host = *core.AttackModeProfile
	graded := core.WAFAttackMode{Adaptive: core.AttackModeAdaptiveOn}
	always := core.WAFAttackMode{Enabled: true, Adaptive: core.AttackModeAdaptiveOn}
	surge := core.WAFAttackMode{AutoTriggerRPS: 100, Adaptive: core.AttackModeAdaptiveObserve}
	base := core.AttackModeProfile{Difficulty: core.AttackModeDefaultDifficulty, TTLSeconds: core.AttackModeDefaultTTLMinutes * 60}
	with := func(f func(p *core.AttackModeProfile)) host { p := base; f(&p); return &p }
	for _, tt := range []struct {
		name         string
		offline, old map[string]bool
		mode         core.WAFAttackMode
		want         host
	}{
		{"all new", nil, nil, graded, with(func(p *core.AttackModeProfile) { p.Adaptive, p.V2 = "on", true })},
		{"one old", nil, map[string]bool{"b": true}, graded, nil},
		{"old but away", map[string]bool{"b": true}, map[string]bool{"b": true}, graded, with(func(p *core.AttackModeProfile) { p.Adaptive, p.V2 = "on", true })},
		{"old worker", nil, map[string]bool{"w": true}, graded, with(func(p *core.AttackModeProfile) { p.Adaptive, p.V2 = "on", true })},
		{"everyone is still checked", nil, map[string]bool{"a": true}, always, with(func(p *core.AttackModeProfile) { p.Enabled = true })},
		{"surges are still checked", nil, map[string]bool{"a": true}, surge, with(func(p *core.AttackModeProfile) { p.AutoTriggerRPS = 100 })},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := memstore.New()
			check(db.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil))
			for _, n := range []core.Node{{ID: "a", Ingress: true}, {ID: "b", Ingress: true}, {ID: "w"}} {
				check(db.System().UpsertNode(ctx, &n))
			}
			os := db.Org("org")
			env, err := os.CreateProject(ctx, &core.Project{ID: "proj", Slug: "app"})
			check(err)
			check(os.CreateService(ctx, &core.Service{ID: "svc", ProjectID: "proj", Slug: "web"}))
			dom := core.Domain{ID: "dom", OrgID: "org", ServiceID: "svc", EnvironmentID: env.ID, Hostname: "app.example.com"}
			check(os.CreateDomain(ctx, &dom))
			_, err = os.UpdateWAFSettings(ctx, "proj", func(s *core.WAFSettings) error {
				s.Production.AttackMode = &tt.mode
				return nil
			})
			check(err)
			m := New(Config{Store: db, Edge: emptyEdge{}, Agents: checkAgents{offline: tt.offline, old: tt.old}})
			in, err := m.EdgeInput(ctx, []core.Domain{dom})
			check(err)
			if got := in.Hosts[dom.ID].AttackMode; !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("profile = %+v, want %+v", got, tt.want)
			}
		})
	}
}
