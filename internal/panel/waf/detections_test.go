package waf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/edge"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/store"
)

// The tests here run the real edge of several nodes against the real manager; only the stream
// between them is a fake, which can be cut, lose answers and deliver twice.

type testNode struct {
	id   string
	srv  *edge.Server
	file string
	up   bool
	old  bool // an agent without attack detection
	// noBlocks: one with it that does not know the IP block list yet.
	noBlocks bool
	noGroups bool // one that does not take what other nodes saw
	// okOnly: an agent that answers ok to a ban list and nothing more, and knows no revisions.
	okOnly bool
	refuse uint32 // entries it says it has no room for
	// loseAnswer applies a push and loses the answer; twice delivers it a second time.
	loseAnswer, twice bool
	pushes            []*agentpb.SetWAFBans
	events, sightings int           // deliveries
	hang              chan struct{} // pushes wait for it
}

type world struct {
	onSightings func([]byte)
	t           *testing.T
	ctx         context.Context
	db          store.Store
	m           *Manager
	mu          sync.Mutex
	nowAt       time.Time
	nodes       map[string]*testNode
	v           int
}

func (w *world) now() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.nowAt }
func (w *world) advance(d time.Duration) {
	w.mu.Lock()
	w.nowAt = w.nowAt.Add(d)
	w.mu.Unlock()
}

