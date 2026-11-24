package deploy

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// forcedPos is what a replica whose link to the lost primary is broken reports.
type forcedPos struct {
	pos string
	lag int64
}

// forcedStatusHook makes the listed replicas report a broken link at their positions. A member
// the fake promoted (primaries) answers as the primary again.
func forcedStatusHook(e *tenv, pos map[string]forcedPos) func(string, *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
	return func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q == nil || q.GetOp() != "status" {
			return nil, nil, false
		}
		e.agents.mu.Lock()
		primary := e.agents.primaries[q.GetContainerId()]
		e.agents.mu.Unlock()
		p, ok := pos[q.GetContainerId()]
		if primary || !ok {
			return nil, nil, false
		}
		res := okRes(m)
		res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: false, Position: p.pos, Lag: p.lag}}
		return res, nil, true
	}
}

// forcedCluster deploys a three-member cluster of kind and takes the primary's node offline for
// ten minutes.
func forcedCluster(t *testing.T, kind string) (*tenv, string, map[int]core.Instance) {
	t.Helper()
	e := newTestEnv(t, 3, func(c *Config) { c.OfflineGrace = 2 * time.Minute })
	if kind == "mysql" {
		mysqlCluster(e, "svc_x", 3)
	} else {
		pgCluster(e, "svc_x", 3)
	}
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	members := map[int]core.Instance{}
	for o, is := range e.live("svc_x") {
		if o != databases.ProxyMember {
			members[o] = is[0]
		}
	}
	old := members[e.primaryOf("svc_x")].NodeID
	mustOffline(t, e, old, time.Now().Add(-10*time.Minute))
	e.agents.reset()
	return e, old, members
}

func (e *tenv) promoteReq(member int, confirm string, accept bool) PromotionRequest {
	return PromotionRequest{OrgID: e.org, ServiceID: "svc_x", EnvironmentID: e.env, Member: member, Confirm: confirm, AcceptDataLoss: accept}
}

func (e *tenv) memberRole(ordinal int) core.DBMember {
	for _, m := range e.members("svc_x") {
		if m.Ordinal == ordinal {
			return m
		}
	}
	e.t.Fatalf("no member %d", ordinal)
	return core.DBMember{}
}

func refusal(t *testing.T, err error, contains string) {
	t.Helper()
	var r *PromotionRefusal
	if !errors.As(err, &r) || !strings.Contains(r.Error(), contains) {
		t.Fatalf("err %v, want a refusal mentioning %q", err, contains)
	}
}

// opsSent lists the DatabaseControl ops sent as "op", "op>target" or "op@node", in order.
func opsSent(e *tenv, skip ...string) []string {
	var out []string
	for _, s := range e.agents.cmds("dbcontrol") {
		q := s.msg.GetDatabaseControl()
		if slices.Contains(skip, q.GetOp()) {
			continue
		}
		op := q.GetOp()
		if q.GetTarget() != "" {
			op += ">" + q.GetTarget()
		}
		out = append(out, op+"@"+s.node)
	}
	return out
}

func indexOf(ops []string, prefix string) int {
	return slices.IndexFunc(ops, func(s string) bool { return strings.HasPrefix(s, prefix) })
}

func TestForcedPromotionRefusedWhilePrimaryOnline(t *testing.T) {
	e, old, _ := forcedCluster(t, "postgres")
	e.agents.mu.Lock()
	e.agents.offline[old] = false
	e.agents.mu.Unlock()
	if err := e.st.System().SetNodeStatus(context.Background(), old, core.NodeOnline, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, PromotionPhrase("x", 1, 0, "bytes"), false))
	refusal(t, err, "is online")
	if p := e.primaryOf("svc_x"); p != 0 || len(dbOps(e, "promote")) != 0 {
		t.Fatalf("primary %d after a refusal", p)
	}
}

func TestForcedPromotionWaitsForTheGrace(t *testing.T) {
	e, old, _ := forcedCluster(t, "postgres")
	mustOffline(t, e, old, time.Now().Add(-20*time.Second))
	_, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, PromotionPhrase("x", 1, 0, "bytes"), false))
	refusal(t, err, "out of contact for")
	if len(dbOps(e, "promote")) != 0 {
		t.Fatal("promoted inside the grace period")
	}
}

