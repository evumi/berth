package waf

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func (w *world) block(st store.WAFIPBlockStore, b core.WAFIPBlock, d time.Duration) (string, []DetectionNode) {
	w.t.Helper()
	b.CreatedAt, b.CreatedBy, b.Reason = w.now(), "usr_a", "test"
	if d > 0 {
		until := b.CreatedAt.Add(d)
		b.ExpiresAt = &until
	}
	nodes, err := w.m.AddBlock(w.ctx, st, &b)
	w.check(err)
	return b.ID, nodes
}

func inProject(name, address string) core.WAFIPBlock {
	return core.WAFIPBlock{Scope: core.WAFBanProject, ProjectID: "prj_" + name, Address: address}
}

// At once on every node, for its own scope only, with attack detection off and no plugin there.
func TestIPBlockReachesEveryNode(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.policy("org_a", "app", func(p *core.WAFDetectionPolicy) { p.Mode = core.WAFDetectOff })
	w.routes()
	a := w.db.Org("org_a")
	id, nodes := w.block(a, inProject("app", badClient), 15*time.Minute)
	for _, n := range nodes {
		if n.State != DetectionOK {
			t.Fatalf("nodes = %+v", nodes)
		}
	}
	for _, n := range []string{"n1", "n2"} {
		w.want(true, n, "app.example")
		w.want(false, n, "shop.example")
		w.want(false, n, "other.example")
		if w.banned(n, "app.example", "203.0.113.67") {
			t.Fatal("somebody else is blocked")
		}
	}
	w.tick()
	if b, err := a.WAFIPBlock(w.ctx, id); err != nil || b.Blocked != 2 || b.LastHitAt == nil {
		t.Fatalf("hits: %+v, %v", b, err)
	}
	_, _, err := w.m.RemoveBlock(w.ctx, a, id, "usr_a")
	w.check(err)
	w.want(false, "n1", "app.example")
	w.want(false, "n2", "app.example")

	org := core.WAFIPBlock{Scope: core.WAFBanOrganization, Address: "203.0.113.0/24"}
	w.block(a, org, 0)
	w.want(true, "n2", "app.example")
	w.want(true, "n2", "shop.example")
	w.want(false, "n2", "other.example")
	w.block(w.db.System().PlatformIPBlocks(), core.WAFIPBlock{Scope: core.WAFBlockPlatform, Address: badClient}, 0)
	w.want(true, "n1", "other.example")
	w.tick()
	bs, err := w.db.System().PlatformIPBlocks().WAFIPBlocks(w.ctx, core.WAFIPBlockFilter{Limit: 10})
	if err != nil || len(bs) != 1 || bs[0].Blocked != 1 {
		t.Fatalf("platform: %+v, %v", bs, err)
	}
}

func TestIPBlockOutages(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	a := w.db.Org("org_a")
	w.nodes["n2"].up = false
	id, nodes := w.block(a, inProject("app", badClient), time.Hour)
	if !slices.Contains(nodes, DetectionNode{Node: "n2", State: DetectionOffline}) {
		t.Fatalf("an offline node is not reported: %+v", nodes)
	}
	w.want(false, "n2", "app.example")
	w.connect("n2")
	w.want(true, "n2", "app.example")

	// The panel is away: the node keeps the block over its own restart, and ends it itself.
	w.nodes["n1"].up = false
	n := w.nodes["n1"]
	w.start("n1")
	n.up = false
	w.want(true, "n1", "app.example")
	w.advance(time.Hour + time.Second)
	w.want(false, "n1", "app.example")
	w.connect("n1")
	w.want(false, "n1", "app.example")

	// A new panel reads the list from the database.
	_, _ = w.block(a, inProject("app", badClient), 0)
	w.m = New(Config{Store: w.db, Edge: emptyEdge{}, Agents: w})
	w.m.det.now = w.now
	w.tick()
	w.want(true, "n1", "app.example")
	// Lifted while a node is away: it learns so when it is back.
	w.nodes["n1"].up = false
	bs, err := a.WAFIPBlocks(w.ctx, core.WAFIPBlockFilter{ActiveAt: w.now(), Limit: 10})
	w.check(err)
	if len(bs) != 1 || bs[0].ID == id {
		t.Fatalf("in force: %+v", bs)
	}
	_, _, err = w.m.RemoveBlock(w.ctx, a, bs[0].ID, "usr_a")
	w.check(err)
	w.want(true, "n1", "app.example")
	w.connect("n1")
	w.want(false, "n1", "app.example")
}

// A lost answer, a second delivery: nothing changes.
func TestIPBlockStreamFailures(t *testing.T) {
	w := newWorld(t, "n1")
	n := w.nodes["n1"]
	a := w.db.Org("org_a")
	n.loseAnswer = true
	id, _ := w.block(a, inProject("app", badClient), time.Hour)
	w.want(true, "n1", "app.example")
	n.twice = true
	w.tick()
	w.want(true, "n1", "app.example")
	n.loseAnswer = true
	_, _, err := w.m.RemoveBlock(w.ctx, a, id, "usr_a")
	w.check(err)
	w.tick()
	w.want(false, "n1", "app.example")
	pushes := len(n.pushes)
	w.tick()
	if len(n.pushes) != pushes {
		t.Error("an unchanged list is sent again")
	}
}

