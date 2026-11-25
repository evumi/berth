package deploy

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// readEnv deploys a three-member PostgreSQL over two regions and answers its members' status
// with lag[instance container], so a test can make a replica lag.
type readEnv struct {
	*tenv
	mu  sync.Mutex
	lag map[string]int64 // member ordinal -> replay delay seconds; -1: does not answer
	// The proxies' proxy_config: by default the version of the pooling mode each container was
	// started with (transaction for those started before the hook).
	mode     map[string]string // container -> BERTH_PG_POOL_MODE it was started with
	old      map[string]bool   // container -> runs an older script
	cfgErr   error             // every proxy_config fails
	cfgNone  bool              // every proxy_config answers an empty first line
	compat   map[string]bool   // container -> runs the v0.2.1 script (compatible)
	oldAgent bool              // agents before the databases op and proxy_read's list
	offset   atomic.Int64      // added to the orchestrator's clock
}

func newReadEnv(t *testing.T) *readEnv {
	t.Helper()
	fw := newFakeForwarder("node1", "node2", "node3")
	fw.readCap = map[string]bool{"node1": true, "node2": true, "node3": true}
	r := &readEnv{lag: map[string]int64{}, mode: map[string]string{}, old: map[string]bool{}, compat: map[string]bool{}}
	e := newTestEnv(t, 3, func(c *Config) { c.ReadRouteInterval = -1 })
	e.stop()
	e.fw = fw
	e.start(func(c *Config) {
		c.ReadRouteInterval = -1
		c.Now = func() time.Time { return time.Now().Add(time.Duration(r.offset.Load())) }
	})
	r.tenv = e
	labelNodes(t, e, map[string]string{"node1": "nrt", "node2": "nrt", "node3": "sgp"})
	pgCluster(e, "svc_pg", 3)
	setDeployRegions(t, e, "svc_pg", 0, "nrt", "sgp")
	e.wait(e.queue("svc_pg", nil).ID, core.DeployLive)
	e.settle()
	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if run := m.GetRun(); run != nil {
			r.mu.Lock()
			r.mode["ctr-"+run.GetInstanceId()] = run.GetEnv()[databases.PostgresPoolModeEnv]
			r.mu.Unlock()
			return nil, nil, false
		}
		q := m.GetDatabaseControl()
		if q != nil && q.GetOp() == "proxy_config" {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.cfgErr != nil {
				return nil, r.cfgErr, true
			}
			v := databases.ProxyConfigVersion("postgres")
			switch {
			case r.cfgNone:
				v = ""
			case r.old[q.GetContainerId()]:
				v = olderPgBouncerConfig
			case r.compat[q.GetContainerId()]:
				v = v021PgBouncerConfig
			}
			if !r.cfgNone && !r.old[q.GetContainerId()] && r.mode[q.GetContainerId()] == "session" {
				v += " session"
			}
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
				DatabaseControl: &agentpb.DatabaseControlResult{Position: v}}}, nil, true
		}
		if q != nil && (q.GetOp() == "databases" || q.GetOp() == "proxy_read") {
			r.mu.Lock()
			old := r.oldAgent
			r.mu.Unlock()
			switch {
			case q.GetOp() == "databases" && old:
				return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "postgres does not support databases"}, nil, true
			case q.GetOp() == "databases":
				return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
					DatabaseControl: &agentpb.DatabaseControlResult{Position: "app\nshop"}}}, nil, true
			case old && q.GetPosition() != "":
				return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "invalid position"}, nil, true
			}
			return nil, nil, false
		}
		if q == nil || q.GetOp() != "status" {
			return nil, nil, false
		}
		e.agents.mu.Lock()
		primary := e.agents.primaries[q.GetContainerId()]
		e.agents.mu.Unlock()
		role := "replica"
		if primary {
			role = "primary"
		}
		ord := -1
		for o, in := range e.live("svc_pg") {
			for _, i := range in {
				if i.ContainerID == q.GetContainerId() {
					ord = o
				}
			}
		}
		r.mu.Lock()
		secs, known := r.lag[string(rune('0'+ord))]
		r.mu.Unlock()
		if !known {
			return nil, nil, false // the fake's own answer, which a switchover follows
		}
		if secs < 0 {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: false, Error: "client exited with status 2"}, nil, true
		}
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
			DatabaseControl: &agentpb.DatabaseControlResult{Role: role, Ready: true, LagSeconds: secs, Position: "0/1000000"}}}, nil, true
	})
	return r
}

// olderPgBouncerConfig is the first line of a proxy started by an older panel (v0.1.37).
const olderPgBouncerConfig = "# berth-config postgres e4179fc4c6f4 session"

// v021PgBouncerConfig is v0.2.1's script, which ran PgBouncer as PID 1.
const v021PgBouncerConfig = "# berth-postgres-proxy 3a68738aa46c"