func TestForcedPromotionRefusedWhileAReplicaStillStreams(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	// Member 1 lost the primary; member 2 still streams (the fake's default answer): only the
	// panel lost the node.
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}}))
	_, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, PromotionPhrase("x", 1, 0, "bytes"), false))
	refusal(t, err, "still streams from the primary")
	if len(dbOps(e, "promote")) != 0 || e.primaryOf("svc_x") != 0 {
		t.Fatal("promoted beside a live primary")
	}
}

// A replica that streams from another replica (PostgreSQL cascades) proves nothing about the
// primary; one that names the primary's alias, under the agent domain or not, does.
func TestForcedPromotionIgnoresACascadingReplica(t *testing.T) {
	for _, tc := range []struct {
		upstream string
		refused  bool
	}{{"x--m1", false}, {"x--m0", true}, {"x--m0.agent.berth.internal", true}} {
		e, _, members := forcedCluster(t, "postgres")
		base := forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}})
		e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
			if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "status" && q.GetContainerId() == members[2].ContainerID {
				res := okRes(m)
				res.Result = &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Role: "replica", Ready: true, Position: "0/100", Upstream: tc.upstream}}
				return res, nil, true
			}
			return base(node, m)
		})
		v, err := e.o.AssessForcedPromotion(context.Background(), e.org, "svc_x", e.env)
		if err != nil {
			t.Fatal(err)
		}
		blocked := strings.Contains(strings.Join(v.Blockers, "\n"), "still streams from the primary")
		if blocked != tc.refused {
			t.Errorf("upstream %q: blockers %q", tc.upstream, v.Blockers)
		}
	}
}

func TestForcedPromotionRefusedWhileAMemberClaimsPrimary(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}, members[2].ContainerID: {pos: "0/100"}}))
	// Member 2 answers as a primary although it is recorded as a replica (an unrecorded promotion).
	e.agents.mu.Lock()
	e.agents.primaries[members[2].ContainerID] = true
	e.agents.mu.Unlock()
	_, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, PromotionPhrase("x", 1, 0, "bytes"), false))
	refusal(t, err, "reports itself as a primary")
	if len(dbOps(e, "promote")) != 0 || e.primaryOf("svc_x") != 0 {
		t.Fatal("promoted beside a second primary")
	}
}

func TestForcedPromotionRefusedWhenAReplicaDoesNotAnswer(t *testing.T) {
	e, _, members := forcedCluster(t, "mysql")
	lost := forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "u:1-5"}})
	e.agents.setHook(func(n string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "status" && q.GetContainerId() == members[2].ContainerID {
			return nil, errors.New("container not answering"), true
		}
		return lost(n, m)
	})
	_, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, PromotionPhrase("x", 1, 0, "transactions"), false))
	refusal(t, err, "did not answer")
	if len(dbOps(e, "promote")) != 0 {
		t.Fatal("promoted beside a member nobody could ask")
	}
}

func TestForcedPromotionRefusedWhileADeploymentRuns(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}, members[2].ContainerID: {pos: "0/100"}}))
	release := e.o.stopRuns(context.Background(), members[1].ServiceID+"|", errors.New("test hold"))
	_, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, PromotionPhrase("x", 1, 0, "bytes"), false))
	release()
	refusal(t, err, "is running")
	if len(dbOps(e, "promote")) != 0 {
		t.Fatal("promoted while the slot was held")
	}
}

// Health checks of the lost primary's proxies hold the slot a few seconds at a time; the
// promotion waits for them instead of refusing.
func TestForcedPromotionWaitsForAContainerRecovery(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}, members[2].ContainerID: {pos: "0/100"}}))
	_, release, _ := e.o.claimRecovery(context.Background(), members[1])
	if release == nil {
		t.Fatal("could not claim the slot")
	}
	time.AfterFunc(50*time.Millisecond, release)
	if _, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, PromotionPhrase("x", 1, 0, "bytes"), false)); err != nil {
		t.Fatalf("promotion after the recovery: %v", err)
	}
	if len(dbOps(e, "promote")) != 1 {
		t.Fatalf("promote ops %v", dbOps(e, "promote"))
	}
}