// Lifting a person's block leaves an automatic ban of the same address alone, and the other way.
func TestIPBlockAndBanTogether(t *testing.T) {
	w := newWorld(t, "n1")
	a := w.db.Org("org_a")
	w.attack("n1", "app.example", badClient)
	w.tick()
	id, _ := w.block(a, inProject("app", badClient), time.Hour)
	_, _, err := w.m.RemoveBlock(w.ctx, a, id, "usr_a")
	w.check(err)
	w.want(true, "n1", "app.example")
	w.block(a, inProject("app", badClient), time.Hour)
	for _, d := range w.list("org_a", "app") {
		if d.BanActive(w.now()) {
			_, _, err := w.m.ReleaseBan(w.ctx, a, d.ID, "usr_a")
			w.check(err)
		}
	}
	w.want(true, "n1", "app.example")
}

func TestIPBlockOldAgent(t *testing.T) {
	w := newWorld(t, "n1", "n2", "n3")
	w.nodes["n2"].noBlocks, w.nodes["n3"].old = true, true
	w.m.det.hello("n2")
	_, nodes := w.block(w.db.Org("org_a"), inProject("app", badClient), 0)
	want := map[string]string{"n1": DetectionOK, "n2": DetectionUnsupported, "n3": DetectionUnsupported}
	for _, n := range nodes {
		if n.State != want[n.Node] {
			t.Errorf("%s = %s, want %s", n.Node, n.State, want[n.Node])
		}
	}
	for _, p := range w.nodes["n2"].pushes {
		for _, b := range p.GetBans() {
			if b.GetBlock() {
				t.Fatal("an agent that does not know blocks was sent one")
			}
		}
	}
	// The automatic bans go on between the two that know them.
	w.attack("n2", "shop.example", badClient)
	w.tick()
	w.want(true, "n1", "shop.example")
	w.want(true, "n2", "shop.example")
}

func TestCheckBlock(t *testing.T) {
	w := newWorld(t, "n1")
	w.check(w.db.System().UpsertNode(w.ctx, &core.Node{ID: "n1", Ingress: true, PublicIP: "198.51.100.10"}))
	w.policy("org_a", "app", func(p *core.WAFDetectionPolicy) { p.AllowIPs = []string{"203.0.113.9", "192.0.2.0/24"} })
	self := netip.MustParseAddr("203.0.114.5")
	for address, want := range map[string][]string{
		badClient:         nil,
		"203.0.113.0/24":  {"allow_list"},
		"203.0.113.9":     {"allow_list"},
		"192.0.2.7":       {"allow_list"},
		"203.0.114.5":     {"self"},
		"203.0.0.0/16":    {"allow_list", "self", "wide"},
		"198.51.100.0/24": {"node!"},
		"173.245.48.7":    {"proxy!"},
		"2001:db8:1::/48": nil,
		"2001:db8:1::/40": {"wide"},
	} {
		b := inProject("app", address)
		b.OrgID = "org_a"
		ps, err := w.m.CheckBlock(w.ctx, &b, self)
		w.check(err)
		var got []string
		for _, p := range ps {
			k := p.Kind
			if p.Hard {
				k += "!"
			}
			got = append(got, k)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", address, got, want)
		}
	}
}

// A project's block that only one kind of environment allows still works for the other.
func TestCheckBlockAllowLists(t *testing.T) {
	w := newWorld(t, "n1")
	env := inProject("app", "203.0.113.9")
	env.Scope, env.EnvironmentID = core.WAFBanEnvironment, w.env("org_a", "app")
	whole := inProject("app", "203.0.113.9")
	check := func(b core.WAFIPBlock, want ...bool) {
		t.Helper()
		b.OrgID = "org_a"
		ps, err := w.m.CheckBlock(w.ctx, &b, netip.Addr{})
		w.check(err)
		if len(ps) != len(want) || len(want) > 0 && (ps[0].Kind != "allow_list" || ps[0].Hard != want[0]) {
			t.Errorf("%s: %+v, want hard %v", b.Scope, ps, want)
		}
	}
	allow := func(production, previews []string) {
		_, err := w.db.Org("org_a").UpdateWAFSettings(w.ctx, "prj_app", func(s *core.WAFSettings) error {
			a, b := core.DefaultWAFDetection(), core.DefaultWAFDetection()
			a.AllowIPs, b.AllowIPs = production, previews
			s.Production.Detection, s.Previews.Detection = &a, &b
			return nil
		})
		w.check(err)
	}
	list := []string{"203.0.113.9"}
	allow(nil, list)
	check(whole, false)
	check(env)
	allow(list, nil)
	check(whole, false)
	check(env, true)
	allow(list, list)
	check(whole, true)
}

// A domain that nothing else puts behind the edge has to go through it while a block covers it.
func TestIPBlockPutsDomainsBehindTheEdge(t *testing.T) {
	w := newWorld(t, "n1")
	hosts := func() (n int) {
		var all []core.Domain
		for _, x := range [][2]string{{"org_a", "app"}, {"org_a", "shop"}, {"org_b", "other"}} {
			ds, err := w.db.Org(x[0]).ProjectDomains(w.ctx, "prj_"+x[1])
			w.check(err)
			all = append(all, ds...)
		}
		cfg, err := w.m.EdgeInput(w.ctx, all)
		w.check(err)
		return len(cfg.Hosts)
	}
	if n := hosts(); n != 0 {
		t.Fatalf("%d hosts behind the edge before", n)
	}
	a := w.db.Org("org_a")
	id, _ := w.block(a, inProject("app", badClient), time.Hour)
	if n := hosts(); n != 1 {
		t.Fatalf("%d hosts, want the project's one", n)
	}
	_, _, err := w.m.RemoveBlock(w.ctx, a, id, "usr_a")
	w.check(err)
	if n := hosts(); n != 0 {
		t.Fatalf("%d hosts behind the edge after", n)
	}
}
