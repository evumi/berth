package releasepolicy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

var gateNow = time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)

type gateEnv struct {
	t   *testing.T
	st  *memstore.Store
	os  store.OrgStore
	env *core.Environment
	svc *core.Service
}

func newGateEnv(t *testing.T) *gateEnv {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org1"}, "usr1", nil); err != nil {
		t.Fatal(err)
	}
	os := st.Org("org1")
	env, err := os.CreateProject(ctx, &core.Project{ID: "prj1"})
	if err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{ID: "svc1", ProjectID: "prj1", Slug: "web", Port: 8080, Replicas: 1}
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	return &gateEnv{t: t, st: st, os: os, env: env, svc: svc}
}

func (g *gateEnv) policy(p core.ReleasePolicy) {
	g.t.Helper()
	p.ProjectID = "prj1"
	if err := g.os.PutReleasePolicy(context.Background(), &p); err != nil {
		g.t.Fatal(err)
	}
}

func (g *gateEnv) deployment(id, trigger string, mut func(*core.Deployment)) *core.Deployment {
	g.t.Helper()
	d := &core.Deployment{ID: id, ProjectID: "prj1", ServiceID: "svc1", EnvironmentID: g.env.ID, Status: core.DeployQueued, Trigger: trigger,
		CreatedBy: "usr_dev", CreatedAt: gateNow.Add(-time.Hour)}
	if mut != nil {
		mut(d)
	}
	if err := g.os.CreateDeployment(context.Background(), d); err != nil {
		g.t.Fatal(err)
	}
	return d
}

func (g *gateEnv) approve(depID string, users ...string) {
	g.t.Helper()
	for _, u := range users {
		if err := g.os.AddDeploymentApproval(context.Background(), &core.DeploymentApproval{DeploymentID: depID, UserID: u, Decision: core.ApprovalApproved}); err != nil {
			g.t.Fatal(err)
		}
	}
}

func (g *gateEnv) gate(d *core.Deployment) (string, error) {
	return Gate(func() time.Time { return gateNow })(context.Background(), g.os, d, g.svc, g.env)
}

func TestApplies(t *testing.T) {
	tests := []struct {
		name string
		svc  core.Service
		want bool
	}{
		{"app", core.Service{}, true},
		{"git app", core.Service{Source: core.Source{Type: core.SourceGit}}, true},
		{"database", core.Service{Source: core.Source{Type: core.SourceDatabase}}, false},
		{"platform service", core.Service{Platform: "analytics"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Applies(&tt.svc); got != tt.want {
				t.Fatalf("Applies = %v", got)
			}
		})
	}
}