func TestForcedPromotionNeedsTheConfirmationPhrase(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}, members[2].ContainerID: {pos: "0/100"}}))
	_, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, "yes", false))
	var ce *PromotionConfirmError
	if !errors.As(err, &ce) || ce.Want != "promote x member 1" {
		t.Fatalf("err %v", err)
	}
	if len(dbOps(e, "promote")) != 0 {
		t.Fatal("promoted without the phrase")
	}
	// The recorded primary and unknown members are never candidates.
	_, err = e.o.ForcePromote(context.Background(), e.promoteReq(0, "promote x member 0", false))
	refusal(t, err, "cannot be promoted")
	_, err = e.o.ForcePromote(context.Background(), e.promoteReq(9, "promote x member 9", false))
	refusal(t, err, "does not exist")
}

func TestForcedPromotionOfALaggingReplicaNeedsTheMeasuredLoss(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	// Member 2 holds 0x100 = 256 bytes (plus 44 received but not replayed) more than member 1.
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/1000"}, members[2].ContainerID: {pos: "0/1100", lag: 0x2c}}))
	a, err := e.o.AssessForcedPromotion(context.Background(), e.org, "svc_x", e.env)
	if err != nil || !a.Eligible {
		t.Fatalf("assessment %+v err %v", a, err)
	}
	by := map[int]PromotionMember{}
	for _, m := range a.Members {
		by[m.Ordinal] = m
	}
	if by[1].Behind != 0x12c || by[2].Behind != 0 || by[1].Confirm != "promote x member 1 and lose 300 bytes" || by[2].Confirm != "promote x member 2" {
		t.Fatalf("members %+v", by)
	}
	// Not accepted: refused, and the message names the loss.
	_, err = e.o.ForcePromote(context.Background(), e.promoteReq(1, by[1].Confirm, false))
	refusal(t, err, "lacks 300 bytes")
	// Accepted but with the wrong phrase: the right one is named.
	_, err = e.o.ForcePromote(context.Background(), e.promoteReq(1, "promote x member 1", true))
	var ce *PromotionConfirmError
	if !errors.As(err, &ce) || ce.Want != by[1].Confirm {
		t.Fatalf("err %v", err)
	}
	if len(dbOps(e, "promote")) != 0 || e.primaryOf("svc_x") != 0 {
		t.Fatal("promoted without the loss accepted")
	}
	// Accepted with the phrase: member 2 is ahead of the new primary, so it is copied again
	// instead of followed.
	out, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, by[1].Confirm, true))
	if err != nil {
		t.Fatal(err)
	}
	if out.Loss != 300 || out.Unit != "bytes" || !slices.Equal(out.Reseed, []int{0, 2}) {
		t.Fatalf("outcome %+v", out)
	}
	if e.primaryOf("svc_x") != 1 || e.memberRole(0).Role != core.DBSyncing || e.memberRole(2).Role != core.DBSyncing || e.memberRole(1).PromotionPending {
		t.Fatalf("members %+v", e.members("svc_x"))
	}
	if n := len(dbOps(e, "follow")); n != 0 {
		t.Fatalf("followed %d times: member 2 is ahead and 0 is lost", n)
	}
	// Member 2 is on a connected node, so its copy is queued at once (seen on real hosts: it was
	// only marked and replicated from nobody until someone deployed).
	ds, err := e.st.Org(e.org).Deployments(context.Background(), "svc_x", e.env, 1)
	if err != nil || len(ds) != 1 || !strings.Contains(e.events(ds[0].ID), "member(s) [2] with a copy of the new primary, member 1") {
		t.Fatalf("no copy queued for member 2: %+v %v", ds, err)
	}
}

