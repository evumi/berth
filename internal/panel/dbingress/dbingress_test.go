package dbingress

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/dbexternal"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

const host = "acme-pg.db.example.com"

// fakeNodes simulates the agents: it keeps what each node was told and answers with a status in
// which every open listener serves (or the state a test sets).
type fakeNodes struct {
	mu      sync.Mutex
	now     func() time.Time
	nodes   map[string]*fakeAgent
	sends   int
	failFor map[string]bool
}

type fakeAgent struct {
	connected, capable bool
	connID             uint64
	applied            *agentpb.ApplyDBIngress
	status             *agentpb.DBIngressStatus
	at                 time.Time
	state              string // listener state to report ("" serving)
	servingFor         time.Duration
}

func (f *fakeNodes) agent(id string) *fakeAgent {
	if f.nodes[id] == nil {
		f.nodes[id] = &fakeAgent{connected: true, capable: true, connID: 1, servingFor: time.Minute}
	}
	return f.nodes[id]
}

func (f *fakeNodes) Observe(id string) Observation {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.agent(id)
	return Observation{Connected: a.connected, Capable: a.capable, ConnID: a.connID, Status: a.status, At: a.at}
}

func (f *fakeNodes) Record(id string, connID uint64, st *agentpb.DBIngressStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.agent(id); a.connID == connID {
		a.status, a.at = st, f.now()
	}
}

func (f *fakeNodes) Send(_ context.Context, id string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends++
	a := f.agent(id)
	if f.failFor[id] {
		return &agentpb.CommandResult{Error: "boom"}, nil
	}
	req := cmd.GetDbIngress()
	a.applied = req
	st := &agentpb.DBIngressStatus{Version: req.GetVersion()}
	for _, l := range req.GetListeners() {
		s := &agentpb.DBIngressListenerStatus{Id: l.GetId(), Port: l.GetPort(), State: "serving",
			CheckedUnix: f.now().Unix(), ServingSinceUnix: f.now().Add(-a.servingFor).Unix()}
		if l.GetClosed() {
			s.State, s.ServingSinceUnix = "closed", 0
		} else if a.state != "" {
			s.State, s.ServingSinceUnix = a.state, 0
		}
		st.Listeners = append(st.Listeners, s)
	}
	a.status, a.at = st, f.now()
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_DbIngress{DbIngress: st}}, nil
}

// restart: the agent restarted (same listeners, new connection, its own status lost).
func (f *fakeNodes) reconnect(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.agent(id)
	a.connID++
	a.status = nil
}

type fakeRedis struct{ route *agentpb.RedisRoute }

func (f fakeRedis) IngressRedisRoute(_ context.Context, _ *core.Service, _ string, _ []core.Instance, _ string) *agentpb.RedisRoute {
	return f.route
}

type rig struct {
	t     *testing.T
	st    *memstore.Store
	nodes *fakeNodes
	m     *Manager
	box   *secrets.Box
	now   time.Time
	svc   *core.Service
	env   string
}