func TestGate(t *testing.T) {
	frozen := core.FreezeWindow{Name: "Holiday", Kind: core.FreezeOnce, Start: gateNow.Add(-time.Hour), End: gateNow.Add(time.Hour)}
	needTwo := core.ReleasePolicy{RequiredApprovals: 2, ApprovalTimeoutHours: 24}
	tests := []struct {
		name     string
		policy   *core.ReleasePolicy
		trigger  string
		mut      func(*core.Deployment)
		env      func(*core.Environment)
		svc      func(*core.Service)
		approve  []string
		wantHold string // substring
		wantErr  string // substring
	}{
		{name: "no policy", trigger: "manual"},
		{name: "freeze refuses", policy: &core.ReleasePolicy{Freezes: []core.FreezeWindow{frozen}}, trigger: "manual", wantErr: "Holiday"},
		{name: "freeze refuses a push too", policy: &core.ReleasePolicy{Freezes: []core.FreezeWindow{frozen}}, trigger: "push", wantErr: "frozen"},
		{name: "freeze never stops a rollback", policy: &core.ReleasePolicy{Freezes: []core.FreezeWindow{frozen}}, trigger: "rollback"},
		{name: "freeze over", policy: &core.ReleasePolicy{Freezes: []core.FreezeWindow{{Name: "Past", Kind: core.FreezeOnce, Start: gateNow.Add(-3 * time.Hour), End: gateNow.Add(-time.Hour)}}}, trigger: "manual"},
		{name: "missing approvals hold", policy: &needTwo, trigger: "manual", wantHold: "0 of 2"},
		{name: "one of two holds", policy: &needTwo, trigger: "manual", approve: []string{"usr_a"}, wantHold: "1 of 2"},
		{name: "enough approvals pass", policy: &needTwo, trigger: "manual", approve: []string{"usr_a", "usr_b"}},
		{name: "own approval does not count when forbidden", policy: &core.ReleasePolicy{RequiredApprovals: 2, ForbidSelfApproval: true}, trigger: "manual", approve: []string{"usr_dev", "usr_a"}, wantHold: "1 of 2"},
		{name: "own approval counts by default", policy: &needTwo, trigger: "manual", approve: []string{"usr_dev", "usr_a"}},
		{name: "self approval alone", policy: &core.ReleasePolicy{RequiredApprovals: 1}, trigger: "manual", approve: []string{"usr_dev"}},
		{name: "self approval alone, forbidden", policy: &core.ReleasePolicy{RequiredApprovals: 1, ForbidSelfApproval: true}, trigger: "manual", approve: []string{"usr_dev"}, wantHold: "0 of 1"},
		{name: "override reason passes freeze and approvals", policy: &core.ReleasePolicy{RequiredApprovals: 2, Freezes: []core.FreezeWindow{frozen}}, trigger: "manual",
			mut: func(d *core.Deployment) { d.OverrideReason = "hotfix" }},
		{name: "rollback needs no approval by default", policy: &needTwo, trigger: "rollback"},
		{name: "rollback under approval when asked", policy: &core.ReleasePolicy{RequiredApprovals: 1, RollbackNeedsApproval: true}, trigger: "rollback", wantHold: "0 of 1"},
		{name: "preview environment", policy: &needTwo, trigger: "manual", env: func(e *core.Environment) { e.Kind = core.EnvPreview }},
		{name: "config trigger", policy: &core.ReleasePolicy{RequiredApprovals: 2, Freezes: []core.FreezeWindow{frozen}}, trigger: "config"},
		{name: "scale trigger", policy: &core.ReleasePolicy{RequiredApprovals: 2, Freezes: []core.FreezeWindow{frozen}}, trigger: core.TriggerScale},
		{name: "migrate trigger", policy: &core.ReleasePolicy{RequiredApprovals: 2, Freezes: []core.FreezeWindow{frozen}}, trigger: core.TriggerMigrate},
		{name: "database service", policy: &core.ReleasePolicy{RequiredApprovals: 2, Freezes: []core.FreezeWindow{frozen}}, trigger: "manual",
			svc: func(s *core.Service) { s.Source = core.Source{Type: core.SourceDatabase} }},
		{name: "platform service", policy: &core.ReleasePolicy{RequiredApprovals: 2, Freezes: []core.FreezeWindow{frozen}}, trigger: "manual",
			svc: func(s *core.Service) { s.Platform = "analytics" }},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGateEnv(t)
			if tt.policy != nil {
				g.policy(*tt.policy)
			}
			if tt.env != nil {
				tt.env(g.env)
			}
			if tt.svc != nil {
				tt.svc(g.svc)
			}
			d := g.deployment("dep_"+string(rune('a'+i)), tt.trigger, tt.mut)
			g.approve(d.ID, tt.approve...)
			hold, err := g.gate(d)
			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || hold != "" {
					t.Fatalf("hold %q err %v, want error containing %q", hold, err, tt.wantErr)
				}
			case tt.wantHold != "":
				if err != nil || !strings.Contains(hold, tt.wantHold) {
					t.Fatalf("hold %q err %v, want hold containing %q", hold, err, tt.wantHold)
				}
			default:
				if err != nil || hold != "" {
					t.Fatalf("hold %q err %v, want the release to pass", hold, err)
				}
			}
		})
	}
}

