package waf

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
)

func (w *world) state(node string) DetectionNode {
	w.t.Helper()
	ns, err := w.m.BlockNodes(w.ctx)
	w.check(err)
	for _, n := range ns {
		if n.Node == node {
			return n
		}
	}
	w.t.Fatalf("no node %s in %+v", node, ns)
	return DetectionNode{}
}

func (w *world) send(node string, r core.WAFDetectionReport) {
	b, _ := json.Marshal(r)
	w.m.ingestDetections(w.ctx, batch{node: node, data: b})
}

// The report of the ban overtakes that of the level before it. The ban stays, and the other node
// gets it; what the panel confirms is the state it was told.
func TestReportsOutOfOrder(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	srv := w.nodes["n1"].srv
	var reports []core.WAFDetectionReport
	for i := range 60 {
		p := "/.env"
		if i%2 == 1 {
			p = fmt.Sprintf("/v1/r%c%c", 'a'+i%26, 'a'+i/26)
		}
		w.get("n1", "app.example", badClient, p)
		if r := srv.DetectionReport(); r != nil && len(r.Detections) > 0 {
			reports = append(reports, *r)
		}
	}
	if len(reports) < 2 || reports[len(reports)-1].Detections[0].Level != core.WAFLevelBan {
		t.Fatalf("%+v", reports)
	}
	w.send("n1", reports[len(reports)-1])
	w.send("n1", reports[0])
	w.m.reloadBans(w.ctx)
	w.m.pushBans(w.ctx)
	if ds := w.list("org_a", "app"); len(ds) != 1 || ds[0].Level != core.WAFLevelBan || ds[0].Rev != reports[len(reports)-1].Detections[0].Rev {
		t.Fatalf("stored %+v", ds)
	}
	w.want(true, "n2", "app.example")
	w.want(true, "n1", "app.example")
	w.advance(time.Minute)
	if r := srv.DetectionReport(); r != nil && len(r.Detections) > 0 {
		t.Fatalf("told again: %+v", r.Detections)
	}
}

// The answer to an older state arrives when the node has a newer one under way, which is lost.
func TestLateAnswerDoesNotLoseTheBan(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	for range 5 {
		w.get("n1", "app.example", badClient, "/.env")
	}
	w.report(w.nodes["n1"]) // the answer waits for the push below
	w.attack("n1", "app.example", badClient)
	if r := w.nodes["n1"].srv.DetectionReport(); r == nil || len(r.Detections) != 1 || r.Detections[0].Level != core.WAFLevelBan {
		t.Fatalf("%+v", r)
	} // lost on the way
	w.m.pushBans(w.ctx)
	w.want(false, "n2", "app.example")
	w.advance(time.Minute)
	w.tick()
	w.want(true, "n2", "app.example")
}

func TestNodeStateIsWhatTheNodeSays(t *testing.T) {
	w := newWorld(t, "n1", "n2", "n3")
	w.nodes["n2"].okOnly = true
	w.nodes["n3"].refuse = 2
	w.attack("n1", "app.example", badClient)
	w.tick()
	if s := w.state("n1"); s.State != DetectionOK || s.ListVersion == 0 {
		t.Errorf("n1: %+v", s)
	}
	w.want(true, "n2", "app.example") // it works, and the panel does not know whether all of it does
	if s := w.state("n2"); s.State != DetectionUnverified {
		t.Errorf("an old agent's ok: %+v", s)
	}
	if s := w.state("n3"); s.State != DetectionPartial || s.Missing < 2 {
		t.Errorf("without room: %+v", s)
	}
	// It is told everything again after a while, and has room now.
	w.nodes["n3"].refuse = 0
	pushes := len(w.nodes["n3"].pushes)
	w.tick()
	if len(w.nodes["n3"].pushes) != pushes || w.state("n3").State != DetectionPartial {
		t.Error("asked again at once")
	}
	w.advance(banRetry)
	w.tick()
	if s := w.state("n3"); s.State != DetectionOK {
		t.Errorf("with room: %+v", s)
	}

	// The disk of n1 fails: the ban holds there, but would be gone after a restart.
	file := w.nodes["n1"].file + ".bans"
	_ = os.Remove(file)
	w.check(os.MkdirAll(file+"/x", 0o700))
	_, _, err := w.m.ReleaseBan(w.ctx, w.db.Org("org_a"), w.list("org_a", "app")[0].ID, "usr_a")
	w.check(err)
	if s := w.state("n1"); s.State != DetectionUnsaved {
		t.Errorf("not on disk: %+v", s)
	}
	w.check(os.RemoveAll(file))
	w.advance(banRetry)
	w.tick()
	if s := w.state("n1"); s.State != DetectionOK {
		t.Errorf("on disk again: %+v", s)
	}
	// Lifting it a second time changes nothing.
	if _, _, err := w.m.ReleaseBan(w.ctx, w.db.Org("org_a"), w.list("org_a", "app")[0].ID, "usr_a"); !errors.Is(err, core.ErrConflict) {
		t.Errorf("lifted twice: %v", err)
	}
	w.want(false, "n1", "app.example")
}

