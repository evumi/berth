package deploy

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// libsqlSim answers like sqld members: a replication index per member volume, a primary whose
// index grows with the writes it takes until it is fenced, replicas that follow it at once, and
// members that start without data (new, or reseeded) that copy it step by step. It records what a
// switchover must never do: promote a member that lacks the fenced primary's last frame.
type libsqlSim struct {
	mu   sync.Mutex
	head uint64         // the primary's replication index
	data map[int]uint64 // member -> index on its volume
	step uint64         // frames a copying replica receives per status call

	ctr     map[string]int // container -> member
	role    map[string]string
	host    map[string]string // container -> primary host it follows
	stopped map[string]bool
	copying map[string]bool

	fenceAt       uint64
	fenced        []string // containers fenced, in order
	behindAtFence []int    // members still copying the primary when it was fenced
	lost          []string // acknowledged writes a promoted member did not have
}

func newLibSQLSim(e *tenv, step uint64) *libsqlSim {
	s := &libsqlSim{head: 100, data: map[int]uint64{}, step: step, ctr: map[string]int{}, role: map[string]string{},
		host: map[string]string{}, stopped: map[string]bool{}, copying: map[string]bool{}}
	e.agents.setHook(s.hook)
	return s
}

func (s *libsqlSim) hook(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := m.GetRun(); r != nil {
		env := r.GetEnv()
		o, err := strconv.Atoi(env[databases.EnvMember])
		if env[databases.EnvRole] == "" || err != nil {
			return nil, nil, false
		}
		id := "ctr-" + r.GetInstanceId()
		s.ctr[id], s.role[id], s.host[id] = o, env[databases.EnvRole], env[databases.EnvPrimaryHost]
		if _, ok := s.data[o]; !ok || env[databases.EnvReseed] == "1" {
			s.data[o] = 0
			if env[databases.EnvRole] == "primary" {
				s.data[o] = s.head // a new database's first member
			} else {
				s.copying[id] = true
			}
		}
		if env[databases.EnvRole] == "primary" {
			if s.data[o] < s.fenceAt {
				s.lost = append(s.lost, fmt.Sprintf("member %d became the primary at index %d, the fenced primary had %d", o, s.data[o], s.fenceAt))
			}
			s.head = s.data[o]
		}
		return nil, nil, false
	}
	if st := m.GetStop(); st != nil {
		s.stopped[st.GetContainerId()] = true
		return nil, nil, false
	}
	q := m.GetDatabaseControl()
	if q == nil {
		return nil, nil, false
	}
	o, ok := s.ctr[q.GetContainerId()]
	if !ok {
		return nil, nil, false
	}
	res := okRes(m)
	r := &agentpb.DatabaseControlResult{Role: s.role[q.GetContainerId()], Ready: true}
	switch q.GetOp() {
	case "status":
		if r.Role == "primary" {
			s.head++ // a write acknowledged since the last poll
			s.data[o] = s.head
		} else if s.copying[q.GetContainerId()] {
			s.data[o] = min(s.head, s.data[o]+s.step)
			if s.data[o] == s.head {
				delete(s.copying, q.GetContainerId())
			}
		} else {
			s.data[o] = s.head
		}
		r.Position = strconv.FormatUint(s.data[o], 10)
	case "fence":
		s.fenceAt = s.head
		s.fenced = append(s.fenced, q.GetContainerId())
		for id := range s.copying {
			if !s.stopped[id] {
				s.behindAtFence = append(s.behindAtFence, s.ctr[id])
			}
		}
		r.Position = strconv.FormatUint(s.head, 10)
	case "unfence":
	default:
		return nil, nil, false
	}
	res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: r}
	return res, nil, true
}

// followers are the running containers that follow a primary host, by member.
func (s *libsqlSim) followers(running map[int]string) map[int]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[int]string{}
	for o, id := range running {
		if s.role[id] == "replica" && !s.stopped[id] {
			out[o] = s.host[id]
		}
	}
	return out
}