func TestForcedPromotionPostgres(t *testing.T) {
	e, old, members := forcedCluster(t, "postgres")
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/1000"}, members[2].ContainerID: {pos: "0/1000"}}))
	out, err := e.o.ForcePromote(context.Background(), e.promoteReq(2, "promote x member 2", false))
	if err != nil {
		t.Fatal(err)
	}
	if out.Member != 2 || out.From != 0 || out.Loss != 0 || !slices.Equal(out.Reseed, []int{0}) || len(out.Warnings) != 0 {
		t.Fatalf("outcome %+v", out)
	}
	if e.primaryOf("svc_x") != 2 {
		t.Fatalf("primary %d", e.primaryOf("svc_x"))
	}
	for _, m := range e.members("svc_x") {
		if m.PromotionPending {
			t.Fatalf("member %d is still pending", m.Ordinal)
		}
	}
	if r := e.memberRole(0).Role; r != core.DBSyncing {
		t.Fatalf("the old primary is %s, want it copied again", r)
	}
	ops := opsSent(e, "status", "proxy_config", "proxy_runtime")
	// The proxy on the lost node is not asked; the other two hold, then point at member 2.
	for _, o := range ops {
		if strings.HasSuffix(o, "@"+old) {
			t.Fatalf("an agent on the lost node was sent %s", o)
		}
	}
	promote, mark := indexOf(ops, "promote@"+members[2].NodeID), indexOf(ops, "mark_promoted@"+members[2].NodeID)
	if promote < 0 || mark < promote {
		t.Fatalf("ops %v", ops)
	}
	var paused, repointed, resumed int
	for i, o := range ops {
		switch {
		case strings.HasPrefix(o, "proxy_pause"):
			paused++
			if i > promote {
				t.Errorf("a proxy paused after the promotion: %v", ops)
			}
		case strings.HasPrefix(o, "proxy_primary>x--m2"):
			repointed++
			if i < promote {
				t.Errorf("a proxy repointed before the promotion: %v", ops)
			}
		case strings.HasPrefix(o, "proxy_resume"):
			resumed++
		}
	}
	if paused != 2 || repointed != 2 || resumed != 2 {
		t.Fatalf("paused %d repointed %d resumed %d: %v", paused, repointed, resumed, ops)
	}
	// Member 1 follows member 2; nothing is sent to the old primary.
	follows := dbOps(e, "follow")
	if len(follows) != 1 || follows[0].GetContainerId() != members[1].ContainerID || follows[0].GetTarget() != "x--m2" {
		t.Fatalf("follows %+v", follows)
	}
}

func TestForcedPromotionMySQLMarksInPlaceInsteadOfRestarting(t *testing.T) {
	e, _, members := forcedCluster(t, "mysql")
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "u:1-10"}, members[2].ContainerID: {pos: "u:1-12"}}))
	// Member 1 lacks two transactions member 2 holds.
	a, err := e.o.AssessForcedPromotion(context.Background(), e.org, "svc_x", e.env)
	if err != nil || !a.Eligible || a.Unit != "transactions" {
		t.Fatalf("assessment %+v err %v", a, err)
	}
	e.agents.reset()
	out, err := e.o.ForcePromote(context.Background(), e.promoteReq(2, "promote x member 2", false))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Reseed, []int{0}) || len(out.Warnings) != 0 {
		t.Fatalf("outcome %+v", out)
	}
	ops := opsSent(e, "status", "proxy_config", "proxy_runtime")
	promote := indexOf(ops, "promote@"+members[2].NodeID)
	mark := indexOf(ops, "mark_promoted@"+members[2].NodeID)
	if promote < 0 || mark < promote {
		t.Fatalf("ops %v", ops)
	}
	for _, c := range e.agents.cmds("run") {
		if c.msg.GetRun().GetEnv()[databases.EnvMember] == "2" {
			t.Fatalf("member 2 was recreated: %+v", c.msg.GetRun().GetEnv())
		}
	}
	for _, q := range dbOps(e, "promote") {
		if q.GetPosition() != "" {
			t.Fatalf("a forced promotion has no fenced position to wait for: %q", q.GetPosition())
		}
	}
	// ProxySQL follows read_only: the paused member is put back online, nothing is repointed.
	if indexOf(ops, "proxy_primary") >= 0 || indexOf(ops, "proxy_pause>x--m2") < 0 || indexOf(ops, "proxy_resume>x--m2") < indexOf(ops, "promote") {
		t.Fatalf("ops %v", ops)
	}
	// Member 1 is behind member 2 but not ahead of it: it follows the new primary.
	follows := dbOps(e, "follow")
	if len(follows) != 1 || follows[0].GetContainerId() != members[1].ContainerID || follows[0].GetTarget() != "x--m2" {
		t.Fatalf("follows %+v", follows)
	}
}