func (w *world) Connected(id string) bool { return w.nodes[id] != nil && w.nodes[id].up }
func (w *world) SupportsAttackDetection(id string) bool {
	return w.nodes[id] != nil && !w.nodes[id].old
}
func (w *world) SupportsWAFIPBlocks(id string) bool {
	return w.SupportsAttackDetection(id) && !w.nodes[id].noBlocks
}
func (w *world) SupportsWAFScanGroups(id string) bool {
	return w.SupportsAttackDetection(id) && !w.nodes[id].noGroups
}
func (w *world) LastHeartbeat(string) (*agentpb.Heartbeat, bool) { return nil, false }
func (w *world) Send(_ context.Context, id string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	n := w.nodes[id]
	if !n.up {
		return nil, errors.New("offline")
	}
	if evs := m.GetWafAppEventsJson(); evs != nil {
		w.mu.Lock()
		n.events++
		w.mu.Unlock()
		if err := n.srv.ApplyAppEvents(evs); err != nil {
			return &agentpb.CommandResult{Error: err.Error()}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	if b := m.GetWafSightingsJson(); b != nil {
		w.mu.Lock()
		n.sightings++
		if w.onSightings != nil {
			w.onSightings(b)
		}
		w.mu.Unlock()
		if err := n.srv.ApplySightings(b); err != nil {
			return &agentpb.CommandResult{Error: err.Error()}, nil
		}
		return &agentpb.CommandResult{Ok: true}, nil
	}
	b := m.GetWafBans()
	if b == nil {
		return &agentpb.CommandResult{Ok: true}, nil
	}
	if n.hang != nil {
		<-n.hang
	}
	w.mu.Lock()
	n.pushes = append(n.pushes, b)
	w.mu.Unlock()
	if n.okOnly {
		b = &agentpb.SetWAFBans{Epoch: b.Epoch, Base: b.Base, Seq: b.Seq, Full: b.Full, Bans: b.Bans, Confirmed: b.Confirmed}
	}
	held, err := n.srv.ApplyBans(b)
	if n.twice && err == nil {
		held, err = n.srv.ApplyBans(b)
	}
	if n.okOnly {
		held = nil
	} else {
		held.Refused += n.refuse
	}
	if n.loseAnswer {
		n.loseAnswer = false
		return nil, errors.New("stream ended")
	}
	res := &agentpb.CommandResult{Ok: err == nil}
	if held != nil {
		res.Result = &agentpb.CommandResult_WafBans{WafBans: held}
	}
	if err != nil {
		res.Error = err.Error()
	}
	return res, nil
}

type appTransport struct{}

func (appTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch {
	case r.URL.Path == "/ok":
		w.WriteHeader(200)
	case strings.HasPrefix(r.URL.Path, "/v1/"):
		w.WriteHeader(401)
	default:
		w.WriteHeader(404)
	}
	res := w.Result()
	res.Request = r
	return res, nil
}

const badClient = "203.0.113.66"

// newWorld has two organizations; org a has the projects app (production and a preview) and
// shop, org b has app. All of them enforce.
func newWorld(t *testing.T, nodes ...string) *world {
	w := &world{t: t, ctx: context.Background(), db: memstore.New(), nowAt: time.Now().UTC().Truncate(time.Second), nodes: map[string]*testNode{}}
	w.check(w.db.System().CreateOrg(w.ctx, &core.Org{ID: "org_a", Slug: "a"}, "usr_a", nil))
	w.check(w.db.System().CreateOrg(w.ctx, &core.Org{ID: "org_b", Slug: "b"}, "usr_b", nil))
	w.project("org_a", "app")
	w.project("org_a", "shop")
	w.project("org_b", "other")
	w.m = New(Config{Store: w.db, Edge: emptyEdge{}, Agents: w})
	w.m.det.now = w.now
	for _, id := range nodes {
		w.check(w.db.System().UpsertNode(w.ctx, &core.Node{ID: id, Ingress: true}))
		w.nodes[id] = &testNode{id: id, up: true, file: t.TempDir() + "/edge.json"}
		w.start(id)
	}
	return w
}

func (w *world) check(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) project(org, name string) {
	os := w.db.Org(org)
	env, err := os.CreateProject(w.ctx, &core.Project{ID: "prj_" + name, Slug: name})
	w.check(err)
	w.check(os.CreateService(w.ctx, &core.Service{ID: "svc_" + name, ProjectID: "prj_" + name, Slug: "web"}))
	w.check(os.CreateDomain(w.ctx, &core.Domain{ID: "dom_" + name, OrgID: org, ServiceID: "svc_" + name, EnvironmentID: env.ID, Hostname: name + ".example"}))
	w.policy(org, name, func(p *core.WAFDetectionPolicy) { p.Mode = core.WAFDetectEnforce })
}

func (w *world) policy(org, name string, f func(*core.WAFDetectionPolicy)) {
	_, err := w.db.Org(org).UpdateWAFSettings(w.ctx, "prj_"+name, func(s *core.WAFSettings) error {
		p := s.Production.Detection.Normalized()
		f(&p)
		s.Production.Detection = &p
		return nil
	})
	w.check(err)
}

// start (re)starts a node's agent and connects it.
func (w *world) start(id string) {
	n := w.nodes[id]
	n.srv = edge.New(edge.Config{StateFile: n.file, Now: w.now, Transport: appTransport{}})
	w.routes()
	w.connect(id)
}

func (w *world) connect(id string) {
	w.nodes[id].up = true
	w.m.det.hello(id)
	w.tick()
}

func (w *world) routes() {
	w.v++
	ae := &agentpb.ApplyEdge{Version: fmt.Sprint(w.v)}
	for _, x := range [][2]string{{"org_a", "app"}, {"org_a", "shop"}, {"org_b", "other"}} {
		os := w.db.Org(x[0])
		s, err := os.WAFSettings(w.ctx, "prj_"+x[1])
		w.check(err)
		ds, err := os.ProjectDomains(w.ctx, "prj_"+x[1])
		w.check(err)
		p := core.EdgeWAFDetection(*s, core.EnvProduction, "prj_"+x[1])
		if p.Mode != core.WAFDetectOff {
			p.EventKeys, err = eventKeys{m: w.m, projects: map[[2]string]map[string][]core.WAFEventKey{}}.of(w.ctx, os, &core.Environment{ID: ds[0].EnvironmentID, ProjectID: "prj_" + x[1]})
			w.check(err)
		}
		b, _ := json.Marshal(p)
		ae.Hosts = append(ae.Hosts, &agentpb.EdgeHost{Host: x[1] + ".example", OrgId: x[0], EnvId: ds[0].EnvironmentID, ServiceId: "svc_" + x[1],
			WafDetectionJson: b, Backends: []*agentpb.EdgeBackend{{Url: "http://192.0.2.10:80"}}})
	}
	for _, n := range w.nodes {
		if n.srv != nil {
			w.check(n.srv.Apply(ae))
		}
	}
}

// tick is the manager's half minute: collect what the nodes report, then reload and push.
func (w *world) tick() {
	for _, n := range w.nodes {
		if n.up {
			w.report(n)
		}
	}
	w.m.reloadBans(w.ctx)
	w.m.pushBans(w.ctx)
}

func (w *world) report(n *testNode) {
	if r := n.srv.DetectionReport(); r != nil {
		b, _ := json.Marshal(r)
		w.m.ingestDetections(w.ctx, batch{node: n.id, data: b})
	}
}

func (w *world) get(node, host, client, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "http://"+host+path, nil)
	r.RemoteAddr = "127.0.0.1:9"
	r.Header.Set("X-Forwarded-For", client)
	rec := httptest.NewRecorder()
	w.nodes[node].srv.ServeHTTP(rec, r)
	return rec
}

func (w *world) attack(node, host, client string) {
	for i := range 60 {
		p := "/.env"
		if i%2 == 1 {
			p = fmt.Sprintf("/v1/r%c%c", 'a'+i%26, 'a'+i/26)
		}
		w.get(node, host, client, p)
	}
}

func (w *world) banned(node, host, client string) bool {
	return w.get(node, host, client, "/ok").Code == 403
}

func (w *world) want(banned bool, node, host string) {
	w.t.Helper()
	if got := w.banned(node, host, badClient); got != banned {
		w.t.Fatalf("banned on %s at %s = %v, want %v", host, node, got, banned)
	}
}

func (w *world) list(org, name string) []core.WAFDetection {
	w.t.Helper()
	ds, err := w.db.Org(org).WAFDetections(w.ctx, core.WAFDetectionFilter{ProjectID: "prj_" + name, Limit: 200})
	w.check(err)
	return ds
}

func TestBanReachesEveryNodeAndNoOtherTenant(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.attack("n1", "app.example", badClient)
	w.want(true, "n1", "app.example") // at once, without the panel
	w.want(false, "n2", "app.example")
	w.tick()
	w.want(true, "n2", "app.example")
	w.want(false, "n2", "shop.example")
	w.want(false, "n2", "other.example")
	ds := w.list("org_a", "app")
	if len(ds) != 1 || ds[0].Level != core.WAFLevelBan || ds[0].Strike != 1 || ds[0].Nodes[0] != "n1" || len(ds[0].Signals) < 2 || ds[0].ExpiresAt.Sub(ds[0].UpdatedAt) != 15*time.Minute {
		t.Fatalf("stored = %+v", ds)
	}
	if len(w.list("org_b", "other")) != 0 {
		t.Fatal("the other organization sees the detection")
	}
	// The refusals of both nodes add up, once each.
	w.tick()
	w.tick()
	if d := w.list("org_a", "app")[0]; d.Blocked < 2 || d.Blocked > 60 {
		t.Fatalf("blocked = %d", d.Blocked)
	}
	before := w.list("org_a", "app")[0].Blocked
	w.banned("n2", "app.example", badClient)
	w.tick()
	w.tick()
	if got := w.list("org_a", "app")[0].Blocked; got != before+1 {
		t.Fatalf("blocked went from %d to %d, want one more", before, got)
	}
}

func TestBanScopesAcrossProjects(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.policy("org_a", "app", func(p *core.WAFDetectionPolicy) { p.BanScope = core.WAFBanOrganization })
	w.routes()
	w.attack("n1", "app.example", badClient)
	w.tick()
	w.want(true, "n2", "shop.example")
	w.want(false, "n2", "other.example")
}

func TestTwoNodesOneBan(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.attack("n1", "app.example", badClient)
	w.attack("n2", "app.example", badClient)
	w.tick()
	w.tick()
	bans := 0
	for _, d := range w.list("org_a", "app") {
		if d.BanActive(w.now()) {
			bans++
			if len(d.Nodes) != 2 {
				t.Errorf("nodes = %v, want both", d.Nodes)
			}
		}
	}
	if bans != 1 {
		t.Fatalf("%d bans for one client", bans)
	}
}

// An observed or limited client must be able to climb after the panel has answered its first
// reports.
func TestClimbingWithThePanelConnected(t *testing.T) {
	w := newWorld(t, "n1")
	levels := map[string]bool{}
	for i := range 60 {
		p := "/.env"
		if i%2 == 1 {
			p = fmt.Sprintf("/v1/r%c%c", 'a'+i%26, 'a'+i/26)
		}
		w.get("n1", "app.example", badClient, p)
		w.tick()
		for _, d := range w.list("org_a", "app") {
			levels[d.Level] = true
		}
	}
	if !levels["observe"] || !levels["limit"] || !levels["ban"] {
		t.Fatalf("levels = %v", levels)
	}
	if ds := w.list("org_a", "app"); len(ds) != 1 {
		t.Fatalf("one episode became %d records", len(ds))
	}
}

func TestRepeatedBansGetLongerUpToTheMaximum(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.policy("org_a", "app", func(p *core.WAFDetectionPolicy) { p.MaxBanMinutes = 180 })
	w.routes()
	for i, want := range []time.Duration{15, 60, 180, 180, 180} {
		w.attack("n1", "app.example", badClient)
		w.tick()
		d := w.list("org_a", "app")[0]
		if got := d.ExpiresAt.Sub(d.UpdatedAt); got != want*time.Minute || d.Strike != i+1 {
			t.Fatalf("ban %d lasts %v with strike %d, want %v", i+1, got, d.Strike, want*time.Minute)
		}
		w.advance(want*time.Minute - time.Second)
		w.want(true, "n1", "app.example")
		w.want(true, "n2", "app.example")
		w.advance(2 * time.Second)
		w.tick()
		w.want(false, "n1", "app.example")
		w.want(false, "n2", "app.example")
	}
}

func TestRelease(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.attack("n1", "app.example", badClient)
	w.tick()
	id := w.list("org_a", "app")[0].ID
	if _, _, err := w.m.ReleaseBan(w.ctx, w.db.Org("org_b"), id, "usr_b"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another organization's release = %v", err)
	}
	w.want(true, "n2", "app.example")
	d, pending, err := w.m.ReleaseBan(w.ctx, w.db.Org("org_a"), id, "usr_a")
	if err != nil || len(pending) != 0 || d.ReleasedBy != "usr_a" {
		t.Fatalf("%+v %v %v", d, pending, err)
	}
	w.want(false, "n1", "app.example")
	w.want(false, "n2", "app.example")
	if _, _, err := w.m.ReleaseBan(w.ctx, w.db.Org("org_a"), id, "usr_a"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second release = %v", err)
	}
	// It stays lifted, and a released ban is no strike.
	w.tick()
	w.want(false, "n1", "app.example")
	w.advance(time.Minute)
	w.attack("n1", "app.example", badClient)
	w.tick()
	if d := w.list("org_a", "app")[0]; d.ID == id || d.Strike != 1 {
		t.Fatalf("after the release: %+v", d)
	}
}

// A node that is offline while a ban is lifted learns of it when it is back; a report that was
// waiting on it does not bring the ban back.
func TestReleaseWhileANodeIsOffline(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.attack("n1", "app.example", badClient)
	w.tick()
	w.nodes["n2"].up = false
	_, pending, err := w.m.ReleaseBan(w.ctx, w.db.Org("org_a"), w.list("org_a", "app")[0].ID, "usr_a")
	if err != nil || len(pending) != 1 || pending[0] != "n2" {
		t.Fatalf("pending = %v, %v", pending, err)
	}
	w.want(true, "n2", "app.example")
	w.connect("n2")
	w.want(false, "n2", "app.example")

	w.advance(time.Minute)
	w.nodes["n2"].up = false
	w.attack("n2", "app.example", badClient) // waits on n2
	w.attack("n1", "app.example", badClient)
	w.tick()
	w.advance(time.Minute)
	_, _, err = w.m.ReleaseBan(w.ctx, w.db.Org("org_a"), w.list("org_a", "app")[0].ID, "usr_a")
	w.check(err)
	w.connect("n2")
	w.tick()
	w.want(false, "n2", "app.example")
	w.want(false, "n1", "app.example")
}

func TestStreamFailures(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	n2 := w.nodes["n2"]
	n2.loseAnswer, n2.twice = true, true
	w.attack("n1", "app.example", badClient)
	w.tick()
	w.want(true, "n2", "app.example") // applied, though the panel does not know
	st, _ := w.m.DetectionNodes(w.ctx)
	if st[1].State != DetectionSyncing {
		t.Fatalf("states = %+v", st)
	}
	w.tick()
	if st, _ = w.m.DetectionNodes(w.ctx); st[1].State != DetectionOK {
		t.Fatalf("states = %+v", st)
	}
	n := len(n2.pushes)
	w.tick()
	if len(n2.pushes) != n {
		t.Error("an unchanged list was pushed again")
	}
	// The agent restarts without the panel noticing at first: its numbering is gone.
	n2.srv = edge.New(edge.Config{StateFile: n2.file, Now: w.now, Transport: appTransport{}})
	w.want(true, "n2", "app.example") // from its file
	w.attack("n1", "shop.example", badClient)
	w.tick()
	w.want(true, "n2", "shop.example")
	if !n2.pushes[len(n2.pushes)-1].Full {
		t.Error("a node out of step did not get the full set")
	}
}

func TestPanelRestartAndOutage(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.attack("n1", "app.example", badClient)
	w.tick()
	// A new panel process knows only the store.
	w.m = New(Config{Store: w.db, Edge: emptyEdge{}, Agents: w})
	w.m.det.now = w.now
	w.connect("n1")
	w.connect("n2")
	w.want(true, "n1", "app.example")
	w.want(true, "n2", "app.example")
	// The panel is away: both nodes end the ban on their own, on time.
	for _, n := range w.nodes {
		n.up = false
	}
	w.advance(15*time.Minute + time.Second)
	w.want(false, "n1", "app.example")
	w.want(false, "n2", "app.example")
	// A ban made meanwhile and over before the panel is back is history, not a new ban.
	w.attack("n1", "app.example", badClient)
	w.want(true, "n1", "app.example")
	w.advance(20 * time.Minute)
	w.connect("n1")
	w.connect("n2")
	w.want(false, "n1", "app.example")
	w.want(false, "n2", "app.example")
	if ds := w.list("org_a", "app"); len(ds) != 2 || ds[0].BanActive(w.now()) || ds[0].Level != core.WAFLevelBan {
		t.Fatalf("history = %+v", ds)
	}
}

func TestSettingsChangesEndBans(t *testing.T) {
	for name, change := range map[string]func(*core.WAFDetectionPolicy){
		"observe":   func(p *core.WAFDetectionPolicy) { p.Mode = core.WAFDetectObserve },
		"off":       func(p *core.WAFDetectionPolicy) { p.Mode = core.WAFDetectOff },
		"allow":     func(p *core.WAFDetectionPolicy) { p.AllowIPs = []string{"203.0.113.0/24"} },
		"new scope": func(p *core.WAFDetectionPolicy) { p.BanScope = core.WAFBanProject },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, "n1", "n2")
			w.attack("n1", "app.example", badClient)
			w.tick()
			w.policy("org_a", "app", change)
			w.tick()
			if d := w.list("org_a", "app")[0]; d.ReleasedAt == nil || d.ReleasedBy != "" {
				t.Fatalf("still in force: %+v", d)
			}
			// Even before the routes carry the new settings.
			w.want(false, "n2", "app.example")
		})
	}
}