// d2Regions deploys a replicated D2 database in hk on nodes 1..hk, with the other nodes in
// us-west, and settles. The simulator answers from then on.
func d2Regions(t *testing.T, nodes, hk, replicas int) (*tenv, *libsqlSim) {
	t.Helper()
	e := newTestEnv(t, nodes)
	labels := map[string]string{}
	for i := 1; i <= nodes; i++ {
		labels[fmt.Sprintf("node%d", i)] = "us-west"
		if i <= hk {
			labels[fmt.Sprintf("node%d", i)] = "hk"
		}
	}
	labelNodes(t, e, labels)
	d2Cluster(t, e, "svc_x", replicas)
	setDeployRegions(t, e, "svc_x", 0, "hk")
	sim := newLibSQLSim(e, 10)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	e.agents.reset()
	return e, sim
}

// markIngress makes every node an ingress, so none is the last one (a take-offline refuses that).
func markIngress(t *testing.T, e *tenv) {
	t.Helper()
	ctx := context.Background()
	ns, err := e.st.System().ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range ns {
		n := ns[i]
		n.Ingress = true
		if err := e.st.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
}

// runningContainers maps each running member to its container.
func runningContainers(e *tenv) map[int]string {
	out := map[int]string{}
	for o, is := range e.live("svc_x") {
		if o != databases.ProxyMember {
			out[o] = is[0].ContainerID
		}
	}
	return out
}

// checkMoved asserts the end state of a libSQL move: n members, one primary, none on a node of
// the gone set, every running replica follows the recorded primary, nothing acknowledged was lost,
// and nothing is left running outside.
func checkMoved(t *testing.T, e *tenv, sim *libsqlSim, n int, gone ...string) {
	t.Helper()
	ms := e.members("svc_x")
	if len(ms) != n {
		t.Fatalf("members %+v, want %d", ms, n)
	}
	primaries := 0
	for _, m := range ms {
		if slices.Contains(gone, m.NodeID) {
			t.Fatalf("member %+v still on a node it had to leave", m)
		}
		switch m.Role {
		case core.DBPrimary:
			primaries++
		case core.DBReplica:
		default:
			t.Fatalf("member %+v: neither primary nor a replica that caught up", m)
		}
		if m.PromotionPending {
			t.Fatalf("member %+v has a pending promotion", m)
		}
	}
	if primaries != 1 {
		t.Fatalf("%d primaries: %+v", primaries, ms)
	}
	live := runningContainers(e)
	if len(live) != n {
		t.Fatalf("running members %v, want %d", live, n)
	}
	wantHost := databases.MemberAlias("x", e.primaryOf("svc_x"))
	for o, host := range sim.followers(live) {
		if host != wantHost {
			t.Fatalf("member %d follows %q, the primary is %q (a removed member's alias?)", o, host, wantHost)
		}
	}
	for o, is := range e.live("svc_x") {
		for _, i := range is {
			if slices.Contains(gone, i.NodeID) {
				t.Fatalf("member %d instance %+v still runs on a node it had to leave", o, i)
			}
		}
	}
	if len(sim.lost) != 0 {
		t.Fatalf("acknowledged writes lost: %v", sim.lost)
	}
}

// A region change moves a replicated D2 into the new regions: members are added there (each
// copies the primary from frame 0), the primary is switched to an in-region member that has the
// fenced primary's last frame, and the members outside are removed without being restarted.
func TestClusterRegionsEvacuateLibSQL(t *testing.T) {
	e, sim := d2Regions(t, 4, 2, 2)
	hkNodes := []string{"node1", "node2"}
	setDeployRegions(t, e, "svc_x", 0, "us-west")
	d := e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	checkMoved(t, e, sim, 2, hkNodes...)
	for _, m := range e.members("svc_x") {
		if m.NodeID != "node3" && m.NodeID != "node4" {
			t.Fatalf("member %+v outside us-west", m)
		}
	}
	for _, n := range hkNodes {
		if runs := sentTo(e, "run", n); len(runs) != 0 {
			t.Fatalf("started %d container(s) on %s, outside the regions\n%s", len(runs), n, e.events(d.ID))
		}
	}
	if len(sim.fenced) != 1 {
		t.Fatalf("fenced %v, want one switchover", sim.fenced)
	}
	// Both new members had the primary's data before it was fenced: the write refusal lasts
	// only the catch-up, not the copy.
	if len(sim.behindAtFence) != 0 {
		t.Fatalf("members %v were still copying when the primary was fenced", sim.behindAtFence)
	}
	if n := len(e.agents.cmds("removevolumes")); n != 0 {
		t.Fatalf("%d volume removal(s): the hk volumes must stay", n)
	}
	// The next deployment is an ordinary one.
	e.agents.reset()
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	checkMoved(t, e, sim, 2, hkNodes...)
}

// Taking the node of a replica offline: a member is added elsewhere and copies the primary, and
// the replica on the node is removed; the members that remain all follow the primary.
func TestOfflineEvacuatesLibSQLReplica(t *testing.T) {
	e, sim := d2Regions(t, 5, 5, 3)
	markIngress(t, e)
	var victim string
	for _, m := range e.members("svc_x") {
		if m.Role != core.DBPrimary {
			victim = m.NodeID
		}
	}
	if err := e.o.TakeNodeOffline(context.Background(), victim); err != nil {
		t.Fatal(err)
	}
	if r := waitOffline(t, e.o, victim); r.State != core.NodeOfflineDone {
		t.Fatalf("%+v", r)
	}
	checkMoved(t, e, sim, 3, victim)
	// Every deployment replaces the primary last (a switchover), so it is fenced once, with the
	// members of the new set already holding its data.
	if len(sim.fenced) != 1 || len(sim.behindAtFence) != 0 {
		t.Fatalf("fenced %v, members still copying at the fence %v", sim.fenced, sim.behindAtFence)
	}
	e.settle()
}

// Taking the primary's node offline: a member is added, the primary is switched over to an
// in-region member that has the fenced primary's last frame, the other replicas follow the new
// primary, and the old primary leaves without being restarted.
func TestOfflineEvacuatesLibSQLPrimary(t *testing.T) {
	e, sim := d2Regions(t, 5, 5, 3)
	markIngress(t, e)
	old := e.primaryOf("svc_x")
	victim := memberNodes(e, "svc_x")[old]
	if err := e.o.TakeNodeOffline(context.Background(), victim); err != nil {
		t.Fatal(err)
	}
	if r := waitOffline(t, e.o, victim); r.State != core.NodeOfflineDone {
		t.Fatalf("%+v", r)
	}
	checkMoved(t, e, sim, 3, victim)
	if got := e.primaryOf("svc_x"); got == old {
		t.Fatal("the primary stayed on the node")
	}
	if len(sim.fenced) != 1 || len(sim.behindAtFence) != 0 {
		t.Fatalf("fenced %v, members behind at the fence %v", sim.fenced, sim.behindAtFence)
	}
	if runs := sentTo(e, "run", victim); len(runs) != 0 {
		t.Fatalf("started %d container(s) on the node taken offline", len(runs))
	}
	e.settle()
}

// A member added by the move gets a replication certificate of its own alias, signed by the CA
// the primary trusts.
func TestClusterRegionsLibSQLNewMemberCertificateIsTrusted(t *testing.T) {
	e, _ := d2Regions(t, 4, 2, 2)
	setDeployRegions(t, e, "svc_x", 0, "us-west")
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	var ca *x509.CertPool
	certs := map[string]*x509.Certificate{}
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		var caPEM []byte
		for _, f := range r.GetFiles() {
			switch {
			case strings.HasSuffix(f.GetPath(), databases.LibSQLReplicationCA):
				caPEM = f.GetContent()
			case strings.HasSuffix(f.GetPath(), databases.LibSQLReplicationCert):
				b, _ := pem.Decode(f.GetContent())
				c, err := x509.ParseCertificate(b.Bytes)
				if err != nil {
					t.Fatal(err)
				}
				certs[r.GetEnv()[databases.EnvMemberHost]] = c
			}
		}
		if ca == nil {
			ca = x509.NewCertPool()
			if !ca.AppendCertsFromPEM(caPEM) {
				t.Fatal("no CA in the member's files")
			}
		}
	}
	if len(certs) < 2 {
		t.Fatalf("certificates %v", certs)
	}
	for alias, c := range certs {
		for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth} {
			if _, err := c.Verify(x509.VerifyOptions{Roots: ca, DNSName: "sqld", KeyUsages: []x509.ExtKeyUsage{usage}, CurrentTime: time.Now()}); err != nil {
				t.Fatalf("member %s: the primary would not trust its certificate: %v", alias, err)
			}
		}
		if c.Subject.CommonName != alias {
			t.Fatalf("certificate of %q names %q", alias, c.Subject.CommonName)
		}
	}
}