func TestForcedPromotionMySQLMeasuresLossInTransactions(t *testing.T) {
	e, _, members := forcedCluster(t, "mysql")
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "aaaa:1-10,bbbb:1-3"}, members[2].ContainerID: {pos: "aaaa:1-12:15-16"}}))
	a, err := e.o.AssessForcedPromotion(context.Background(), e.org, "svc_x", e.env)
	if err != nil {
		t.Fatal(err)
	}
	by := map[int]PromotionMember{}
	for _, m := range a.Members {
		by[m.Ordinal] = m
	}
	// Neither holds everything: member 1 lacks aaaa:11-12 and aaaa:15-16 (4), member 2 lacks
	// bbbb:1-3 (3).
	if by[1].Behind != 4 || by[2].Behind != 3 {
		t.Fatalf("behind: member 1 %d member 2 %d", by[1].Behind, by[2].Behind)
	}
	if by[1].Confirm != "promote x member 1 and lose 4 transactions" {
		t.Fatalf("phrase %q", by[1].Confirm)
	}
	// Each is ahead of the other: promoting either copies the other again.
	out, err := e.o.ForcePromote(context.Background(), e.promoteReq(2, by[2].Confirm, true))
	if err != nil {
		t.Fatal(err)
	}
	if out.Loss != 3 || !slices.Equal(out.Reseed, []int{0, 1}) {
		t.Fatalf("outcome %+v", out)
	}
}

func TestForcedPromotionFailureLeavesTheOriginalState(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	lost := forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}, members[2].ContainerID: {pos: "0/100"}})
	e.agents.setHook(func(n string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "promote" {
			return nil, errors.New("pg_promote timed out"), true // and nothing was promoted
		}
		return lost(n, m)
	})
	_, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, "promote x member 1", false))
	if err == nil || !strings.Contains(err.Error(), "nothing changed") {
		t.Fatalf("err %v", err)
	}
	// The record is what it was: the old primary, nobody pending, nobody copied again.
	if e.primaryOf("svc_x") != 0 {
		t.Fatalf("primary %d", e.primaryOf("svc_x"))
	}
	for _, m := range e.members("svc_x") {
		if m.PromotionPending || m.Role == core.DBSyncing {
			t.Fatalf("member %+v after a failed promotion", m)
		}
	}
	// The proxies that were held are released, still pointing where they did.
	ops := opsSent(e, "status", "proxy_config", "proxy_runtime", "promote")
	if indexOf(ops, "proxy_primary") >= 0 || indexOf(ops, "mark_promoted") >= 0 || indexOf(ops, "follow") >= 0 {
		t.Fatalf("ops after a failed promotion: %v", ops)
	}
	held, resumed := 0, 0
	for _, o := range ops {
		if strings.HasPrefix(o, "proxy_pause") {
			held++
		}
		if strings.HasPrefix(o, "proxy_resume") {
			resumed++
		}
	}
	if held != 2 || resumed != 2 {
		t.Fatalf("held %d resumed %d: %v", held, resumed, ops)
	}
}

func TestForcedPromotionWithALostReplyIsSettledFromTheMemberItself(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	lost := forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}, members[2].ContainerID: {pos: "0/100"}})
	e.agents.setHook(func(n string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if q := m.GetDatabaseControl(); q != nil && q.GetOp() == "promote" {
			e.agents.mu.Lock()
			e.agents.primaries[q.GetContainerId()] = true // it promoted; the reply was lost
			e.agents.mu.Unlock()
			return nil, errors.New("connection reset"), true
		}
		return lost(n, m)
	})
	if _, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, "promote x member 1", false)); err != nil {
		t.Fatal(err)
	}
	if e.primaryOf("svc_x") != 1 {
		t.Fatalf("primary %d", e.primaryOf("svc_x"))
	}
}

