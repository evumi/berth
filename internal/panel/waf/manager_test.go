package waf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/berthjson"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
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

func TestEdgeInputClientIPPolicy(t *testing.T) {
	ctx := context.Background()
	for _, enabled := range []bool{false, true} {
		for _, mode := range []string{"cloudflare", "custom"} {
			t.Run(fmt.Sprintf("enabled=%t/%s", enabled, mode), func(t *testing.T) {
				db := memstore.New()
				routes := &fakeRoutes{}
				m := New(Config{Store: db, Edge: emptyEdge{}, Routes: routes})
				p := core.DefaultWAFPlatform()
				p.Enabled = enabled
				p.ClientIP = core.WAFClientIP{Mode: mode, Header: "X-Real-IP", TrustedCIDRs: []string{"192.0.2.0/24"}}
				if err := m.Put(ctx, p); err != nil {
					t.Fatal(err)
				}
				if routes.called != 1 {
					t.Fatalf("policy update refreshed routes %d times", routes.called)
				}
				want := p.ClientIP
				if mode == "cloudflare" {
					want = core.WAFClientIP{Mode: "cloudflare", TrustedCIDRs: append([]string(nil), m.ranges.CIDRs...)}
				}
				out, err := m.EdgeInput(ctx, nil)
				if err != nil || out.ClientIPPolicy == nil || !reflect.DeepEqual(*out.ClientIPPolicy, want) {
					t.Fatalf("policy = %+v, error = %v, want %+v", out, err, want)
				}
			})
		}
	}
}

type failSecondWAFRead struct {
	store.Store
	system *failSecondWAFSystem
}

func (s *failSecondWAFRead) System() store.SystemStore { return s.system }

type failSecondWAFSystem struct {
	store.SystemStore
	reads int
}

var errClientIPRead = errors.New("client IP read failed")

func (s *failSecondWAFSystem) SystemSetting(ctx context.Context, key string) ([]byte, error) {
	if key == "waf" {
		s.reads++
		if s.reads == 2 {
			return nil, errClientIPRead
		}
	}
	return s.SystemStore.SystemSetting(ctx, key)
}

func TestEdgeInputRejectsClientIPReadFailure(t *testing.T) {
	db := memstore.New()
	s := &failSecondWAFRead{Store: db, system: &failSecondWAFSystem{SystemStore: db.System()}}
	m := New(Config{Store: s, Edge: emptyEdge{}})
	out, err := m.EdgeInput(context.Background(), nil)
	if out != nil || !errors.Is(err, errClientIPRead) {
		t.Fatalf("output = %+v, error = %v", out, err)
	}
}

func TestEdgeInputRejectsUnreadableClientIPPolicy(t *testing.T) {
	ctx := context.Background()
	db := memstore.New()
	m := New(Config{Store: db, Edge: emptyEdge{}})
	if err := db.System().PutSystemSetting(ctx, "waf", []byte("{")); err != nil {
		t.Fatal(err)
	}
	if out, err := m.EdgeInput(ctx, nil); err == nil || out != nil {
		t.Fatalf("unreadable policy returned output=%+v, error=%v", out, err)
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

// Events wait on the node while the panel is away (its upgrade, an agent restart). They keep
// the time they happened when the node's clock is plausible; stamping them on arrival moved a
// whole outage's blocks to the moment the panel came back.
func TestIngestKeepsThePlausibleEventTime(t *testing.T) {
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
	check(os.CreateDomain(ctx, &core.Domain{ID: "dom", OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "example.com"}))
	check(db.System().UpsertNode(ctx, &core.Node{ID: "node", Ingress: true}))
	m := New(Config{Store: db})
	now := time.Now().UTC()
	held := now.Add(-20 * time.Minute).Truncate(time.Millisecond)
	events := []core.WAFEvent{
		{RequestID: "held", At: held},                     // waited through a panel upgrade
		{RequestID: "future", At: now.Add(2 * time.Hour)}, // a node clock that runs ahead
		{RequestID: "ancient", At: now.Add(-72 * time.Hour)},
		{RequestID: "unset"},
		{RequestID: "merged", Count: 40},
		{RequestID: "negative", Count: -5},
		{RequestID: "huge", Count: 1 << 40},
	}
	for i := range events {
		events[i].OrgID, events[i].ServiceID, events[i].EnvironmentID, events[i].Host, events[i].Action = "org", svc.ID, env.ID, "example.com", "block"
	}
	b, _ := json.Marshal(events)
	m.ingestEvents(ctx, batch{node: "node", data: b})
	stored, e := os.WAFEvents(ctx, core.WAFEventFilter{ProjectID: project.ID, Limit: 10})
	check(e)
	if len(stored) != 7 {
		t.Fatalf("%d events stored", len(stored))
	}
	for _, ev := range stored {
		switch ev.RequestID {
		case "merged":
			if ev.Count != 40 {
				t.Errorf("merged count %d", ev.Count)
			}
			continue
		case "negative":
			if ev.Count != 0 {
				t.Errorf("negative count kept: %d", ev.Count)
			}
			continue
		case "huge":
			if ev.Count != maxEventCount {
				t.Errorf("count not bounded: %d", ev.Count)
			}
			continue
		case "held":
			if !ev.At.Equal(held) {
				t.Errorf("held event stamped %v, happened %v", ev.At, held)
			}
		default:
			if d := ev.At.Sub(now); d < -time.Minute || d > time.Minute {
				t.Errorf("%s: an implausible node time %v was kept", ev.RequestID, ev.At)
			}
		}
	}
}

func TestEdgeInputEmitsAttackModeWhenPlatformWAFDisabled(t *testing.T) {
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
	project := &core.Project{ID: "proj", Slug: "app"}
	env, e := os.CreateProject(ctx, project)
	check(e)
	svc := &core.Service{ID: "svc", ProjectID: project.ID, Slug: "web"}
	check(os.CreateService(ctx, svc))
	dom := core.Domain{ID: "dom", OrgID: "org", ServiceID: svc.ID, EnvironmentID: env.ID, Hostname: "app.example.com"}
	check(os.CreateDomain(ctx, &dom))

	_, err := os.UpdateWAFSettings(ctx, project.ID, func(s *core.WAFSettings) error {
		s.Production.AttackMode = &core.WAFAttackMode{
			Enabled:     true,
			Difficulty:  19,
			TTLMinutes:  45,
			BypassPaths: []string{"/healthz"},
		}
		return nil
	})
	check(err)

	// Platform Coraza WAF stays disabled; Attack Mode must still reach EdgeInput.
	m := New(Config{Store: db, Edge: emptyEdge{}})
	in, err := m.EdgeInput(ctx, []core.Domain{dom})
	check(err)
	h, ok := in.Hosts[dom.ID]
	if !ok || h.AttackMode == nil {
		t.Fatalf("expected AttackMode on EdgeHost even with platform WAF disabled, got %+v", h)
	}
	if h.WAF != nil {
		t.Fatalf("expected nil Coraza WAF profile when platform WAF disabled, got %+v", h.WAF)
	}
	if !h.AttackMode.Enabled || h.AttackMode.Difficulty != 19 || h.AttackMode.TTLSeconds != 45*60 || len(h.AttackMode.BypassPaths) != 1 || h.AttackMode.BypassPaths[0] != "/healthz" {
		t.Fatalf("unexpected AttackMode profile: %+v", h.AttackMode)
	}
}
