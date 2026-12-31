package deploy

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// proxysqlEnv is a MySQL scaled from one member to three, so its first proxy was created when
// member 0 was alone. It keeps what each ProxySQL has at runtime, as proxysqlScript and the
// agent's operations leave it.
type proxysqlEnv struct {
	*tenv
	mu      sync.Mutex
	boot    map[string][]string          // proxy container -> members of its creation
	servers map[string]map[string]string // proxy container -> member -> status
	old     bool                         // agents without proxy_members
	silent  bool                         // agents that do not tell which members are paused
	fail    func(q *agentpb.DatabaseControl) error
	clock   time.Duration
}

func newProxySQLEnv(t *testing.T, interval time.Duration) *proxysqlEnv {
	t.Helper()
	p := &proxysqlEnv{boot: map[string][]string{}, servers: map[string]map[string]string{}}
	e := newTestEnv(t, 3, func(c *Config) { c.ReadRouteInterval = -1 })
	e.stop()
	e.fw = newFakeForwarder("node1", "node2", "node3")
	e.start(func(c *Config) {
		c.ReadRouteInterval = interval
		c.Now = func() time.Time {
			p.mu.Lock()
			defer p.mu.Unlock()
			return time.Now().Add(p.clock)
		}
	})
	p.tenv = e
	e.agents.setHook(p.answer)
	mysqlCluster(e, "svc_x", 1)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	ctx := context.Background()
	s, err := e.st.Org(e.org).Service(ctx, "svc_x")
	if err != nil {
		t.Fatal(err)
	}
	s.Replicas = 3
	if err := e.st.Org(e.org).UpdateService(ctx, s); err != nil {
		t.Fatal(err)
	}
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	if e.primaryOf("svc_x") == 0 {
		t.Fatal("the rolling deployment kept the primary on member 0: the test needs one added later")
	}
	return p
}

func (p *proxysqlEnv) answer(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if run := m.GetRun(); run != nil && run.GetImage() == databases.ProxySQLImage {
		id := "ctr-" + run.GetInstanceId()
		for o := range strings.SplitSeq(run.GetEnv()[databases.MySQLMembersEnv], ",") {
			p.boot[id] = append(p.boot[id], "x--m"+o)
		}
		p.restartLocked(id)
		return nil, nil, false
	}
	q := m.GetDatabaseControl()
	if q == nil {
		return nil, nil, false
	}
	refuse := func(msg string) (*agentpb.CommandResult, error, bool) {
		return &agentpb.CommandResult{RequestId: m.RequestId, Error: msg}, nil, true
	}
	if p.fail != nil {
		if err := p.fail(q); err != nil {
			return refuse(err.Error())
		}
	}
	srv := p.servers[q.GetContainerId()]
	switch q.GetOp() {
	case "proxy_members":
		if p.old {
			return refuse("mysql does not support proxy_members")
		}
		if q.GetPosition() != "" {
			return refuse("invalid position") // as the agent does
		}
		var parked, paused []string
		for _, a := range q.GetMembers() {
			switch srv[a] {
			case "":
				parked = append(parked, a)
			case "OFFLINE_SOFT":
				if !p.silent {
					paused = append(paused, a)
				}
			}
		}
		return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{
			DatabaseControl: &agentpb.DatabaseControlResult{Ready: len(parked) == 0, Position: strings.Join(parked, ","), Paused: paused}}}, nil, true
	case "proxy_resume":
		srv[q.GetTarget()] = "ONLINE"
	case "proxy_pause":
		srv[q.GetTarget()] = "OFFLINE_SOFT"
	case "proxy_offline":
		delete(srv, q.GetTarget())
	}
	return nil, nil, false
}

// restartLocked is what "proxysql --initial" does: the members of the creation, nothing else.
func (p *proxysqlEnv) restartLocked(id string) {
	p.servers[id] = map[string]string{}
	for _, a := range p.boot[id] {
		p.servers[id][a] = "ONLINE"
	}
}

func (p *proxysqlEnv) set(f func()) { p.mu.Lock(); defer p.mu.Unlock(); f() }

// first is the proxy created when member 0 was alone.
func (p *proxysqlEnv) first() core.Instance {
	p.t.Helper()
	for _, i := range p.live("svc_x")[databases.ProxyMember] {
		var boot []string
		p.set(func() { boot = p.boot[i.ContainerID] })
		if slices.Equal(boot, []string{"x--m0"}) {
			return i
		}
	}
	p.t.Fatal("the first proxy was replaced when members were added")
	return core.Instance{}
}