func TestForcedPromotionThatCannotBeReadStaysPendingAndRetries(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	lost := forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}, members[2].ContainerID: {pos: "0/100"}})
	var mu sync.Mutex
	promoted := false
	e.agents.setHook(func(n string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		if q == nil {
			return nil, nil, false
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case q.GetOp() == "promote":
			promoted = true
			e.agents.mu.Lock()
			e.agents.primaries[q.GetContainerId()] = true
			e.agents.mu.Unlock()
			return nil, errors.New("connection reset"), true
		case q.GetOp() == "status" && promoted && q.GetContainerId() == members[1].ContainerID:
			return nil, errors.New("container not answering"), true
		}
		return lost(n, m)
	})
	_, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, "promote x member 1", false))
	if err == nil || !strings.Contains(err.Error(), "unresolved") {
		t.Fatalf("err %v", err)
	}
	if e.primaryOf("svc_x") != 0 || !e.memberRole(1).PromotionPending {
		t.Fatalf("members %+v", e.members("svc_x"))
	}
	if n := len(dbOps(e, "proxy_resume")); n != 0 {
		t.Fatalf("%d proxies resumed on an unresolved promotion", n)
	}
	// The member answers again: the retry finds it a primary, does not promote it twice, and
	// records it. Only the pending member may be chosen meanwhile.
	e.agents.setHook(lost)
	e.agents.reset()
	if _, err := e.o.ForcePromote(context.Background(), e.promoteReq(2, "promote x member 2", false)); err == nil {
		t.Fatal("promoted another member beside an unresolved promotion")
	}
	if _, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, "promote x member 1", false)); err != nil {
		t.Fatal(err)
	}
	if e.primaryOf("svc_x") != 1 || e.memberRole(1).PromotionPending || len(dbOps(e, "promote")) != 0 {
		t.Fatalf("members %+v promotes %d", e.members("svc_x"), len(dbOps(e, "promote")))
	}
}

// The old primary's node returns: its container never heard of the promotion and still answers
// as a primary. It is fenced before anything else, its node's PgBouncer is repointed, and a
// deployment that copies the new primary to it is queued.
func TestReturningOldPrimaryIsFencedAndReplaced(t *testing.T) {
	for _, kind := range []string{"postgres", "mysql"} {
		t.Run(kind, func(t *testing.T) {
			e, old, members := forcedCluster(t, kind)
			unit := "bytes"
			p1, p2 := "0/100", "0/100"
			if kind == "mysql" {
				unit, p1, p2 = "transactions", "u:1-5", "u:1-5"
			}
			_ = unit
			e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: p1}, members[2].ContainerID: {pos: p2}}))
			if _, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, "promote x member 1", false)); err != nil {
				t.Fatal(err)
			}
			if e.primaryOf("svc_x") != 1 {
				t.Fatalf("primary %d", e.primaryOf("svc_x"))
			}
			// The node comes back; the old primary's container still runs writable (the fake
			// keeps it a primary).
			e.agents.setHook(nil)
			e.agents.reset()
			e.agents.mu.Lock()
			e.agents.offline[old] = false
			e.agents.mu.Unlock()
			if err := e.st.System().SetNodeStatus(context.Background(), old, core.NodeOnline, time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := e.o.fencePromotedPrimaries(context.Background(), old); err != nil {
				t.Fatal(err)
			}
			fences := dbOps(e, "fence")
			if len(fences) != 1 || fences[0].GetContainerId() != members[0].ContainerID {
				t.Fatalf("fences %+v", fences)
			}
			ops := opsSent(e, "status", "proxy_config", "proxy_runtime")
			if kind == "postgres" {
				if fence, repoint := indexOf(ops, "fence@"+old), indexOf(ops, "proxy_primary>x--m1@"+old); fence < 0 || repoint < fence {
					t.Fatalf("the proxy on the returned node is repointed after the fence: %v", ops)
				}
			}
			if r := e.memberRole(0).Role; r != core.DBSyncing {
				t.Fatalf("the former primary is %s, want it copied again", r)
			}
			if e.primaryOf("svc_x") != 1 {
				t.Fatalf("primary %d: the former primary was let back in", e.primaryOf("svc_x"))
			}
			ds, _ := e.st.Org(e.org).Deployments(context.Background(), "svc_x", e.env, 5)
			if len(ds) < 2 {
				t.Fatalf("no deployment queued to replace the former primary: %+v", ds)
			}
			// A second hello finds it fenced (a fenced MySQL answers as a replica; the fake's
			// primary map is cleared like Postgres's restart would) and does nothing more.
			e.agents.mu.Lock()
			delete(e.agents.primaries, members[0].ContainerID)
			e.agents.mu.Unlock()
			e.agents.reset()
			if err := e.o.fencePromotedPrimaries(context.Background(), old); err != nil {
				t.Fatal(err)
			}
			if len(dbOps(e, "fence")) != 0 {
				t.Fatal("fenced a replica")
			}
		})
	}
}

