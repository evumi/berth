package waf

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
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
	p.ClientIP = core.WAFClientIP{Mode: "direct", TrustedCIDRs: []string{"192.0.2.0/24"}}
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
	if v := view(); v.ClientIP.Mode != "cloudflare" || !reflect.DeepEqual(v.ClientIP.TrustedCIDRs, defaultRanges().CIDRs) {
		t.Fatal("legacy direct policy did not receive official Cloudflare ranges")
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

func TestClientIPSettingsCompatibility(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"direct", "cloudflare", "custom"} {
		t.Run(mode, func(t *testing.T) {
			db := memstore.New()
			m := New(Config{Store: db})
			p := core.DefaultWAFPlatform()
			p.ClientIP = core.WAFClientIP{Mode: mode, Header: "X-Real-IP", TrustedCIDRs: []string{"192.0.2.0/24"}}
			want := p.ClientIP
			if mode != "custom" {
				want = core.WAFClientIP{Mode: "cloudflare", TrustedCIDRs: []string{}}
			}
			// Seed a previous release's saved settings without going through Put.
			b, _ := json.Marshal(p)
			if err := db.System().PutSystemSetting(ctx, "waf", b); err != nil {
				t.Fatal(err)
			}
			got, err := m.Settings(ctx)
			if err != nil || !reflect.DeepEqual(got.ClientIP, want) {
				t.Fatalf("read: %+v, %v", got.ClientIP, err)
			}
			if err := m.Put(ctx, p); err != nil {
				t.Fatal(err)
			}
			b, err = db.System().SystemSetting(ctx, "waf")
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(b, &got); err != nil || !reflect.DeepEqual(got.ClientIP, want) {
				t.Fatalf("write: %+v, %v", got.ClientIP, err)
			}
		})
	}
}
// TestViewIncludesPreparingNodeError reproduces the gap where sync (which already reconciles
// PreparingIngress nodes, not just full ingress members) records a node error for a node still
// being promoted, but View dropped that node entirely until promotion either finished or timed
// out: the operator had no way to see the real cause from the WAF page while it was happening.
func TestViewIncludesPreparingNodeError(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	if err := st.System().UpsertNode(ctx, &core.Node{ID: "n1", IngressPhase: "plugins"}); err != nil {
		t.Fatal(err)
	}
	m := New(Config{Store: st})
	m.nodeError("n1", "upgrade this agent to the panel release before enabling WAF")
	v, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Nodes) != 1 || v.Nodes[0].Node != "n1" || v.Nodes[0].State != "failed" || v.Nodes[0].Error == "" {
		t.Fatalf("preparing node error not visible: %+v", v.Nodes)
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

// ingestEvents bounds request_id/method/client_ip but, before this, not Host: an oversized
// value (memstore's CreateDomain, unlike the real product's input validation path, does not
// itself reject one) would otherwise reach the retained event store unbounded.
func TestIngestEventsBoundsHost(t *testing.T) {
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
	longHost := strings.Repeat("a", 254) + ".example.com" // over the 253-byte bound
	check(os.CreateDomain(ctx, &core.Domain{ID: "dom-long", OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: longHost}))
	check(os.CreateDomain(ctx, &core.Domain{ID: "dom-ok", OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "example.com"}))
	check(db.System().UpsertNode(ctx, &core.Node{ID: "node", Ingress: true}))

	m := New(Config{Store: db})
	send := func(host string) {
		b, _ := json.Marshal([]core.WAFEvent{{OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID, Host: host, Action: "block", RequestID: "r1"}})
		m.ingestEvents(ctx, batch{node: "node", data: b})
	}

	send(longHost)
	stats, e := os.WAFStats(ctx, project.ID)
	check(e)
	if stats.Total != 0 {
		t.Fatalf("an over-length host should have been dropped, got %d events", stats.Total)
	}

	// A normal-length, actually-owned host must still be ingested.
	send("example.com")
	stats, e = os.WAFStats(ctx, project.ID)
	check(e)
	if stats.Total != 1 {
		t.Fatalf("a legitimate event should have been ingested, got %d", stats.Total)
	}
}