// A new member that never receives the primary's data fails the deployment before the primary is
// fenced: writes are never refused for a copy that cannot finish, the outside primary keeps
// serving, and nothing is removed.
func TestClusterRegionsLibSQLStalledCopyFailsBeforeFence(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e := newTestEnv(t, 3, func(c *Config) {
		c.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			mu.Lock()
			clock = clock.Add(d)
			mu.Unlock()
			return ctx.Err()
		}
	})
	labelNodes(t, e, map[string]string{"node1": "hk", "node2": "hk", "node3": "us-west"})
	d2Cluster(t, e, "svc_x", 2)
	setDeployRegions(t, e, "svc_x", 0, "hk")
	sim := newLibSQLSim(e, 10)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	before := memberNodes(e, "svc_x")
	e.agents.reset()
	sim.mu.Lock()
	sim.step = 0 // the link to the primary never carries a frame
	sim.mu.Unlock()
	setDeployRegions(t, e, "svc_x", 0, "us-west")
	d := e.wait(e.queue("svc_x", nil).ID, core.DeployFailed)
	if !strings.Contains(d.Error, "no replication progress") {
		t.Fatalf("error %q", d.Error)
	}
	if len(sim.fenced) != 0 {
		t.Fatal("the primary was fenced before the new member had its data")
	}
	for o, n := range before {
		if got := memberNodes(e, "svc_x")[o]; got != n {
			t.Fatalf("member %d moved from %s to %s", o, n, got)
		}
	}
	if len(e.live("svc_x")[0]) != 1 {
		t.Fatal("the outside primary does not serve")
	}
}