// advance moves the orchestrator's clock.
func (r *readEnv) advance(d time.Duration) { r.offset.Add(int64(d)) }

// count is how many DatabaseControl op were sent since the last reset.
func (r *readEnv) count(op string) int {
	n := 0
	for _, s := range r.agents.cmds("dbcontrol") {
		if s.msg.GetDatabaseControl().GetOp() == op {
			n++
		}
	}
	return n
}

// proxyContainers lists the running proxies' containers.
func (r *readEnv) proxyContainers() []string {
	var out []string
	for _, i := range r.live("svc_pg")[databases.ProxyMember] {
		out = append(out, i.ContainerID)
	}
	return out
}

func (r *readEnv) set(f func(r *readEnv)) {
	r.mu.Lock()
	f(r)
	r.mu.Unlock()
}

func (r *readEnv) setLag(ordinal int, secs int64) {
	r.mu.Lock()
	r.lag[string(rune('0'+ordinal))] = secs
	r.mu.Unlock()
}

// reads lists the read entries sent: node -> members of the last proxy_read.
func (r *readEnv) reads() map[string][]string {
	out := map[string][]string{}
	for _, s := range r.agents.cmds("dbcontrol") {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == "proxy_read" {
			out[s.node] = q.GetMembers()
		}
	}
	return out
}

// Each proxy is pointed at its nearest replicas: on its own node, else in its region, else any;
// a replica past the lag threshold leaves the lists, with none left they name the primary, and
// a recovered replica comes back. An unchanged list is not sent twice.
func TestReadRoutePassPointsProxiesAtNearestReplicas(t *testing.T) {
	r := newReadEnv(t)
	ctx := context.Background()
	nodeOf := memberNodes(r.tenv, "svc_pg")
	primary := ""
	for _, m := range r.members("svc_pg") {
		if m.Role == core.DBPrimary {
			primary = databases.MemberAlias("pg", m.Ordinal)
		}
	}
	r.agents.reset()
	r.o.readRoutePass(ctx)
	got := r.reads()
	if len(got) != 3 {
		t.Fatalf("proxy_read went to %v, want one per member node", got)
	}
	for node, members := range got {
		var own string
		for o, n := range nodeOf {
			if n == node {
				own = databases.MemberAlias("pg", o)
			}
		}
		if own == primary {
			// the proxy on the primary's node has no replica of its own: its region, else any
			if len(members) == 0 || slices.Contains(members, primary) {
				t.Errorf("%s (the primary's node) reads from %v", node, members)
			}
			continue
		}
		if len(members) != 1 || members[0] != own {
			t.Errorf("%s reads from %v, want its own replica %s", node, members, own)
		}
	}
	// Nothing changed: nothing is sent again.
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if n := len(r.reads()); n != 0 {
		t.Fatalf("%d unchanged read lists were sent again", n)
	}
	// Every replica lags past the threshold: the lists are the primary alone, and the timeline
	// says so once.
	for o := range nodeOf {
		if databases.MemberAlias("pg", o) != primary {
			r.setLag(o, 31)
		}
	}
	r.agents.reset()
	r.o.readRoutePass(ctx)
	for node, members := range r.reads() {
		if len(members) != 1 || members[0] != primary {
			t.Errorf("%s with every replica lagging reads from %v, want the primary %s", node, members, primary)
		}
	}
	if len(r.reads()) != 3 {
		t.Fatalf("lists sent after the lag: %v", r.reads())
	}
	live, err := r.st.Org(r.org).LiveDeployment(ctx, "svc_pg", r.env)
	if err != nil {
		t.Fatal(err)
	}
	if ev := r.events(live.ID); !strings.Contains(ev, "falls back to the primary") {
		t.Errorf("no fallback event:\n%s", ev)
	}
	// A replica that does not answer stays out; one that catches up returns.
	for o := range nodeOf {
		if databases.MemberAlias("pg", o) != primary {
			r.setLag(o, 0)
		}
	}
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if back := r.reads(); !reflect.DeepEqual(back, got) {
		t.Fatalf("after the replicas recovered the lists are %v, want %v again", back, got)
	}
}

// A node whose agent has no proxy_read is left alone, and so is a database a deployment holds.
func TestReadRoutePassSkipsAgentsWithoutTheCapability(t *testing.T) {
	r := newReadEnv(t)
	ctx := context.Background()
	r.fw.mu.Lock()
	r.fw.readCap = map[string]bool{"node1": true}
	r.fw.mu.Unlock()
	r.agents.reset()
	r.o.readRoutePass(ctx)
	for node := range r.reads() {
		if node != "node1" {
			t.Errorf("proxy_read sent to %s whose agent does not have it", node)
		}
	}
	r.o.mu.Lock()
	r.o.held["svc_pg|"]++
	r.o.mu.Unlock()
	r.o.rr.mu.Lock()
	r.o.rr.sent = nil
	r.o.rr.mu.Unlock()
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if len(r.reads()) != 0 {
		t.Errorf("proxy_read sent while a deployment holds the service: %v", r.reads())
	}
}