// A list from before the release arrives after it: nothing comes back.
func TestOldListAfterARelease(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.attack("n1", "app.example", badClient)
	w.connect("n2")
	n2 := w.nodes["n2"]
	old := n2.pushes[len(n2.pushes)-1]
	if !old.Full || len(old.Bans) == 0 {
		t.Fatalf("%+v", old)
	}
	_, _, err := w.m.ReleaseBan(w.ctx, w.db.Org("org_a"), w.list("org_a", "app")[0].ID, "usr_a")
	w.check(err)
	w.want(false, "n2", "app.example")
	if _, err := n2.srv.ApplyBans(old); err != nil {
		t.Fatal(err)
	}
	w.want(false, "n2", "app.example")
	w.connect("n2")
	if _, err := n2.srv.ApplyBans(old); err == nil {
		t.Error("the list of an earlier connection was taken")
	}
	w.want(false, "n2", "app.example")
}

// The clock of a new panel is behind that of the one before it.
func TestPanelClockWentBack(t *testing.T) {
	w := newWorld(t, "n1")
	w.m = New(Config{Store: w.db, Edge: emptyEdge{}, Agents: w})
	w.m.det.now = func() time.Time { return w.now().Add(-time.Hour) }
	_, _ = w.block(w.db.Org("org_a"), inProject("app", badClient), 0)
	w.want(true, "n1", "app.example")
	if s := w.state("n1"); s.State != DetectionOK {
		t.Fatalf("%+v", s)
	}
}

func TestBlockListHasAnEnd(t *testing.T) {
	w := newWorld(t, "n1")
	now := w.now()
	fill := func(n int, org string) {
		w.m.det.mu.Lock()
		defer w.m.det.mu.Unlock()
		w.m.det.blocks = map[string]core.WAFIPBlock{}
		for i := range n {
			id := fmt.Sprintf("%020d-wib_x", i)
			w.m.det.blocks[id] = core.WAFIPBlock{ID: id, OrgID: org, ScopeID: org, Address: fmt.Sprintf("11.0.%d.%d", i>>8, i&255), CreatedAt: now}
		}
	}
	add := func(b core.WAFIPBlock, platform bool) error {
		b.CreatedAt = now
		if platform {
			_, err := w.m.AddBlock(w.ctx, w.db.System().PlatformIPBlocks(), &b)
			return err
		}
		b.OrgID = "org_a"
		_, err := w.m.AddBlock(w.ctx, w.db.Org("org_a"), &b)
		return err
	}
	everybody := core.WAFIPBlock{Scope: core.WAFBlockPlatform, Address: "203.0.113.9"}
	fill(core.WAFMaxNodeBlocks-core.WAFMaxOrgBlocks, "org_x")
	var limit core.ErrWAFBlockLimit
	if err := add(inProject("app", badClient), false); !errors.As(err, &limit) || !limit.Platform || !errors.Is(err, core.ErrConflict) {
		t.Fatalf("an entry no node has room for: %v", err)
	}
	if bs, err := w.db.Org("org_a").WAFIPBlocks(w.ctx, core.WAFIPBlockFilter{Limit: 10}); err != nil || len(bs) != 0 {
		t.Fatalf("stored all the same: %+v, %v", bs, err)
	}
	if err := add(everybody, true); err != nil {
		t.Fatalf("tenants used up the platform's places: %v", err)
	}
	fill(core.WAFMaxNodeBlocks-core.WAFMaxOrgBlocks-1, "org_x")
	if err := add(inProject("app", badClient), false); err != nil {
		t.Fatalf("the last place: %v", err)
	}
}