// A deployment that a failover queued (the recorded primary still runs as a replica) restarts
// the members where they are even when a region move would be refused (here: more than five
// members), so the promoted member becomes the primary and the database takes writes again.
func TestClusterRegionsLibSQLFailoverDeploymentRestartsInPlace(t *testing.T) {
	e := newTestEnv(t, 4, func(c *Config) { c.OfflineGrace = time.Hour })
	labelNodes(t, e, map[string]string{"node1": "hk", "node2": "hk", "node3": "hk", "node4": "hk"})
	d2Cluster(t, e, "svc_x", 3)
	setDeployRegions(t, e, "svc_x", 0, "hk")
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	members := map[int]core.Instance{}
	for o, is := range e.live("svc_x") {
		members[o] = is[0]
	}
	old := members[e.primaryOf("svc_x")].NodeID
	mustOffline(t, e, old, time.Now())
	e.agents.reset()
	e.agents.setHook(unreachedPrimaryHook(map[string]string{members[1].ContainerID: "7", members[2].ContainerID: "12"}, nil))
	if err := e.o.failoverNow(context.Background(), old); err != nil && !errors.Is(err, errFailoverPending) {
		t.Fatal(err)
	}
	if p := e.primaryOf("svc_x"); p != 2 {
		t.Fatalf("primary %d", p)
	}
	// The regions now exclude every member's node and would need six members to move.
	setDeployRegions(t, e, "svc_x", 0, "us-west")
	labelNodes(t, e, map[string]string{"node1": "us-west", "node2": "hk", "node3": "hk", "node4": "hk"})
	// Member 2 still runs as a replica of the lost primary.
	e.agents.setHook(nil)
	e.agents.reset()
	e.agents.mu.Lock()
	e.agents.primaries[members[2].ContainerID] = false
	e.agents.mu.Unlock()
	e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "status" && q.GetContainerId() == members[2].ContainerID {
			res := okRes(m)
			res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: true, Position: "12"}}
			return res, nil, true
		}
		return nil, nil, false
	})
	deps, _ := e.st.Org(e.org).Deployments(context.Background(), "svc_x", e.env, 5)
	e.o.Kick()
	e.wait(deps[0].ID, core.DeployLive)
	if ev := e.events(deps[0].ID); !strings.Contains(ev, "A failover moved the primary, so this deployment restarts the members where they are") {
		t.Fatalf("events:\n%s", ev)
	}
	if p := e.primaryOf("svc_x"); p != 2 {
		t.Fatalf("primary %d after the failover deployment", p)
	}
	started := map[int]string{}
	for _, s := range e.agents.cmds("run") {
		r := s.msg.GetRun()
		o, _ := strconv.Atoi(r.GetEnv()[databases.EnvMember])
		started[o] = r.GetEnv()[databases.EnvRole]
	}
	if started[2] != "primary" {
		t.Fatalf("restarted %v: the promoted member must run as the primary", started)
	}
}