func TestOldAgentIsNeverShownAsProtected(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.nodes["n2"].old = true
	w.attack("n1", "app.example", badClient)
	pushes := len(w.nodes["n2"].pushes)
	w.tick()
	if len(w.nodes["n2"].pushes) != pushes {
		t.Error("an old agent was sent a ban list")
	}
	st, err := w.m.DetectionNodes(w.ctx)
	if err != nil || st[0].State != DetectionOK || st[1].State != DetectionUnsupported {
		t.Fatalf("%+v %v", st, err)
	}
	w.nodes["n1"].up = false
	if st, _ = w.m.DetectionNodes(w.ctx); st[0].State != DetectionOffline {
		t.Fatalf("%+v", st)
	}
}

// What a node says is checked against the organization's own data.
func TestReportsAreNotTrusted(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	env := w.env("org_a", "app")
	until := w.now().Add(time.Hour)
	good := core.WAFDetection{ID: fmt.Sprintf("%020d-wfd_%020x", w.now().UnixNano(), 1), OrgID: "org_a", EnvironmentID: env, ServiceID: "svc_app", Host: "app.example", Client: badClient,
		Level: core.WAFLevelBan, ScopeID: env, StartedAt: w.now(), UpdatedAt: w.now(), ExpiresAt: &until, Signals: []core.WAFDetectionSignal{{Kind: core.WAFSignalProbe, Count: 5, Points: 40}}}
	send := func(node string, d core.WAFDetection) {
		b, _ := json.Marshal(core.WAFDetectionReport{SentAt: w.now(), Detections: []core.WAFDetection{d}})
		w.m.ingestDetections(w.ctx, batch{node: node, data: b})
	}
	w.check(w.db.System().UpsertNode(w.ctx, &core.Node{ID: "app1"}))
	for name, mod := range map[string]func(*core.WAFDetection){
		"another organization's environment": func(d *core.WAFDetection) { d.EnvironmentID = w.env("org_b", "other") },
		"another project's service":          func(d *core.WAFDetection) { d.ServiceID = "svc_shop" },
		"a host that is not the service's":   func(d *core.WAFDetection) { d.Host = "shop.example" },
		"a range":                            func(d *core.WAFDetection) { d.Client = "203.0.113.0/24" },
		"a private address":                  func(d *core.WAFDetection) { d.Client = "10.0.0.1" },
		"a Cloudflare address":               func(d *core.WAFDetection) { d.Client = "173.245.48.5" },
		"an unknown level":                   func(d *core.WAFDetection) { d.Level = "forever" },
		"an unknown signal":                  func(d *core.WAFDetection) { d.Signals = []core.WAFDetectionSignal{{Kind: "GET /?token=x"}} },
		"a made-up ID":                       func(d *core.WAFDetection) { d.ID = "x" },
	} {
		d := good
		mod(&d)
		send("n1", d)
		if n := len(w.list("org_a", "app")) + len(w.list("org_b", "other")) + len(w.list("org_a", "shop")); n != 0 {
			t.Errorf("%s was stored", name)
		}
	}
	send("app1", good)
	if len(w.list("org_a", "app")) != 0 {
		t.Error("a node that is no ingress was believed")
	}
	// Repeating a report changes nothing, whatever its numbers say; and the length is ours.
	send("n1", good)
	first := w.list("org_a", "app")
	again := good
	again.Score, again.UpdatedAt = 999, w.now().Add(time.Minute)
	w.advance(time.Minute)
	send("n1", again)
	if ds := w.list("org_a", "app"); len(ds) != 1 || ds[0].Score != first[0].Score || !ds[0].ExpiresAt.Equal(*first[0].ExpiresAt) || ds[0].ExpiresAt.Sub(ds[0].UpdatedAt) != 15*time.Minute {
		t.Fatalf("a repeated report changed the ban: %+v", ds)
	}
}