// restart restarts proxy i's container; event: its agent is connected and tells the panel.
func (p *proxysqlEnv) restart(i core.Instance, event bool) {
	p.set(func() { p.restartLocked(i.ContainerID) })
	if event {
		p.o.OnEvent(i.NodeID, &agentpb.ContainerEvent{Action: "start", InstanceId: i.ID, ContainerId: i.ContainerID})
	}
}

func (p *proxysqlEnv) status(i core.Instance, member string) (s string) {
	p.set(func() { s = p.servers[i.ContainerID][member] })
	return s
}

func (p *proxysqlEnv) primary() string {
	return databases.MemberAlias("x", p.primaryOf("svc_x"))
}

// A ProxySQL restart goes back to the members of the container's creation. The members added
// since, the primary among them, must come back into rotation without a deployment.
func TestProxySQLRestartKeepsMembersAddedLater(t *testing.T) {
	p := newProxySQLEnv(t, 10*time.Millisecond)
	px := p.first()
	all := func() bool {
		return p.status(px, "x--m0") == "ONLINE" && p.status(px, "x--m1") == "ONLINE" && p.status(px, "x--m2") == "ONLINE"
	}
	if !all() {
		t.Fatal("the scale-up did not bring the new members into rotation")
	}
	p.restart(px, true)
	for deadline := time.Now().Add(5 * time.Second); !all(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after a restart the proxy has primary %s %q (\"\": OFFLINE_HARD)", p.primary(), p.status(px, p.primary()))
		}
	}
}

// quiet is an environment whose passes the test runs itself, settled once.
func quietProxySQLEnv(t *testing.T) (*proxysqlEnv, core.Instance) {
	p := newProxySQLEnv(t, -1)
	p.o.proxyMembersPass(context.Background())
	p.agents.reset()
	return p, p.first()
}

func (p *proxysqlEnv) pass() { p.o.proxyMembersPass(context.Background()) }

func (p *proxysqlEnv) advance(d time.Duration) { p.set(func() { p.clock += d }) }

// sent lists the targets of the operations op since the last reset.
func (p *proxysqlEnv) sent(op string) []string {
	var out []string
	for _, s := range p.agents.cmds("dbcontrol") {
		if q := s.msg.GetDatabaseControl(); q.GetOp() == op {
			out = append(out, q.GetTarget())
		}
	}
	return out
}

func (p *proxysqlEnv) put(ordinal int, f func(*core.DBMember)) {
	p.t.Helper()
	for _, m := range p.members("svc_x") {
		if m.Ordinal == ordinal {
			f(&m)
			if err := p.st.Org(p.org).PutDBMember(context.Background(), &m); err != nil {
				p.t.Fatal(err)
			}
		}
	}
}

// replica is a recorded replica added after the first proxy was created.
func (p *proxysqlEnv) replica() int {
	return 3 - p.primaryOf("svc_x")
}

// Healthy proxies are asked rarely and changed never; a restart nobody announced is found by the
// slow check, and one behind a disconnect when the node is back.
func TestProxyMembersTriggers(t *testing.T) {
	p, px := quietProxySQLEnv(t)
	p.pass()
	if n := len(p.sent("proxy_members")); n != 0 {
		t.Fatalf("settled proxies were asked again at once (%d)", n)
	}
	p.advance(databases.ReadRefresh)
	p.pass()
	if n := len(p.sent("proxy_members")); n != 3 {
		t.Fatalf("%d checks, want one for each of the 3 proxies", n)
	}
	if got := p.sent("proxy_resume"); len(got) != 0 {
		t.Fatalf("healthy proxies were changed: %v", got)
	}

	p.restart(px, false)
	p.pass()
	if p.status(px, p.primary()) != "" {
		t.Fatal("the pass knew of a restart nobody announced")
	}
	p.advance(databases.ReadRefresh)
	p.pass()
	if p.status(px, p.primary()) != "ONLINE" {
		t.Fatal("the slow check did not bring the primary back")
	}

	p.restart(px, false)
	p.o.OnHello(context.Background(), core.Node{ID: px.NodeID}, &agentpb.Hello{})
	p.pass()
	if p.status(px, p.primary()) != "ONLINE" {
		t.Fatal("a reconnected node's proxy was not looked at")
	}
}

