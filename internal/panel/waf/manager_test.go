package waf

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/routing"
)

type emptyEdge struct{}

func (emptyEdge) EdgeInput(context.Context, []core.Domain) (*routing.EdgeInput, error) {
	return &routing.EdgeInput{Hosts: map[string]routing.EdgeHost{}}, nil
}
func TestLiveRepositoryPolicyAndFork(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	check(db.System().CreateOrg(ctx, &core.Org{ID: "org"}, "user", nil))
	os := db.Org("org")
	project := &core.Project{ID: "project", Slug: "app"}
	env, e := os.CreateProject(ctx, project)
	check(e)
	svc := &core.Service{ID: "svc", ProjectID: project.ID, Slug: "web"}
	check(os.CreateService(ctx, svc))
	d := core.Domain{ID: "dom", OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "example.com"}
	check(os.CreateDomain(ctx, &d))
	s := core.DefaultWAFSettings()
	s.Production.Enabled = true
	s.AllowRepoConfig = true
	check(os.PutWAFSettings(ctx, project.ID, s))
	m := New(Config{Store: db, Edge: emptyEdge{}})
	p := core.DefaultWAFPlatform()
	p.Enabled = true
	check(m.Put(ctx, p))
	deploy := func(id string, pl int) *core.Deployment {
		dep := &core.Deployment{Status: core.DeployQueued, ID: id, ServiceID: svc.ID, EnvironmentID: env.ID}
		check(os.CreateDeployment(ctx, dep))
		b, _ := json.Marshal(berthjson.Config{WAF: &core.WAFRepo{Paranoia: pl, Mode: "block"}})
		check(os.SetDeploymentJobConfig(ctx, dep.ID, b))
		check(os.UpdateDeploymentStatus(ctx, dep.ID, core.DeployQueued, core.DeployLive, "", time.Now()))
		return dep
	}
	first := deploy("first", 4)
	view := func() *core.WAFProfile {
		t.Helper()
		v, e := m.EdgeInput(ctx, []core.Domain{d})
		check(e)
		return v.Hosts[d.ID].WAF
	}
	if v := view(); v.Paranoia != 2 || !v.Block {
		t.Fatal(v)
	}
	check(os.UpdateDeploymentStatus(ctx, first.ID, core.DeployLive, core.DeploySuperseded, "", time.Now()))
	second := deploy("second", 1)
	if v := view(); v.Paranoia != 1 {
		t.Fatal(v)
	}
	// A rollback's live deployment points to the old saved job configuration.
	check(os.UpdateDeploymentStatus(ctx, second.ID, core.DeployLive, core.DeploySuperseded, "", time.Now()))
	check(os.UpdateDeploymentStatus(ctx, first.ID, core.DeploySuperseded, core.DeployLive, "", time.Now()))
	if v := view(); v.Paranoia != 2 {
		t.Fatal("rollback lost old policy")
	}
	env.FromFork = true
	check(os.UpdateEnvironment(ctx, env))
	if v := view(); v.Block || v.Paranoia != 1 {
		t.Fatal("fork applied repository policy")
	}
	p.Enabled = false
	check(m.Put(ctx, p))
	if view() != nil {
		t.Fatal("disabled platform retained policy")
	}
}
func TestReinstallClearsAcceptedCommands(t *testing.T) {
	m := New(Config{Store: memstore.New()})
	m.installed["node"] = "old"
	m.Reinstall()
	if len(m.installed) != 0 {
		t.Fatal("retry kept accepted state")
	}
	select {
	case <-m.wake:
	default:
		t.Fatal("retry did not wake reconciliation")
	}
}