func TestNodeClockThatIsOff(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	env := w.env("org_a", "app")
	late := w.now().Add(-40 * time.Minute) // the node's clock is 40 minutes behind
	d := core.WAFDetection{ID: fmt.Sprintf("%020d-wfd_%020x", late.UnixNano(), 1), OrgID: "org_a", EnvironmentID: env, ServiceID: "svc_app", Host: "app.example", Client: badClient, Level: core.WAFLevelBan, ScopeID: env, StartedAt: late, UpdatedAt: late}
	b, _ := json.Marshal(core.WAFDetectionReport{SentAt: late, Detections: []core.WAFDetection{d}})
	w.m.ingestDetections(w.ctx, batch{node: "n1", data: b})
	w.m.pushBans(w.ctx)
	w.want(true, "n2", "app.example")
}

func (w *world) env(org, name string) string {
	ds, err := w.db.Org(org).ProjectDomains(w.ctx, "prj_"+name)
	w.check(err)
	return ds[0].EnvironmentID
}

// Observe mode stores what would have happened and bans nobody, on any node.
func TestShadow(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.policy("org_a", "app", func(p *core.WAFDetectionPolicy) { p.Mode = core.WAFDetectObserve })
	w.routes()
	w.attack("n1", "app.example", badClient)
	w.tick()
	w.want(false, "n1", "app.example")
	w.want(false, "n2", "app.example")
	ds := w.list("org_a", "app")
	if len(ds) != 1 || !ds[0].Shadow || ds[0].Level != core.WAFLevelBan || ds[0].BanActive(w.now()) {
		t.Fatalf("%+v", ds)
	}
}