// Should there be more all the same, the platform's and then the oldest stay, and the nodes are
// shown as holding a part.
func TestTooManyBlocksInTheStore(t *testing.T) {
	w := newWorld(t, "n1")
	var orgs []core.Org
	now := w.now()
	for o := range core.WAFMaxNodeBlocks/core.WAFMaxOrgBlocks + 1 {
		org := core.Org{ID: fmt.Sprintf("org_%02d", o), Slug: fmt.Sprintf("o%02d", o)}
		w.check(w.db.System().CreateOrg(w.ctx, &org, "usr_a", nil))
		orgs = append(orgs, org)
		for i := range core.WAFMaxOrgBlocks {
			n := o*core.WAFMaxOrgBlocks + i
			w.check(w.db.Org(org.ID).CreateWAFIPBlock(w.ctx, &core.WAFIPBlock{ID: fmt.Sprintf("%020d-%s", 1_000_000-n, ids.New("wib")), Scope: core.WAFBanOrganization, Address: fmt.Sprintf("11.%d.%d.%d", n>>16, n>>8&255, n&255), CreatedAt: now}))
		}
	}
	w.check(w.db.System().PlatformIPBlocks().CreateWAFIPBlock(w.ctx, &core.WAFIPBlock{ID: "99999999999999999999-wib_p", Scope: core.WAFBlockPlatform, Address: badClient, CreatedAt: now}))
	got, omitted, err := w.m.readBlocks(w.ctx, orgs, nil, now)
	w.check(err)
	if len(got) != core.WAFMaxNodeBlocks || omitted != core.WAFMaxOrgBlocks+1 {
		t.Fatalf("%d kept, %d left out", len(got), omitted)
	}
	if _, ok := got["99999999999999999999-wib_p"]; !ok {
		t.Fatal("the platform's entry was left out")
	}
	w.tick()
	if s := w.state("n1"); s.State != DetectionPartial || s.Missing != omitted {
		t.Fatalf("%+v", s)
	}
}

// routed is an agent registry that knows the routes of its nodes.
type routed struct {
	*world
	version string
	current bool
}

func (r *routed) RoutesConfirmed(string) (string, bool) { return r.version, r.current }

func TestBlockNeedsListAndRoutes(t *testing.T) {
	w := newWorld(t, "n1")
	r := &routed{world: w, version: "1-a", current: true}
	w.m = New(Config{Store: w.db, Edge: emptyEdge{}, Agents: r})
	w.m.det.now = w.now
	w.connect("n1")
	if s := w.state("n1"); s.State != DetectionOK || s.RouteVersion != "1-a" {
		t.Fatalf("before: %+v", s)
	}
	_, nodes := w.block(w.db.Org("org_a"), inProject("app", badClient), 0)
	if nodes[0].State != DetectionRoutes {
		t.Fatalf("no routes were computed with the block: %+v", nodes)
	}
	in, err := w.m.EdgeInput(w.ctx, nil)
	w.check(err)
	if s := w.state("n1"); s.State != DetectionRoutes { // rendering them may fail yet
		t.Fatalf("the routes were not sent: %+v", s)
	}
	in.Computed("2-b")
	if s := w.state("n1"); s.State != DetectionRoutes || s.RouteVersion != "1-a" {
		t.Fatalf("the node confirmed older routes: %+v", s)
	}
	r.current = false // sent
	if s := w.state("n1"); s.State != DetectionRoutes {
		t.Fatalf("the node has not confirmed the routes: %+v", s)
	}
	r.version, r.current = "2-b", true
	if s := w.state("n1"); s.State != DetectionOK || s.RouteVersion != "2-b" {
		t.Fatalf("after: %+v", s)
	}
	// Detection does not depend on it.
	r.current = false
	if ns, err := w.m.DetectionNodes(w.ctx); err != nil || ns[0].State != DetectionOK {
		t.Fatalf("%+v, %v", ns, err)
	}
}