func newRig(t *testing.T, kind string) *rig {
	t.Helper()
	ctx := context.Background()
	st := memstore.New()
	box, err := secrets.New(make([]byte, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, st: st, box: box, now: time.Unix(1_700_000_000, 0)}
	r.nodes = &fakeNodes{nodes: map[string]*fakeAgent{}, now: func() time.Time { return r.now }}
	for _, n := range []core.Node{
		{ID: "ing1", Status: core.NodeOnline, Ingress: true, DatabaseIngress: true, PublicIP: "203.0.113.1"},
		{ID: "ing2", Status: core.NodeOnline, Ingress: true, DatabaseIngress: true, PublicIP: "203.0.113.2"},
		{ID: "plain", Status: core.NodeOnline, Ingress: true, PublicIP: "203.0.113.3"}, // not authorized
		{ID: "dbnode", Status: core.NodeOnline, Worker: true, BackendIP: "10.0.0.9"},
	} {
		n := n
		if err := st.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
		if n.DatabaseIngress {
			if err := st.System().SetNodeDatabaseIngress(ctx, n.ID, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := st.System().CreateOrg(ctx, &core.Org{ID: "org1", Slug: "acme"}, "usr1", nil); err != nil {
		t.Fatal(err)
	}
	env, err := st.Org("org1").CreateProject(ctx, &core.Project{ID: "prj1"})
	if err != nil {
		t.Fatal(err)
	}
	r.env = env.ID
	port := 5432
	if kind == "redis" {
		port = 6379
	}
	r.svc = &core.Service{ID: "svc_db", ProjectID: "prj1", Slug: "db", Port: port, Stateful: true, DNSLabel: "pg",
		Source: core.Source{Type: core.SourceDatabase, DatabaseKind: kind, Image: kind + ":latest"}}
	if err := st.Org("org1").CreateService(ctx, r.svc); err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, err := dbexternal.IssueCert([]string{host}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a := &store.ExternalAccess{OrgID: "org1", ServiceID: r.svc.ID, Enabled: true, MultiIngress: true, TLS: true, TLSIssuer: "platform",
		Port: 25432, NodeID: "dbnode", TLSHosts: []string{host}, TLSCertPEM: string(certPEM), AllowCIDRs: []string{"203.0.113.0/24", "2001:db8::/32"}}
	if err := dbexternal.SealKey(box, "org1", a, keyPEM); err != nil {
		t.Fatal(err)
	}
	if err := st.Org("org1").SetExternalAccess(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := st.Org("org1").SetExternalIngressNodes(ctx, r.svc.ID, []string{"ing1", "ing2"}); err != nil {
		t.Fatal(err)
	}
	r.proxy("ins_p1", "10.0.0.9:32001")
	r.m = New(st, r.nodes, fakeRedis{route: &agentpb.RedisRoute{Members: []string{"10.0.0.9:32010", "10.0.0.8:32011"}, Primary: "10.0.0.9:32010",
		Probe: &agentpb.RedisProbe{User: "berth-probe", Password: "pw"}}}, box, Config{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return r.now },
		MinServing: 20 * time.Second, FreshFor: 90 * time.Second, DrainFor: 3 * time.Minute,
	})
	return r
}

func (r *rig) proxy(id, addr string) {
	r.t.Helper()
	err := r.st.Org("org1").CreateInstance(context.Background(), &core.Instance{ID: id, OrgID: "org1", ServiceID: r.svc.ID, EnvironmentID: r.env,
		NodeID: "dbnode", ContainerID: "c-" + id, State: core.InstanceHealthy, Member: databases.ProxyMember, Weight: 100, BackendAddr: addr})
	if err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) sync() {
	r.t.Helper()
	if err := r.m.Sync(context.Background()); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) access(f func(a *store.ExternalAccess)) {
	r.t.Helper()
	a, err := r.st.Org("org1").ExternalAccess(context.Background(), r.svc.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	f(a)
	if err := r.st.Org("org1").SetExternalAccess(context.Background(), a); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) listener(node string) *agentpb.DBIngressListener {
	a := r.nodes.agent(node)
	if a.applied == nil {
		return nil
	}
	for _, l := range a.applied.GetListeners() {
		if l.GetId() == r.svc.ID {
			return l
		}
	}
	return nil
}

func TestSyncPushesOnlyAuthorizedCapableNodes(t *testing.T) {
	r := newRig(t, "postgres")
	// A node the platform admin did not authorize is never given a listener, and neither is
	// one whose agent cannot serve it.
	if err := r.st.Org("org1").SetExternalIngressNodes(context.Background(), r.svc.ID, []string{"ing1", "ing2", "plain", "gone"}); err == nil {
		// "gone" does not exist in the memstore (no FK there): the manager reports it missing.
		t.Log("memstore accepts unknown node ids")
	}
	r.nodes.agent("ing2").capable = false
	r.sync()

	l := r.listener("ing1")
	if l == nil {
		t.Fatal("authorized node got no listener")
	}
	if l.GetKind() != "postgres" || l.GetPort() != 25432 || l.GetHost() != host || l.Closed || len(l.GetKeyPem()) == 0 || len(l.GetCertPem()) == 0 ||
		strings.Join(l.GetBackends(), ",") != "10.0.0.9:32001" || strings.Join(l.GetAllowCidrs(), ",") != "203.0.113.0/24,2001:db8::/32" {
		t.Fatalf("listener %+v", l)
	}
	if r.listener("plain") != nil || r.nodes.agent("plain").applied != nil {
		t.Fatal("an unauthorized node was configured")
	}
	if r.listener("ing2") != nil {
		t.Fatal("an agent that cannot serve ingress was sent a set")
	}
	states := map[string]NodeState{}
	for _, s := range r.m.States(r.svc.ID) {
		states[s.NodeID] = s
	}
	if states["ing2"].State != StateUnavailable || states["ing2"].Reason != ReasonAgentTooOld ||
		states["plain"].Reason != ReasonNotAuthorized {
		t.Fatalf("states %+v", states)
	}
}

func TestReadyNodesNeedAFreshConfirmedReport(t *testing.T) {
	r := newRig(t, "postgres")
	r.nodes.agent("ing1").state = "listening" // open, its end-to-end check not passing
	r.sync()
	if got := r.m.ReadyNodes(r.svc.ID); len(got) != 1 || got[0] != "ing2" {
		t.Fatalf("a listener that is not serving is published: %v", got)
	}
	// A check that only just started passing is not published yet.
	r.nodes.agent("ing1").state = ""
	r.nodes.agent("ing1").servingFor = 5 * time.Second
	r.nodes.agent("ing1").connID++ // a new connection: the set is sent again and re-reported
	r.sync()
	if got := r.m.ReadyNodes(r.svc.ID); len(got) != 1 || got[0] != "ing2" {
		t.Fatalf("a listener serving for 5 s is published: %v", got)
	}
	r.nodes.agent("ing1").servingFor = time.Minute
	r.nodes.agent("ing1").connID++
	r.sync()
	if got := r.m.ReadyNodes(r.svc.ID); strings.Join(got, ",") != "ing1,ing2" {
		t.Fatalf("both should be ready, in the owner's order: %v", got)
	}
	// A report that is not fresh does not count (the agent went quiet).
	r.now = r.now.Add(2 * time.Minute)
	if got := r.m.ReadyNodes(r.svc.ID); len(got) != 0 {
		t.Fatalf("stale reports published: %v", got)
	}
	// A restarted agent (its status gone) is pending until it is told again and reports.
	r.nodes.reconnect("ing1")
	if got := r.m.ReadyNodes(r.svc.ID); len(got) != 0 {
		t.Fatalf("a reconnected agent is ready before it reports: %v", got)
	}
	before := r.nodes.sends
	r.sync()
	if r.nodes.sends == before {
		t.Fatal("a reconnected agent was not sent its set again")
	}
	if got := r.m.ReadyNodes(r.svc.ID); !contains(got, "ing1") {
		t.Fatalf("after the re-push: %v", got)
	}
	// An unchanged, acknowledged set is not pushed again.
	r.now = r.now.Add(time.Second)
	before = r.nodes.sends
	r.sync()
	if r.nodes.sends != before {
		t.Fatal("an unchanged set was pushed again")
	}
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

// The listener follows the database: another proxy address, a changed allowlist or port, and no
// proxy at all (closed, not open to a dead end).
func TestListenerFollowsTheDatabase(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, "postgres")
	r.sync()
	v1 := r.nodes.agent("ing1").applied.GetVersion()
	r.proxy("ins_p2", "10.0.0.10:32002")
	r.sync()
	if got := strings.Join(r.listener("ing1").GetBackends(), ","); got != "10.0.0.10:32002,10.0.0.9:32001" {
		t.Fatalf("backends after a second proxy: %s", got)
	}
	if r.nodes.agent("ing1").applied.GetVersion() == v1 {
		t.Fatal("a changed set kept its version")
	}
	r.access(func(a *store.ExternalAccess) { a.AllowCIDRs = []string{"198.51.100.0/24"} })
	r.sync()
	if got := strings.Join(r.listener("ing2").GetAllowCidrs(), ","); got != "198.51.100.0/24" {
		t.Fatalf("allowlist change not pushed: %s", got)
	}
	r.access(func(a *store.ExternalAccess) { a.Port = 26432 })
	r.sync()
	if r.listener("ing1").GetPort() != 26432 {
		t.Fatal("port change not pushed")
	}
	// Both proxies gone (the database moves): closed, the port stays reserved and drops.
	for _, id := range []string{"ins_p1", "ins_p2"} {
		inst, err := r.st.Org("org1").Instance(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		inst.State = core.InstanceStopped
		if err := r.st.Org("org1").UpdateInstance(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}
	r.sync()
	if l := r.listener("ing1"); l == nil || !l.GetClosed() || len(l.GetBackends()) != 0 {
		t.Fatalf("no proxy: %+v", l)
	}
	if got := r.m.ReadyNodes(r.svc.ID); len(got) != 0 {
		t.Fatalf("a listener without a database is published: %v", got)
	}
}

func TestRedisListenerCarriesTheRoute(t *testing.T) {
	r := newRig(t, "redis")
	r.sync()
	l := r.listener("ing1")
	if l == nil || l.GetKind() != "redis" || len(l.GetBackends()) != 0 || len(l.GetRedis().GetMembers()) != 2 || l.GetRedis().GetProbe().GetPassword() != "pw" {
		t.Fatalf("redis listener %+v", l)
	}
	// No member this node can dial: the listener is closed, not open to a dead end.
	r.m.redis = fakeRedis{}
	r.sync()
	if l := r.listener("ing1"); l == nil || !l.GetClosed() || l.GetRedis() != nil {
		t.Fatalf("a Redis without members: %+v", l)
	}
	for _, s := range r.m.States(r.svc.ID) {
		if s.Reason != ReasonNoBackend || s.Ready {
			t.Fatalf("state %+v", s)
		}
	}
}

// Revocation fails closed at once; a deselection drains: DNS stops publishing the node first, the
// listener closes after DrainFor.
func TestRevocationClosesNowDeselectionDrains(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, "postgres")
	r.sync()
	if r.listener("ing1") == nil || r.listener("ing2") == nil {
		t.Fatal("setup")
	}
	// Deselect ing2: not published at once, still serving until the drain ends.
	if err := r.st.Org("org1").SetExternalIngressNodes(ctx, r.svc.ID, []string{"ing1"}); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if got := r.m.ReadyNodes(r.svc.ID); strings.Join(got, ",") != "ing1" {
		t.Fatalf("ready after deselecting ing2: %v", got)
	}
	if l := r.listener("ing2"); l == nil || l.GetClosed() {
		t.Fatalf("a deselected listener was closed at once: %+v", l)
	}
	r.now = r.now.Add(2 * time.Minute)
	r.sync()
	if r.listener("ing2") == nil {
		t.Fatal("drained too early")
	}
	r.now = r.now.Add(2 * time.Minute)
	r.sync()
	if r.listener("ing2") != nil {
		t.Fatal("the drain never ended")
	}

	// Turning the mode off (access still enabled) drains ing1 as well ...
	r.access(func(a *store.ExternalAccess) { a.MultiIngress = false })
	r.sync()
	if got := r.m.ReadyNodes(r.svc.ID); len(got) != 0 {
		t.Fatalf("published with the mode off: %v", got)
	}
	if r.listener("ing1") == nil {
		t.Fatal("mode off closed the listener before the drain")
	}
	// ... but revoking the access closes it now, with no drain.
	r.access(func(a *store.ExternalAccess) { a.Enabled = false })
	r.sync()
	if r.listener("ing1") != nil {
		t.Fatal("revoked access still served")
	}
}

// A draining listener keeps the allowlist it was built with, so tightening the allowlist (or
// moving the port) during the drain closes it at once instead of serving the old policy.
func TestDrainClosesWhenThePolicyChanges(t *testing.T) {
	for name, change := range map[string]func(a *store.ExternalAccess){
		"allowlist": func(a *store.ExternalAccess) { a.AllowCIDRs = []string{"198.51.100.7/32"} },
		"port":      func(a *store.ExternalAccess) { a.Port++ },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r := newRig(t, "postgres")
			r.sync()
			if err := r.st.Org("org1").SetExternalIngressNodes(ctx, r.svc.ID, []string{"ing1"}); err != nil {
				t.Fatal(err)
			}
			r.sync()
			if r.listener("ing2") == nil {
				t.Fatal("setup: the deselected listener did not drain")
			}
			r.access(change)
			r.sync()
			if l := r.listener("ing2"); l != nil {
				t.Fatalf("a draining listener kept serving the old policy: %+v", l.GetAllowCidrs())
			}
		})
	}
}

func TestNodeAuthorizationRevokedClosesNow(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, "postgres")
	r.sync()
	if err := r.st.System().SetNodeDatabaseIngress(ctx, "ing2", false); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if r.listener("ing2") != nil {
		t.Fatal("a node whose authorization was withdrawn keeps serving")
	}
	if r.listener("ing1") == nil {
		t.Fatal("the other node lost its listener")
	}
}

// A failed push is retried at the next sync, and a node whose report lists listeners nobody wants
// any more (the panel restarted) is told to close them.
func TestRetryAndOrphanCleanup(t *testing.T) {
	r := newRig(t, "postgres")
	r.nodes.failFor = map[string]bool{"ing1": true}
	if err := r.m.Sync(context.Background()); err == nil {
		t.Fatal("a failed push was not reported")
	}
	r.nodes.failFor = nil
	r.sync()
	if r.listener("ing1") == nil {
		t.Fatal("not retried")
	}
	// A new manager (panel restart) finds listeners reported by a node nobody asks for.
	r.access(func(a *store.ExternalAccess) { a.Enabled = false })
	m2 := New(r.st, r.nodes, fakeRedis{}, r.box, Config{Log: r.m.cfg.Log, Now: r.m.cfg.Now})
	if err := m2.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := r.nodes.agent("ing1").applied; len(a.GetListeners()) != 0 {
		t.Fatalf("an orphan listener was left: %+v", a)
	}
}

// The list can still hold the node the database runs on (it moved there after the list was
// saved): a listener there would fight the database's own published port.
func TestDatabaseNodeNeverServesAsIngress(t *testing.T) {
	r := newRig(t, "postgres")
	r.sync()
	if r.listener("ing1") == nil {
		t.Fatal("setup")
	}
	// The database moves onto ing1 (offline evacuation or redeploy): its listener is closed at
	// once, not drained, because the database now publishes the same port there.
	r.access(func(a *store.ExternalAccess) { a.NodeID = "ing1" })
	r.sync()
	if r.listener("ing1") != nil {
		t.Fatal("the database's own node kept an ingress listener")
	}
	if r.listener("ing2") == nil {
		t.Fatal("other ingress nodes must keep serving")
	}
	states := map[string]NodeState{}
	for _, s := range r.m.States(r.svc.ID) {
		states[s.NodeID] = s
	}
	if s := states["ing1"]; s.State != StateUnavailable || s.Reason != ReasonDatabaseNode || s.Ready {
		t.Fatalf("ing1 state %+v", s)
	}
	if got := strings.Join(r.m.ReadyNodes(r.svc.ID), ","); got != "ing2" {
		t.Fatalf("ready %q", got)
	}
	// It comes back when the database moves away again (the saved list was kept).
	r.access(func(a *store.ExternalAccess) { a.NodeID = "dbnode" })
	r.sync()
	if r.listener("ing1") == nil {
		t.Fatal("ing1 not served again")
	}
}

func TestDrainingListenerHoldsItsPort(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, "postgres")
	r.sync()
	if err := r.st.Org("org1").SetExternalIngressNodes(ctx, r.svc.ID, []string{"ing1"}); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if got := r.m.DrainingPorts("ing2", "other"); len(got) != 1 || got[0] != 25432 {
		t.Fatalf("draining ports on ing2: %v", got)
	}
	if got := r.m.DrainingPorts("ing2", r.svc.ID); len(got) != 0 {
		t.Fatalf("a service's own drain counted against it: %v", got)
	}
	if got := r.m.DrainingPorts("ing1", "other"); len(got) != 0 {
		t.Fatalf("a served listener counted as draining: %v", got)
	}
	r.now = r.now.Add(4 * time.Minute)
	r.sync()
	if got := r.m.DrainingPorts("ing2", "other"); len(got) != 0 {
		t.Fatalf("port still held after the drain: %v", got)
	}
}

// DNS follows readiness: a change in a service's ready nodes calls ReadyChanged after the sync
// that sees it, and an unchanged sync does not.
func TestReadyChangeNotifiesDNS(t *testing.T) {
	r := newRig(t, "postgres")
	calls := 0
	r.m.cfg.ReadyChanged = func() { calls++ }
	r.sync()
	if calls != 1 {
		t.Fatalf("first sync: %d calls", calls)
	}
	r.now = r.now.Add(time.Second)
	r.sync()
	if calls != 1 {
		t.Fatalf("an unchanged sync notified: %d calls", calls)
	}
	r.nodes.agent("ing1").state = "listening" // its end-to-end check fails
	r.nodes.agent("ing1").connID++
	r.sync()
	if calls != 2 || contains(r.m.ReadyNodes(r.svc.ID), "ing1") {
		t.Fatalf("a failed ingress did not notify: %d calls, ready %v", calls, r.m.ReadyNodes(r.svc.ID))
	}
}

// An ingress node asks its agent to dial the proxies in its own region first: a client that
// lands on the Tokyo ingress is served by a Tokyo proxy while one is up.
func TestListenerPrefersProxiesInTheIngressRegion(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, "postgres")
	for id, region := range map[string]string{"ing1": "tokyo", "ing2": "sg", "dbnode": "tokyo"} {
		if err := r.st.System().SetNodeRegion(ctx, id, region); err != nil {
			t.Fatal(err)
		}
	}
	// All proxies in one region: there is no preference to express.
	r.sync()
	if got := r.listener("ing1").GetNearBackends(); len(got) != 0 {
		t.Fatalf("every proxy is near, near = %v", got)
	}
	if err := r.st.System().UpsertNode(ctx, &core.Node{ID: "dbnode2", Status: core.NodeOnline, Worker: true, BackendIP: "10.0.1.9"}); err != nil {
		t.Fatal(err)
	}
	if err := r.st.System().SetNodeRegion(ctx, "dbnode2", "sg"); err != nil {
		t.Fatal(err)
	}
	if err := r.st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "ins_p2", OrgID: "org1", ServiceID: r.svc.ID, EnvironmentID: r.env,
		NodeID: "dbnode2", ContainerID: "c-p2", State: core.InstanceHealthy, Member: databases.ProxyMember, Weight: 100, BackendAddr: "10.0.1.9:32001"}); err != nil {
		t.Fatal(err)
	}
	r.sync()
	for node, want := range map[string]string{"ing1": "10.0.0.9:32001", "ing2": "10.0.1.9:32001"} {
		l := r.listener(node)
		if got := strings.Join(l.GetNearBackends(), ","); got != want {
			t.Errorf("%s near = %q, want %q", node, got, want)
		}
		if len(l.GetBackends()) != 2 {
			t.Errorf("%s backends = %v: the preference must not remove a backend", node, l.GetBackends())
		}
	}
	// An ingress node without a region prefers nothing.
	if err := r.st.System().SetNodeRegion(ctx, "ing2", ""); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if got := r.listener("ing2").GetNearBackends(); len(got) != 0 {
		t.Errorf("a node without a region has near = %v", got)
	}
}