// Only parked members are resumed, the primary first; the read list is sent again.
func TestProxyMembersResumeOnlyWhatIsParked(t *testing.T) {
	p, px := quietProxySQLEnv(t)
	p.restart(px, true)
	p.o.rr.mu.Lock()
	p.o.rr.sent = map[string]readSent{px.ID: {}}
	p.o.rr.mu.Unlock()
	p.pass()
	if got, want := p.sent("proxy_resume"), []string{p.primary(), databases.MemberAlias("x", p.replica())}; !slices.Equal(got, want) {
		t.Fatalf("resumed %v, want %v", got, want)
	}
	p.o.rr.mu.Lock()
	_, kept := p.o.rr.sent[px.ID]
	p.o.rr.mu.Unlock()
	if kept {
		t.Fatal("the read list is not sent again")
	}
}

// What a switchover paused stays paused while it holds the service, and nothing is sent while its
// outcome is open. Once nothing holds the service, nobody else resumes what is still paused.
func TestProxyMembersLeaveSwitchoversAlone(t *testing.T) {
	p, px := quietProxySQLEnv(t)
	p.set(func() { p.servers[px.ContainerID][p.primary()] = "OFFLINE_SOFT" })
	p.advance(databases.ReadRefresh)
	_, held, _ := p.o.claimRecovery(context.Background(), px)
	p.pass()
	if s := p.status(px, p.primary()); s != "OFFLINE_SOFT" {
		t.Fatalf("a member paused by whoever holds the service became %q", s)
	}
	held()
	p.pass()
	if s := p.status(px, p.primary()); s != "ONLINE" {
		t.Fatalf("a member left paused is still %q", s)
	}
	// Whoever could not resume it says so, and the next pass looks at once.
	p.set(func() { p.servers[px.ContainerID][p.primary()] = "OFFLINE_SOFT" })
	p.o.mayBePaused(px.ID)
	p.pass()
	if s := p.status(px, p.primary()); s != "ONLINE" {
		t.Fatalf("a member that could not be resumed is still %q", s)
	}

	p.restart(px, true)
	p.agents.reset()
	p.put(p.replica(), func(m *core.DBMember) { m.PromotionPending = true })
	p.pass()
	if c := p.agents.cmds("dbcontrol"); len(c) != 0 {
		t.Fatalf("%d operations while a promotion is pending", len(c))
	}
	p.put(p.replica(), func(m *core.DBMember) { m.PromotionPending = false })

	_, release, _ := p.o.claimRecovery(context.Background(), px)
	p.pass()
	if c := p.agents.cmds("dbcontrol"); len(c) != 0 {
		t.Fatalf("%d operations while the service is held", len(c))
	}
	release()
	p.pass()
	if p.status(px, p.primary()) != "ONLINE" {
		t.Fatal("the primary was not resumed once the service was free")
	}
}

// A former primary still writable must not become a second writer, and one waiting to be copied
// again is not a member yet.
func TestProxyMembersCheckTheRole(t *testing.T) {
	p, px := quietProxySQLEnv(t)
	r := p.replica()
	alias, ctr := databases.MemberAlias("x", r), p.live("svc_x")[r][0].ContainerID
	writable := func(v bool) {
		p.agents.mu.Lock()
		p.agents.primaries[ctr] = v
		p.agents.mu.Unlock()
	}
	writable(true)
	p.restart(px, true)
	p.pass()
	if p.status(px, alias) != "" || p.status(px, p.primary()) != "ONLINE" {
		t.Fatalf("replica %q, primary %q", p.status(px, alias), p.status(px, p.primary()))
	}
	writable(false)
	p.put(r, func(m *core.DBMember) { m.Role = core.DBSyncing })
	p.advance(databases.ReadRefresh)
	p.pass()
	if p.status(px, alias) != "" {
		t.Fatal("a member being copied was put into rotation")
	}
	p.put(r, func(m *core.DBMember) { m.Role = core.DBReplica })
	p.pass() // the list changed
	if p.status(px, alias) != "ONLINE" {
		t.Fatal("the copied member did not enter the rotation")
	}
}