func TestGateOrgDefaultPolicy(t *testing.T) {
	g := newGateEnv(t)
	if err := g.os.PutReleasePolicy(context.Background(), &core.ReleasePolicy{RequiredApprovals: 1}); err != nil {
		t.Fatal(err)
	}
	hold, err := g.gate(g.deployment("dep_1", "manual", nil))
	if err != nil || hold == "" {
		t.Fatalf("org default not applied: %q %v", hold, err)
	}
}

// brokenPolicies is an org store whose release policy cannot be read.
type brokenPolicies struct{ store.OrgStore }

func (brokenPolicies) ReleasePolicy(context.Context, string) (*core.ReleasePolicy, error) {
	return nil, errors.New("disk on fire")
}

func TestGateFailsClosedOnUnreadablePolicy(t *testing.T) {
	g := newGateEnv(t)
	d := g.deployment("dep_1", "manual", nil)
	hold, err := Gate(func() time.Time { return gateNow })(context.Background(), brokenPolicies{g.os}, d, g.svc, g.env)
	if err == nil || hold != "" {
		t.Fatalf("hold %q err %v, want a refusal", hold, err)
	}
	if strings.Contains(err.Error(), "disk on fire") {
		t.Errorf("internal error leaked: %v", err)
	}
	// Releases the policy does not govern still pass without reading it.
	if hold, err := Gate(func() time.Time { return gateNow })(context.Background(), brokenPolicies{g.os}, g.deployment("dep_2", "config", nil), g.svc, g.env); err != nil || hold != "" {
		t.Fatalf("config deployment: %q %v", hold, err)
	}
}

func TestCheck(t *testing.T) {
	g := newGateEnv(t)
	g.policy(core.ReleasePolicy{RequiredApprovals: 2})
	d := g.deployment("dep_1", "manual", nil)
	g.approve(d.ID, "usr_a", "usr_b")
	dec, err := Check(context.Background(), g.os, d, g.svc, gateNow)
	if err != nil || dec.Outcome != Allow || dec.Approved != 2 || dec.Required != 2 {
		t.Fatalf("%+v %v", dec, err)
	}
	g.approve(d.ID) // no-op
	if err := g.os.AddDeploymentApproval(context.Background(), &core.DeploymentApproval{DeploymentID: d.ID, UserID: "usr_c", Decision: core.ApprovalRejected}); err != nil {
		t.Fatal(err)
	}
	if dec, _ := Check(context.Background(), g.os, d, g.svc, gateNow); dec.Approved != 2 {
		t.Fatalf("a rejection counted as approval: %+v", dec)
	}
}