// A preview cannot ban anybody from production, whatever its settings say.
func TestPreviewBansStayThere(t *testing.T) {
	w := newWorld(t, "n1")
	a := w.db.Org("org_a")
	env := &core.Environment{ID: "env_pr", ProjectID: "prj_app", Kind: core.EnvPreview, Name: "pr-1", Status: core.EnvActive}
	w.check(a.CreateEnvironment(w.ctx, env))
	w.check(a.CreateDomain(w.ctx, &core.Domain{ID: "dom_pr", OrgID: "org_a", ServiceID: "svc_app", EnvironmentID: env.ID, Hostname: "pr-1.example"}))
	_, err := a.UpdateWAFSettings(w.ctx, "prj_app", func(s *core.WAFSettings) error {
		p := core.DefaultWAFDetection()
		p.Mode, p.BanScope = core.WAFDetectEnforce, core.WAFBanOrganization
		s.Previews.Detection = &p
		return nil
	})
	w.check(err)
	s, err := a.WAFSettings(w.ctx, "prj_app")
	w.check(err)
	if p := core.EdgeWAFDetection(*s, core.EnvPreview, "prj_app"); p.BanScope != core.WAFBanEnvironment {
		t.Errorf("the edge is told %s", p.BanScope)
	}
	until := w.now().Add(time.Hour)
	w.send("n1", core.WAFDetectionReport{SentAt: w.now(), Detections: []core.WAFDetection{{ID: fmt.Sprintf("%020d-wfd_%020d", 1, 1), Rev: 1, OrgID: "org_a", ProjectID: "prj_app", EnvironmentID: env.ID, ServiceID: "svc_app",
		Host: "pr-1.example", Client: badClient, Level: core.WAFLevelBan, Scope: core.WAFBanOrganization, ScopeID: "org_a", StartedAt: w.now(), UpdatedAt: w.now(), ExpiresAt: &until}}})
	w.tick()
	w.want(false, "n1", "app.example")
	if ds := w.list("org_a", "app"); len(ds) != 1 || ds[0].ScopeID != env.ID {
		t.Fatalf("%+v", ds)
	}
}

func (w *world) sighting(client string, at time.Time) core.WAFSighting {
	return core.WAFSighting{OrgID: "org_a", ProjectID: "prj_app", EnvironmentID: w.env("org_a", "app"), Host: "app.example", Class: core.WAFScanFiles, Client: client, At: at}
}

func TestSightingTimesOnlySpread(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	now := w.now()
	group := func() core.WAFScanGroup {
		t.Helper()
		gs := w.m.ScanGroups("org_a", "prj_app")
		if len(gs) != 1 {
			t.Fatalf("%+v", gs)
		}
		return gs[0]
	}
	tell := func(node string, sent time.Time, ages ...time.Duration) {
		var rs []core.WAFSighting
		for _, a := range ages {
			rs = append(rs, w.sighting("203.0.113.1", sent.Add(-a)), w.sighting("203.0.113.2", sent.Add(-a)))
		}
		w.send(node, core.WAFDetectionReport{SentAt: sent, Sightings: rs})
	}
	tell("n1", now, time.Minute, 5*time.Hour)
	if g := group(); !g.LastAt.Equal(now.Add(-time.Minute)) || !g.FirstAt.Equal(now.Add(-5*time.Hour)) {
		t.Fatalf("%+v", g)
	}
	// A node three hours ahead, and one three hours behind: their minute is a minute.
	tell("n2", now.Add(3*time.Hour), 30*time.Second)
	if g := group(); !g.LastAt.Equal(now.Add(-30 * time.Second)) {
		t.Fatalf("ahead: %+v", g)
	}
	tell("n2", now.Add(-3*time.Hour), 10*time.Second)
	if g := group(); !g.LastAt.Equal(now.Add(-10*time.Second)) || g.Nodes != 2 {
		t.Fatalf("behind: %+v", g)
	}
}

// The table is full of groups that are over; no node reconnects.
func TestOldGroupsMakeRoom(t *testing.T) {
	w := newWorld(t, "n1")
	fill := func(at time.Time) {
		w.m.det.groups = map[groupKey]map[string]sighting{}
		for i := range maxPanelGroups {
			s := w.sighting("203.0.113.1", at)
			w.m.det.groups[groupKey{"org_x", fmt.Sprint(i), s.Class}] = map[string]sighting{s.Client: {WAFSighting: s, first: at}}
		}
	}
	tell := func() int {
		w.send("n1", core.WAFDetectionReport{SentAt: w.now(), Sightings: []core.WAFSighting{w.sighting("203.0.113.1", w.now()), w.sighting("203.0.113.2", w.now())}})
		return len(w.m.ScanGroups("org_a", "prj_app"))
	}
	fill(w.now())
	if tell() != 0 || len(w.m.det.groups) != maxPanelGroups {
		t.Fatal("more groups than the bound")
	}
	w.advance(25 * time.Hour)
	if tell() != 1 {
		t.Fatal("groups that are over keep a new one out")
	}
	fill(w.now())
	w.advance(25 * time.Hour)
	w.m.det.mu.Lock()
	w.m.det.sweepGroups() // every tick of runDetections
	w.m.det.mu.Unlock()
	if n := len(w.m.det.groups); n != 0 {
		t.Fatalf("%d groups left", n)
	}
}