// Every node scores what an application reports: one client is one entry, not one for each node.
func TestTwoNodesOneLevel(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	probe := func(node string, n int) {
		for range n {
			w.get(node, "app.example", badClient, "/.env")
		}
		w.tick()
	}
	probe("n1", 4)
	probe("n2", 4)
	probe("n2", 4) // climbs
	ds := w.list("org_a", "app")
	if len(ds) != 1 || len(ds[0].Nodes) != 2 || ds[0].Level != core.WAFLevelLimit {
		t.Fatalf("entries = %+v", ds)
	}
	w.nowAt = w.nowAt.Add(3 * time.Hour)
	probe("n1", 4)
	if ds := w.list("org_a", "app"); len(ds) != 2 {
		t.Fatalf("a later episode was folded into the old one: %d entries", len(ds))
	}
}

// A node may tell of a ban long after: one that is over stays over.
func TestOldReportsDoNotReviveABan(t *testing.T) {
	w := newWorld(t, "n1")
	env := w.env("org_a", "app")
	for i, age := range []time.Duration{20 * time.Minute, 25 * time.Hour, 30 * 24 * time.Hour} {
		start := w.now().Add(-age)
		until := start.Add(15 * time.Minute)
		d := core.WAFDetection{ID: fmt.Sprintf("%020d-wfd_%020x", start.UnixNano(), i), OrgID: "org_a", EnvironmentID: env, ServiceID: "svc_app", Host: "app.example", Client: fmt.Sprintf("203.0.113.%d", i+1),
			Level: core.WAFLevelBan, ScopeID: env, StartedAt: start, UpdatedAt: start, ExpiresAt: &until, WindowMinutes: 1440, Signals: []core.WAFDetectionSignal{{Kind: core.WAFSignalProbe, Count: 5, Points: 40}}}
		b, _ := json.Marshal(core.WAFDetectionReport{SentAt: w.now(), Detections: []core.WAFDetection{d}})
		w.m.ingestDetections(w.ctx, batch{node: "n1", data: b})
		got := w.list("org_a", "app")
		if len(got) != i+1 || got[0].BanActive(w.now()) || got[0].WindowMinutes != 1440 {
			t.Fatalf("%v: %+v", age, got)
		}
	}
}