func TestSweeper(t *testing.T) {
	type held struct {
		id    string
		age   time.Duration
		other bool // in a project with its own policy
	}
	tests := []struct {
		name      string
		policy    *core.ReleasePolicy
		deploys   []held
		cancelled []string
		wantMsg   string
	}{
		{"default 24h", nil, []held{{"old", 25 * time.Hour, false}, {"fresh", 23 * time.Hour, false}}, []string{"old"}, "24 hour"},
		{"policy timeout", &core.ReleasePolicy{RequiredApprovals: 1, ApprovalTimeoutHours: 2}, []held{{"old", 3 * time.Hour, false}, {"fresh", time.Hour, false}}, []string{"old"}, "2 hour"},
		{"policy without a timeout uses 24h", &core.ReleasePolicy{RequiredApprovals: 1}, []held{{"a", 10 * time.Hour, false}, {"b", 30 * time.Hour, false}}, []string{"b"}, "24 hour"},
		{"long timeout keeps older ones", &core.ReleasePolicy{RequiredApprovals: 1, ApprovalTimeoutHours: 72}, []held{{"a", 30 * time.Hour, false}}, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := newGateEnv(t)
			ctx := context.Background()
			if tt.policy != nil {
				g.policy(*tt.policy)
			}
			for _, h := range tt.deploys {
				g.deployment(h.id, "manual", nil)
				if err := g.os.SetDeploymentAwaiting(ctx, h.id, gateNow.Add(-h.age)); err != nil {
					t.Fatal(err)
				}
			}
			// Neither held nor queued deployments are touched.
			g.deployment("plain", "manual", nil)
			g.deployment("done", "manual", func(d *core.Deployment) { d.Status = core.DeployLive })
			var got []string
			var msgs []string
			s := &Sweeper{Store: g.st, Now: func() time.Time { return gateNow }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				Cancelled: func(d core.Deployment, msg string) {
					if d.Status != core.DeployCancelled {
						t.Errorf("Cancelled told about a %s deployment", d.Status)
					}
					got = append(got, d.ID)
					msgs = append(msgs, msg)
				}}
			s.Sweep(ctx)
			if strings.Join(got, ",") != strings.Join(tt.cancelled, ",") {
				t.Fatalf("cancelled %v, want %v", got, tt.cancelled)
			}
			for _, m := range msgs {
				if !strings.Contains(m, tt.wantMsg) {
					t.Errorf("message %q lacks %q", m, tt.wantMsg)
				}
			}
			for _, h := range tt.deploys {
				d, _ := g.os.Deployment(ctx, h.id)
				want := core.DeployQueued
				for _, c := range tt.cancelled {
					if c == h.id {
						want = core.DeployCancelled
					}
				}
				if d.Status != want {
					t.Errorf("%s is %s, want %s", h.id, d.Status, want)
				}
				if want == core.DeployCancelled && !strings.Contains(d.Error, tt.wantMsg) {
					t.Errorf("%s error %q", h.id, d.Error)
				}
			}
			if d, _ := g.os.Deployment(ctx, "plain"); d.Status != core.DeployQueued {
				t.Errorf("an unheld queued deployment was touched: %s", d.Status)
			}
			if d, _ := g.os.Deployment(ctx, "done"); d.Status != core.DeployLive {
				t.Errorf("a live deployment was touched: %s", d.Status)
			}
			// A second sweep has nothing left to do.
			got = nil
			s.Sweep(ctx)
			if len(got) != 0 {
				t.Errorf("second sweep cancelled %v", got)
			}
		})
	}
}

// sweeper builds a Sweeper at now that records what it cancelled and released.
func (g *gateEnv) sweeper(now time.Time, cancelled, released *[]string) *Sweeper {
	return &Sweeper{Store: g.st, Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Cancelled: func(d core.Deployment, _ string) { *cancelled = append(*cancelled, d.ID) },
		Released:  func(d core.Deployment, _ string) { *released = append(*released, d.ID) }}
}

func (g *gateEnv) hold(id string, since time.Time) {
	g.t.Helper()
	if err := g.os.SetDeploymentAwaiting(context.Background(), id, since); err != nil {
		g.t.Fatal(err)
	}
}