func TestTalliesPassThrough(t *testing.T) {
	w := newWorld(t, "n1", "n2", "n3")
	tally := func(client string, seq uint64, mod func(*core.WAFSighting)) core.WAFSighting {
		s := w.sighting(client, w.now().Add(2*time.Hour)) // its clock is two hours ahead
		s.Class, s.Tally = core.WAFScanTally, &core.WAFTally{Source: "run", Seq: seq, Requests: 6, Refused: 6, Counts: map[string]int{core.WAFSignalProbe: 6}}
		if mod != nil {
			mod(&s)
		}
		return s
	}
	w.send("n1", core.WAFDetectionReport{SentAt: w.now().Add(2 * time.Hour), Sightings: []core.WAFSighting{
		tally(badClient, 1, nil),
		tally("203.0.113.5", 2, func(s *core.WAFSighting) { s.OrgID = "org_b" }),
		tally("203.0.113.6", 3, func(s *core.WAFSighting) { s.EnvironmentID = "env_none" }),
		tally("203.0.113.7", 4, func(s *core.WAFSighting) { s.Tally = nil }),
	}})
	w.m.det.mu.Lock()
	for id, want := range map[string]int{"n1": 0, "n2": 1, "n3": 1} {
		if got := w.m.det.nodes[id].sightings; len(got) != want || want == 1 && (got[0].Client != badClient || got[0].At.After(w.now())) {
			t.Errorf("%s waits for %+v", id, got)
		}
	}
	w.m.det.mu.Unlock()
	if len(w.m.det.groups) != 0 {
		t.Error("a tally made a group")
	}
	w.m.pushBans(w.ctx)
	// Forty-eight points from elsewhere: a few more requests here are enough.
	visit := func(node string) {
		for i := range 12 {
			if i < 6 {
				w.get(node, "app.example", badClient, "/.env")
			}
			w.get(node, "app.example", badClient, fmt.Sprintf("/v1/r%c", 'a'+i))
		}
	}
	visit("n2")
	w.want(true, "n2", "app.example")
	visit("n1")
	w.want(false, "n1", "app.example") // the same alone
}

// The panel refuses a node's ban (the address is allowed by now) and the node reconnects before it
// hears of it: the ban must not stay with nobody able to see or release it.
func TestRefusedBanIsLiftedAfterAReconnect(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		w := newWorld(t, "n1")
		w.policy("org_a", "app", func(p *core.WAFDetectionPolicy) { p.AllowIPs = []string{badClient} })
		w.attack("n1", "app.example", badClient)
		w.report(w.nodes["n1"])
		if reconnect {
			w.m.det.hello("n1")
		}
		w.tick()
		w.advance(40 * time.Second)
		w.tick()
		if w.banned("n1", "app.example", badClient) {
			t.Errorf("reconnect %v: still banned", reconnect)
		}
	}
}

// 500 counts with long host names are more than a node takes in one message.
func TestSightingsAreSentInPieces(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	long := strings.Repeat(strings.Repeat("a", 60)+".", 4) + "example"
	var rs []core.WAFSighting
	for i := range 500 {
		s := w.sighting(fmt.Sprintf("203.0.%d.%d", i/250+1, i%250+1), w.now())
		s.Host, s.Class = "app.example", core.WAFScanTally
		s.Tally = &core.WAFTally{Source: "abcdefabcdefabcdefabcdef", Seq: uint64(i + 1), Requests: 9, Refused: 9, Counts: map[string]int{core.WAFSignalProbe: 9, core.WAFSignalMethod: 3, core.WAFSignalAuth: 4, core.WAFSignalNotFound: 5}}
		rs = append(rs, s)
	}
	w.send("n1", core.WAFDetectionReport{SentAt: w.now(), Sightings: rs})
	w.m.det.mu.Lock()
	for i := range w.m.det.nodes["n2"].sightings {
		w.m.det.nodes["n2"].sightings[i].Host = long
	}
	w.m.det.mu.Unlock()
	var sizes []int
	w.onSightings = func(b []byte) { sizes = append(sizes, len(b)) }
	w.m.pushBans(w.ctx)
	if len(sizes) < 2 || slices.Max(sizes) > core.WAFMaxSightingBytes || len(w.m.det.nodes["n2"].sightings) != 0 {
		t.Errorf("messages of %v bytes, %d left", sizes, len(w.m.det.nodes["n2"].sightings))
	}
}