// Failures are retried after a growing delay, noted once, and the end is noted too.
func TestProxyMembersRetryIsBounded(t *testing.T) {
	p, px := quietProxySQLEnv(t)
	p.set(func() {
		p.fail = func(q *agentpb.DatabaseControl) error {
			if q.GetOp() == "proxy_members" && q.GetContainerId() == px.ContainerID {
				return context.DeadlineExceeded
			}
			return nil
		}
	})
	p.restart(px, true)
	for range 60 {
		p.pass()
		p.advance(time.Second)
	}
	if n := len(p.sent("proxy_members")); n != 5 { // at 0, 2, 6, 14 and 30 s
		t.Fatalf("%d attempts in a minute, want 5", n)
	}
	if d := proxyMembersDelay(1000); d != databases.ReadRefresh {
		t.Fatalf("the delay grows to %s", d)
	}
	p.set(func() { p.fail = nil })
	p.advance(databases.ReadRefresh)
	p.pass()
	if p.status(px, p.primary()) != "ONLINE" {
		t.Fatal("the primary did not come back after the failures")
	}
	evs := p.timeline()
	if strings.Count(evs, "Berth keeps trying") != 1 || strings.Count(evs, "in rotation again") != 1 {
		t.Fatalf("timeline:\n%s", evs)
	}
}

// An agent before proxy_members: each member is resumed once after a start, never otherwise,
// because resuming the primary there breaks its running transactions.
func TestProxyMembersOlderAgent(t *testing.T) {
	p, px := quietProxySQLEnv(t)
	p.set(func() { p.old = true })
	p.advance(databases.ReadRefresh)
	p.pass()
	p.o.OnHello(context.Background(), core.Node{ID: px.NodeID}, &agentpb.Hello{})
	p.pass()
	if got := p.sent("proxy_resume"); len(got) != 0 {
		t.Fatalf("resumed %v without a start", got)
	}
	failing := databases.MemberAlias("x", p.replica())
	p.set(func() {
		p.fail = func(q *agentpb.DatabaseControl) error {
			if q.GetOp() == "proxy_resume" && q.GetTarget() == failing {
				return context.DeadlineExceeded
			}
			return nil
		}
	})
	p.restart(px, true)
	p.pass()
	p.set(func() { p.fail = nil })
	for range 3 {
		p.advance(databases.ReadRefresh)
		p.pass()
	}
	got := p.sent("proxy_resume")
	n := map[string]int{}
	for _, a := range got {
		n[a]++
	}
	if n[p.primary()] != 1 || n["x--m0"] != 1 || n[failing] != 2 {
		t.Fatalf("resumed %v", got)
	}
	if p.status(px, p.primary()) != "ONLINE" || p.status(px, failing) != "ONLINE" {
		t.Fatal("a member stayed out of rotation")
	}
}

// A restart during the check must not be taken for checked.
func TestProxyMembersRestartDuringTheCheck(t *testing.T) {
	p, px := quietProxySQLEnv(t)
	once := false
	p.set(func() {
		p.fail = func(q *agentpb.DatabaseControl) error {
			if q.GetOp() == "proxy_members" && q.GetContainerId() == px.ContainerID && !once {
				once = true
				p.o.proxyMembersStarted(px) // the answer below is of before this start
			}
			return nil
		}
	})
	p.advance(databases.ReadRefresh)
	p.pass()
	p.restart(px, false)
	p.pass()
	if p.status(px, p.primary()) != "ONLINE" {
		t.Fatal("the start during the check was forgotten")
	}
}

// A check must not keep other services' deployments queued, nor hold the service for longer than
// a forced promotion waits, however many operations it takes.
func TestProxyMembersHoldLittle(t *testing.T) {
	p, px := quietProxySQLEnv(t)
	used := -1
	p.set(func() {
		p.fail = func(q *agentpb.DatabaseControl) error {
			if q.GetOp() == "proxy_members" {
				p.o.mu.Lock()
				used = max(used, len(p.o.active)-p.o.parked)
				p.o.mu.Unlock()
			}
			return nil
		}
	})
	p.restart(px, true)
	p.pass()
	p.o.mu.Lock()
	parked := p.o.parked
	p.o.mu.Unlock()
	if used != 0 || parked != 0 {
		t.Fatalf("a check used %d worker slots and left %d parked", used, parked)
	}
	if proxyMembersLimit+promotionStatusTimeout >= promotionSlotWait {
		t.Fatal("a stuck check outlasts a forced promotion's wait")
	}
}

func (p *proxysqlEnv) timeline() string {
	p.t.Helper()
	d, err := p.st.Org(p.org).LiveDeployment(context.Background(), "svc_x", p.env)
	if err != nil || d == nil {
		p.t.Fatalf("no live deployment: %v", err)
	}
	return p.events(d.ID)
}