// A proxy of an older script (kept across a panel upgrade) is asked for its configuration once,
// not every pass, and never gets proxy_read. Replaced by the next deployment, the new proxy is
// checked and pointed in the pass that follows it, and steady passes ask nothing more.
func TestReadRoutePassAsksAnOlderProxyOnceUntilReplaced(t *testing.T) {
	r := newReadEnv(t)
	ctx := context.Background()
	olds := r.proxyContainers()
	if len(olds) == 0 {
		t.Fatal("no proxies")
	}
	r.set(func(r *readEnv) {
		for _, c := range olds {
			r.old[c] = true
		}
	})
	r.o.rr.mu.Lock()
	r.o.rr.sent, r.o.rr.checked = nil, nil // a panel just upgraded: it knows nothing yet
	r.o.rr.mu.Unlock()
	r.agents.reset()
	for range 40 { // 10 minutes of passes, past databases.ReadRefresh
		r.o.readRoutePass(ctx)
		r.advance(15 * time.Second)
	}
	if n := r.count("proxy_config"); n != len(olds) {
		t.Errorf("proxy_config sent %d times to %d older proxies over 40 passes, want once each", n, len(olds))
	}
	if n := r.count("proxy_read"); n != 0 {
		t.Errorf("proxy_read sent %d times to proxies of an older script", n)
	}

	// The next deployment replaces them (proxyOutdated) and kicks the pass.
	r.agents.reset()
	r.wait(r.queue("svc_pg", nil).ID, core.DeployLive)
	r.settle()
	news := r.proxyContainers()
	for _, c := range news {
		if slices.Contains(olds, c) {
			t.Fatalf("proxy %s of the older script was kept", c)
		}
	}
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if got := r.reads(); len(got) != len(news) {
		t.Fatalf("after the replacement proxy_read went to %v, want each of the %d new proxies", got, len(news))
	}
	r.agents.reset()
	for range 10 {
		r.advance(15 * time.Second)
		r.o.readRoutePass(ctx)
	}
	if n, m := r.count("proxy_config"), r.count("proxy_read"); n != 0 || m != 0 {
		t.Errorf("steady passes sent proxy_config %d and proxy_read %d times, want none", n, m)
	}
}

// A configuration that cannot be read (agent error, or an empty first line while a restarting
// proxy rewrites it) is not taken for an older one: it is asked again after a growing delay,
// and once it answers with the current version the proxy gets its read entries.
func TestReadRoutePassRetriesAnUnreadProxyWithBackoff(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(r *readEnv)
	}{
		{"agent error", func(r *readEnv) { r.cfgErr = errors.New("database client unavailable") }},
		{"empty answer", func(r *readEnv) { r.cfgNone = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReadEnv(t)
			ctx := context.Background()
			n := len(r.proxyContainers())
			r.o.rr.mu.Lock()
			r.o.rr.sent, r.o.rr.checked = nil, nil
			r.o.rr.mu.Unlock()
			r.set(tc.fail)
			r.agents.reset()
			// 15 s, then 30 s, then 60 s between reads: at 0 s, 15 s and 45 s of 50 s of passes.
			for range 10 {
				r.o.readRoutePass(ctx)
				r.advance(5 * time.Second)
			}
			if got := r.count("proxy_config"); got != 3*n {
				t.Errorf("unread proxies were asked %d times in 50 s, want %d (3 each, not one per pass)", got, 3*n)
			}
			if got := r.count("proxy_read"); got != 0 {
				t.Errorf("proxy_read sent %d times to unverified proxies", got)
			}
			r.set(func(r *readEnv) { r.cfgErr, r.cfgNone = nil, false })
			r.advance(time.Minute)
			r.agents.reset()
			r.o.readRoutePass(ctx)
			if got := r.reads(); len(got) != n {
				t.Fatalf("after recovery proxy_read went to %v, want all %d proxies", got, n)
			}
			r.agents.reset()
			r.advance(15 * time.Second)
			r.o.readRoutePass(ctx)
			if got := r.count("proxy_config"); got != 0 {
				t.Errorf("verified proxies asked again: %d", got)
			}
		})
	}
}