// Two members that claim to be primary: the recorded one wins, the other refuses writes and is
// copied again, and an event on the queued deployment says so.
func TestTwoPrimariesFenceTheUnrecordedOne(t *testing.T) {
	e := newTestEnv(t, 3)
	pgCluster(e, "svc_x", 3)
	e.wait(e.queue("svc_x", nil).ID, core.DeployLive)
	e.settle()
	members := map[int]core.Instance{}
	for o, is := range e.live("svc_x") {
		if o != databases.ProxyMember {
			members[o] = is[0]
		}
	}
	e.agents.mu.Lock()
	e.agents.primaries[members[1].ContainerID] = true // a manual promotion Berth never recorded
	e.agents.mu.Unlock()
	e.agents.reset()
	if err := e.o.fencePromotedPrimaries(context.Background(), members[1].NodeID); err != nil {
		t.Fatal(err)
	}
	fences := dbOps(e, "fence")
	if len(fences) != 1 || fences[0].GetContainerId() != members[1].ContainerID {
		t.Fatalf("fences %+v", fences)
	}
	if e.primaryOf("svc_x") != 0 || e.memberRole(1).Role != core.DBSyncing {
		t.Fatalf("members %+v", e.members("svc_x"))
	}
	ds, _ := e.st.Org(e.org).Deployments(context.Background(), "svc_x", e.env, 5)
	found := false
	for _, d := range ds {
		if d.Status != core.DeployQueued {
			continue
		}
		evs, _ := e.st.Org(e.org).DeployEvents(context.Background(), d.ID)
		for _, ev := range evs {
			found = found || strings.Contains(ev.Message, "fenced")
		}
	}
	if !found {
		t.Fatalf("no event raised: %+v", ds)
	}
}

// With the lost node still away, the next deployment replaces the live members and leaves the
// stranded old primary for when its node returns.
func TestDeploymentAfterAForcedPromotionSkipsTheStrandedMember(t *testing.T) {
	e, _, members := forcedCluster(t, "postgres")
	e.agents.setHook(forcedStatusHook(e, map[string]forcedPos{members[1].ContainerID: {pos: "0/100"}, members[2].ContainerID: {pos: "0/100"}}))
	if _, err := e.o.ForcePromote(context.Background(), e.promoteReq(1, "promote x member 1", false)); err != nil {
		t.Fatal(err)
	}
	e.agents.setHook(nil)
	e.agents.reset()
	d := e.queue("svc_x", nil)
	e.wait(d.ID, core.DeployLive)
	if r := e.memberRole(0).Role; r != core.DBSyncing {
		t.Fatalf("the stranded member is %s", r)
	}
	live := 0
	for _, m := range e.members("svc_x") {
		if m.Role == core.DBPrimary {
			live++
		}
	}
	if live != 1 {
		t.Fatalf("members %+v", e.members("svc_x"))
	}
}

func TestPromotionPhraseAndGTIDMath(t *testing.T) {
	if got := PromotionPhrase("db", 2, 0, "bytes"); got != "promote db member 2" {
		t.Fatal(got)
	}
	if got := PromotionPhrase("db", 2, 12, "transactions"); got != "promote db member 2 and lose 12 transactions" {
		t.Fatal(got)
	}
	tests := []struct {
		have, want string
		missing    uint64
		ok         bool
	}{
		{"u:1-5", "u:1-5", 0, true},
		{"u:1-5", "u:1-8", 3, true},
		{"u:1-5:7-9", "u:1-9", 1, true},
		{"", "u:1-3", 3, true},
		{"u:1-3,v:2", "u:1-3,v:1-4", 3, true},
		{"u:1-3\n", "u:3-5", 2, true},
		{"u:tag:1-3", "u:tag:1-5", 2, true},
		{"u:1-3", "u:tag:1-5", 5, true},
		{"u:5-1", "", 0, false},
		{"u", "", 0, false},
		{"u:0", "", 0, false},
	}
	for _, tt := range tests {
		have, ok := parseGTIDSet(tt.have)
		if ok != tt.ok {
			t.Errorf("parse %q ok %v", tt.have, ok)
			continue
		}
		if !ok {
			continue
		}
		want, _ := parseGTIDSet(tt.want)
		if got := have.missingFrom(want); got != tt.missing {
			t.Errorf("%q missing from %q: %d, want %d", tt.have, tt.want, got, tt.missing)
		}
	}
}