// The region lookup keys backends by the canonical address: a proxy stored with another spelling
// of its IPv6 address is still found in its region.
func TestNearBackendsMatchNonCanonicalAddresses(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, "postgres")
	for id, region := range map[string]string{"ing1": "sg", "ing2": "tokyo", "dbnode": "tokyo"} {
		if err := r.st.System().SetNodeRegion(ctx, id, region); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.st.System().UpsertNode(ctx, &core.Node{ID: "dbnode2", Status: core.NodeOnline, Worker: true, BackendIP: "10.0.1.9"}); err != nil {
		t.Fatal(err)
	}
	if err := r.st.System().SetNodeRegion(ctx, "dbnode2", "sg"); err != nil {
		t.Fatal(err)
	}
	if err := r.st.Org("org1").CreateInstance(ctx, &core.Instance{ID: "ins_p2", OrgID: "org1", ServiceID: r.svc.ID, EnvironmentID: r.env,
		NodeID: "dbnode2", ContainerID: "c-p2", State: core.InstanceHealthy, Member: databases.ProxyMember, Weight: 100, BackendAddr: "[2001:DB8:0:0:0:0:0:1]:32001"}); err != nil {
		t.Fatal(err)
	}
	r.sync()
	if got := strings.Join(r.listener("ing1").GetNearBackends(), ","); got != "[2001:db8::1]:32001" {
		t.Fatalf("near backends of the sg ingress = %q", got)
	}
}