// Session pooling: once the saved mode changes, a proxy verified for the old mode is checked
// again and gets no proxy_read until the deployment that applies the mode replaces it; the
// session proxies it starts are verified and pointed.
func TestReadRoutePassRechecksWhenThePoolingModeChanges(t *testing.T) {
	r := newReadEnv(t)
	ctx := context.Background()
	r.agents.reset()
	r.o.readRoutePass(ctx)
	n := len(r.proxyContainers())
	if got := r.reads(); len(got) != n {
		t.Fatalf("transaction proxies got proxy_read %v, want %d", got, n)
	}
	os := r.st.Org(r.org)
	svc, err := os.Service(ctx, "svc_pg")
	if err != nil {
		t.Fatal(err)
	}
	svc.Source.DatabasePoolMode = "session"
	if err := os.UpdateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	r.agents.reset()
	for range 25 {
		r.advance(15 * time.Second)
		r.o.readRoutePass(ctx)
	}
	if got := r.count("proxy_config"); got != n {
		t.Errorf("after the mode change proxy_config was sent %d times, want once to each of %d proxies", got, n)
	}
	if got := r.count("proxy_read"); got != 0 {
		t.Errorf("proxy_read sent %d times to proxies of the other pooling mode", got)
	}
	r.agents.reset()
	r.wait(r.queue("svc_pg", nil).ID, core.DeployLive)
	r.settle()
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if got := r.reads(); len(got) != n {
		t.Fatalf("session proxies got proxy_read %v, want %d", got, n)
	}
	r.mu.Lock()
	for _, c := range r.proxyContainers() {
		if r.mode[c] != "session" {
			t.Errorf("proxy %s started with pooling mode %q, want session", c, r.mode[c])
		}
	}
	r.mu.Unlock()
}

// The proxies get the databases the primary lists (one databases call per pass, on the
// primary), so they run no client themselves; an agent before the list gets the old call.
func TestReadRoutePassListsDatabasesOnThePrimary(t *testing.T) {
	r := newReadEnv(t)
	ctx := context.Background()
	n := len(r.proxyContainers())
	r.agents.reset()
	r.o.readRoutePass(ctx)
	var primaryCtr string
	for _, i := range r.live("svc_pg")[0] {
		primaryCtr = i.ContainerID
	}
	for _, m := range r.members("svc_pg") {
		if m.Role == core.DBPrimary {
			for _, i := range r.live("svc_pg")[m.Ordinal] {
				primaryCtr = i.ContainerID
			}
		}
	}
	lists, reads := 0, 0
	for _, s := range r.agents.cmds("dbcontrol") {
		q := s.msg.GetDatabaseControl()
		switch q.GetOp() {
		case "databases":
			lists++
			if q.GetContainerId() != primaryCtr {
				t.Errorf("databases asked of %s, want the primary %s", q.GetContainerId(), primaryCtr)
			}
		case "proxy_read":
			reads++
			if q.GetPosition() != "app\nshop" {
				t.Errorf("proxy_read carries %q, want the primary's databases", q.GetPosition())
			}
		}
	}
	if lists != 1 || reads != n {
		t.Fatalf("databases %d time(s), proxy_read %d, want 1 and %d", lists, reads, n)
	}

	// Older agents: the databases op is unknown and proxy_read rejects the list as a position.
	r.set(func(r *readEnv) { r.oldAgent = true })
	r.o.rr.mu.Lock()
	r.o.rr.sent = nil
	r.o.rr.mu.Unlock()
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if got := r.reads(); len(got) != n {
		t.Fatalf("with older agents proxy_read reached %v, want %d proxies", got, n)
	}
	for _, s := range r.agents.cmds("dbcontrol") {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == "proxy_read" && q.GetPosition() != "" {
			t.Errorf("an older agent was sent a database list")
		}
	}
}

// A proxy of v0.2.1's script (PgBouncer as PID 1) is current: the read pass points it, and a
// deployment keeps it instead of closing its clients' connections to replace it.
func TestV021ProxiesAreKeptAndPointed(t *testing.T) {
	r := newReadEnv(t)
	ctx := context.Background()
	before := r.proxyContainers()
	r.set(func(r *readEnv) {
		for _, c := range before {
			r.compat[c] = true
		}
	})
	r.o.rr.mu.Lock()
	r.o.rr.sent, r.o.rr.checked = nil, nil
	r.o.rr.mu.Unlock()
	r.agents.reset()
	r.o.readRoutePass(ctx)
	if got := r.reads(); len(got) != len(before) {
		t.Fatalf("v0.2.1 proxies got proxy_read %v, want all %d", got, len(before))
	}
	d := r.queue("svc_pg", nil)
	r.wait(d.ID, core.DeployLive)
	r.settle()
	after := r.proxyContainers()
	slices.Sort(before)
	slices.Sort(after)
	if !slices.Equal(before, after) {
		t.Fatalf("v0.2.1 proxies were replaced: %v -> %v\n%s", before, after, r.events(d.ID))
	}
}