func TestSweeperReleases(t *testing.T) {
	ctx := context.Background()
	freeze := core.FreezeWindow{Name: "Holiday", Kind: core.FreezeOnce, Start: gateNow.Add(-time.Hour), End: gateNow.Add(time.Hour)}

	t.Run("approved during a freeze stays held, then a sweep after it releases it", func(t *testing.T) {
		g := newGateEnv(t)
		g.policy(core.ReleasePolicy{RequiredApprovals: 1, ApprovalTimeoutHours: 24, Freezes: []core.FreezeWindow{freeze}})
		d := g.deployment("dep_1", "manual", nil)
		g.approve(d.ID, "usr_a")
		g.hold(d.ID, gateNow.Add(-30*time.Minute))
		var cancelled, released []string

		g.sweeper(gateNow, &cancelled, &released).Sweep(ctx)
		if got, _ := g.os.Deployment(ctx, d.ID); !got.AwaitingApproval || got.Status != core.DeployQueued {
			t.Fatalf("released during the freeze: %+v", got)
		}
		if len(released) != 0 || len(cancelled) != 0 {
			t.Fatalf("released %v cancelled %v during the freeze", released, cancelled)
		}

		after := gateNow.Add(2 * time.Hour)
		g.sweeper(after, &cancelled, &released).Sweep(ctx)
		got, _ := g.os.Deployment(ctx, d.ID)
		if got.AwaitingApproval || got.Status != core.DeployQueued || !got.AwaitingSince.IsZero() {
			t.Fatalf("not released after the freeze: %+v", got)
		}
		if strings.Join(released, ",") != "dep_1" || len(cancelled) != 0 {
			t.Fatalf("released %v cancelled %v", released, cancelled)
		}
		// Released once: a further sweep has nothing to do.
		g.sweeper(after, &cancelled, &released).Sweep(ctx)
		if len(released) != 1 {
			t.Fatalf("released again: %v", released)
		}
	})

	t.Run("short of approvals is left alone", func(t *testing.T) {
		g := newGateEnv(t)
		g.policy(core.ReleasePolicy{RequiredApprovals: 2, ApprovalTimeoutHours: 24, ForbidSelfApproval: true})
		ids := []string{"none", "one", "self"}
		for _, id := range ids {
			g.deployment(id, "manual", nil)
			g.hold(id, gateNow.Add(-time.Hour))
		}
		g.approve("one", "usr_a")
		g.approve("self", "usr_dev", "usr_a") // the creator's approval does not count
		var cancelled, released []string
		g.sweeper(gateNow, &cancelled, &released).Sweep(ctx)
		for _, id := range ids {
			if got, _ := g.os.Deployment(ctx, id); !got.AwaitingApproval || got.Status != core.DeployQueued {
				t.Errorf("%s was changed: %+v", id, got)
			}
		}
		if len(released) != 0 || len(cancelled) != 0 {
			t.Fatalf("released %v cancelled %v", released, cancelled)
		}
	})

	t.Run("nothing to release without enough approvals", func(t *testing.T) {
		g := newGateEnv(t)
		g.policy(core.ReleasePolicy{RequiredApprovals: 2, ApprovalTimeoutHours: 24})
		d := g.deployment("dep_1", "manual", nil)
		g.approve(d.ID, "usr_a")
		g.hold(d.ID, gateNow.Add(-time.Hour))
		var cancelled, released []string
		g.sweeper(gateNow, &cancelled, &released).Sweep(ctx)
		if got, _ := g.os.Deployment(ctx, d.ID); !got.AwaitingApproval || got.Status != core.DeployQueued {
			t.Fatalf("%+v", got)
		}
		if len(released) != 0 || len(cancelled) != 0 {
			t.Fatalf("released %v cancelled %v", released, cancelled)
		}
	})

	t.Run("past the timeout it is cancelled, not released", func(t *testing.T) {
		g := newGateEnv(t)
		g.policy(core.ReleasePolicy{RequiredApprovals: 1, ApprovalTimeoutHours: 2})
		d := g.deployment("dep_1", "manual", nil)
		g.approve(d.ID, "usr_a") // would be allowed
		g.hold(d.ID, gateNow.Add(-3*time.Hour))
		var cancelled, released []string
		g.sweeper(gateNow, &cancelled, &released).Sweep(ctx)
		if got, _ := g.os.Deployment(ctx, d.ID); got.Status != core.DeployCancelled {
			t.Fatalf("status %s", got.Status)
		}
		if strings.Join(cancelled, ",") != "dep_1" || len(released) != 0 {
			t.Fatalf("released %v cancelled %v", released, cancelled)
		}
	})

	t.Run("no Released callback is fine", func(t *testing.T) {
		g := newGateEnv(t)
		g.policy(core.ReleasePolicy{RequiredApprovals: 1})
		d := g.deployment("dep_1", "manual", nil)
		g.approve(d.ID, "usr_a")
		g.hold(d.ID, gateNow.Add(-time.Hour))
		s := &Sweeper{Store: g.st, Now: func() time.Time { return gateNow }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		s.Sweep(ctx)
		if got, _ := g.os.Deployment(ctx, d.ID); got.AwaitingApproval {
			t.Fatalf("not released: %+v", got)
		}
	})
}