// A node that takes a push and never answers holds up nobody else, and a lifted ban says so soon.
func TestSilentNodeDelaysNobody(t *testing.T) {
	w := newWorld(t, "n1", "n2")
	w.routes()
	w.attack("n1", "app.example", badClient)
	w.tick()
	w.want(true, "n2", "app.example")
	hang := make(chan struct{})
	w.nodes["n1"].hang = hang
	done := make(chan struct{})
	w.m.det.node("n1").redo[banKey{w.env("org_a", "app"), badClient}] = true
	go func() { w.m.pushSoon(w.ctx); w.m.pushSoon(w.ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the loop waits for the node")
	}
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(w.ctx, 200*time.Millisecond)
	defer cancel()
	at := time.Now()
	w.m.pushBans(ctx)
	if d := time.Since(at); d > 2*time.Second {
		t.Fatalf("waited %v for a busy node", d)
	}
	nodes, err := w.m.DetectionNodes(w.ctx)
	w.check(err)
	for _, n := range nodes {
		if want := map[string]string{"n1": DetectionSyncing, "n2": DetectionOK}[n.Node]; n.State != want {
			t.Errorf("%s is %s", n.Node, n.State)
		}
	}
	close(hang)
	w.m.pushBans(w.ctx) // waits for the sends above: they still write to the store
}

// With more bans than a node holds it always gets the same ones.
func TestNodeListIsStable(t *testing.T) {
	d := newDetections()
	now := time.Now()
	until := now.Add(time.Hour)
	for i := range core.WAFMaxNodeBans + 50 {
		k := banKey{"env", fmt.Sprintf("10.%d.%d.%d", i>>16, i>>8&255, i&255)}
		d.bans[k] = core.WAFDetection{ID: k.client, Level: core.WAFLevelBan, ExpiresAt: &until}
	}
	nb := d.node("n")
	first, omitted := d.nodeList(nb, now)
	for _, k := range first {
		nb.sent[k] = sentBan{k.client, until}
	}
	d.bans[banKey{"aaa", "new"}] = core.WAFDetection{ID: "new", Level: core.WAFLevelBan, ExpiresAt: &until}
	again, _ := d.nodeList(nb, now)
	for _, k := range again {
		if _, had := nb.sent[k]; !had {
			t.Fatalf("%v replaces one the node has", k)
		}
	}
	if len(first) != core.WAFMaxNodeBans || omitted != 50 {
		t.Fatal(len(first), omitted)
	}
}

// A gateway key puts a domain behind the edge, which alone verifies and removes the signature; a
// bucket's domain gets its project and allow list.
func TestGatewayKeyAndBucketReachTheEdge(t *testing.T) {
	w := newWorld(t, "n1")
	w.m.c.Box = plainBox{}
	os := w.db.Org("org_a")
	ds, err := os.ProjectDomains(w.ctx, "prj_app")
	w.check(err)
	w.policy("org_a", "app", func(p *core.WAFDetectionPolicy) { p.AllowIPs = []string{"198.51.100.0/24"} })
	bucket := ds[0]
	bucket.ID, bucket.Hostname, bucket.StorageBucket = "dom_bucket", "cdn.example", "media"
	in, err := w.m.EdgeInput(w.ctx, append(ds, bucket))
	w.check(err)
	if g := in.Guards["dom_bucket"]; len(in.Hosts) != 0 || g == nil || g.ProjectID != "prj_app" || len(g.AllowIPs) != 1 {
		t.Fatalf("%+v %+v", in.Hosts, in.Guards)
	}
	_, _, err = w.m.CreateGatewayKey(w.ctx, os, ds[0].EnvironmentID, "svc_app", "usr_a")
	w.check(err)
	in, err = w.m.EdgeInput(w.ctx, append(ds, bucket))
	w.check(err)
	if h, ok := in.Hosts[ds[0].ID]; !ok || h.Gateway == nil || len(h.Gateway.Keys) != 1 || len(in.Hosts) != 1 {
		t.Fatalf("%+v", in.Hosts)
	}
}
