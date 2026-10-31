package updates

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func node(id string, ingress bool, version string) core.Node {
	return core.Node{ID: id, Name: id, Ingress: ingress, Worker: true, Status: core.NodeOnline, Version: version}
}

func TestPlanOrder(t *testing.T) {
	ns := []core.Node{node("i2", true, ""), node("w1", false, ""), node("w2", false, ""), node("i1", true, ""),
		node("w3", false, ""), node("w4", false, "")}
	var got []string
	for _, b := range plan(ns, 3) {
		var ids []string
		for _, n := range b {
			ids = append(ids, n.ID)
		}
		got = append(got, strings.Join(ids, ","))
	}
	want := "w1,w2,w3|w4|i1|i2"
	if strings.Join(got, "|") != want {
		t.Fatalf("plan = %s, want %s", strings.Join(got, "|"), want)
	}
}

func rolloutFixture(t *testing.T, nodes ...core.Node) *mgrFixture {
	f := newMgr(t, "v0.0.2", nodes...)
	writeAgentBins(t, filepath.Join(f.data, "agent-binaries"))
	for _, n := range nodes {
		f.m.OnHello(n, &agentpb.Hello{Version: n.Version, SelfUpdate: true, Arch: "amd64"})
	}
	return f
}

func TestRolloutIngressOneAtATime(t *testing.T) {
	ctx := context.Background()
	f := rolloutFixture(t, node("w1", false, "v0.0.1"), node("w2", false, "v0.0.1"), node("w3", false, "v0.0.1"),
		node("w4", false, "v0.0.1"), node("i1", true, "v0.0.1"), node("i2", true, "v0.0.1"), node("ok", false, "v0.0.2"))
	if err := f.m.StartAgents(ctx, nil, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	u := waitState(t, f.m, StepDone, StepFailed)
	if u.State != StepDone || u.Agents.Total != 6 || u.Agents.Done != 6 {
		t.Fatalf("%+v", u)
	}
	f.nodes.mu.Lock()
	defer f.nodes.mu.Unlock()
	if f.nodes.maxIngr != 1 {
		t.Fatalf("%d ingress nodes updated at once", f.nodes.maxIngr)
	}
	if f.nodes.maxAll > 3 {
		t.Fatalf("%d nodes updated at once, batch is 3", f.nodes.maxAll)
	}
	order := strings.Join(f.nodes.order, ",")
	if !strings.HasSuffix(order, "i1,i2") {
		t.Fatalf("ingress nodes go last, one by one: %s", order)
	}
	for _, id := range []string{"w1", "w2", "w3", "w4", "i1", "i2"} {
		if f.nodes.nodes[id].Version != "v0.0.2" {
			t.Fatalf("%s not updated", id)
		}
	}
	for _, id := range f.nodes.order {
		if id == "ok" {
			t.Fatal("a current node was updated")
		}
	}
}

func TestRolloutStopsOnFirstFailure(t *testing.T) {
	ctx := context.Background()
	f := rolloutFixture(t, node("w1", false, "v0.0.1"), node("i1", true, "v0.0.1"), node("i2", true, "v0.0.1"))
	f.nodes.onUpdate = func(id string, _ *agentpb.UpdateAgent) *agentpb.CommandResult {
		if id == "i1" {
			return &agentpb.CommandResult{Error: "download: 404 Not Found"}
		}
		return nil
	}
	if err := f.m.StartAgents(ctx, nil, "u"); err != nil {
		t.Fatal(err)
	}
	u := waitState(t, f.m, StepDone, StepFailed)
	if u.State != StepFailed || !strings.Contains(u.Error, "i1") || u.Agents.Done != 1 || u.Agents.Failed != 1 {
		t.Fatalf("%+v", u)
	}
	f.nodes.mu.Lock()
	order := strings.Join(f.nodes.order, ",")
	f.nodes.mu.Unlock()
	if order != "w1,i1" {
		t.Fatalf("the rollout must stop at i1: %s", order)
	}
	st := f.m.Status(ctx)
	for _, n := range st.Nodes {
		switch n.ID {
		case "i1":
			if n.Update != NodeFailed || !strings.Contains(n.Error, "404") {
				t.Fatalf("i1 %+v", n)
			}
		case "i2":
			if n.Update != NodePending {
				t.Fatalf("i2 %+v", n)
			}
		}
	}
}

func TestRolloutRoutesMustConfirm(t *testing.T) {
	ctx := context.Background()
	f := rolloutFixture(t, node("i1", true, "v0.0.1"))
	f.nodes.refresh["i1"] = errors.New("unconfirmed")
	defer func(d time.Duration) { routeRetryPause = d }(routeRetryPause)
	routeRetryPause = 10 * time.Millisecond
	if err := f.m.StartAgents(ctx, nil, "u"); err != nil {
		t.Fatal(err)
	}
	// RefreshNode is retried 4 times with 5 s between: wait for a definitive state.
	deadline := time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		f.m.mu.Lock()
		s := f.m.up
		f.m.mu.Unlock()
		if s.State == StepFailed {
			if !strings.Contains(s.Error, "routes not confirmed") {
				t.Fatalf("%+v", s)
			}
			return
		}
		if s.State == StepDone {
			t.Fatal("an ingress whose routes are not confirmed counted as done")
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("timeout")
}

func TestRolloutOldAgents(t *testing.T) {
	ctx := context.Background()
	f := newMgr(t, "v0.0.2", node("old", false, "v0.0.1"), node("new", false, "v0.0.1"))
	writeAgentBins(t, filepath.Join(f.data, "agent-binaries"))
	f.m.OnHello(node("old", false, ""), &agentpb.Hello{Version: "v0.0.1"}) // no self_update
	f.m.OnHello(node("new", false, ""), &agentpb.Hello{Version: "v0.0.1", SelfUpdate: true, Arch: "amd64"})
	var ue *Error
	if err := f.m.StartAgents(ctx, []string{"old"}, "u"); !errors.As(err, &ue) || ue.Field != "node_ids" {
		t.Fatalf("old agent selected: %v", err)
	}
	if err := f.m.StartAgents(ctx, []string{"nope"}, "u"); !errors.As(err, &ue) {
		t.Fatalf("unknown node: %v", err)
	}
	// All lagging: only the one that can update itself is sent UpdateAgent.
	if err := f.m.StartAgents(ctx, nil, "u"); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.m, StepDone)
	f.nodes.mu.Lock()
	defer f.nodes.mu.Unlock()
	if strings.Join(f.nodes.order, ",") != "new" {
		t.Fatalf("order %v", f.nodes.order)
	}
}

func TestRolloutUnknownCommandIsManual(t *testing.T) {
	ctx := context.Background()
	f := rolloutFixture(t, node("w1", false, "v0.0.1"))
	f.nodes.onUpdate = func(string, *agentpb.UpdateAgent) *agentpb.CommandResult {
		return &agentpb.CommandResult{Error: "unknown command"}
	}
	f.m.StartAgents(ctx, nil, "u")
	u := waitState(t, f.m, StepFailed)
	if !strings.Contains(u.Error, "upgrade it by hand") {
		t.Fatalf("%+v", u)
	}
}

func TestRolloutSendsVerifiedDownload(t *testing.T) {
	ctx := context.Background()
	f := rolloutFixture(t, node("w1", false, "v0.0.1"))
	var got *agentpb.UpdateAgent
	f.nodes.onUpdate = func(_ string, u *agentpb.UpdateAgent) *agentpb.CommandResult { got = u; return nil }
	f.m.StartAgents(ctx, nil, "u")
	waitState(t, f.m, StepDone)
	if got.GetVersion() != "v0.0.2" || got.GetUrl() != "https://berth.example.com/downloads/berth-agent-linux-amd64" ||
		got.GetSha256() != sum([]byte("agent v0.0.2 amd64")) {
		t.Fatalf("%+v", got)
	}
}

// After a panel upgrade the agent reconnects on its own backoff, well after the new panel is
// healthy. The rollout must wait for it (the field bug: one try 20 s after start found nothing
// and the single node stayed behind), and try a failing node once, not in a loop.
func TestCatchUpAgentsWaitsForLateReconnect(t *testing.T) {
	defer func(d time.Duration) { agentSweep = d }(agentSweep)
	agentSweep = 10 * time.Millisecond
	ctx := context.Background()
	f := newMgr(t, "v0.0.2", node("ctl", true, "v0.0.1"), node("bad", false, "v0.0.1"))
	writeAgentBins(t, filepath.Join(f.data, "agent-binaries"))
	f.nodes.connected["ctl"] = false // the panel restarted; the agent is not back yet
	f.m.OnHello(node("bad", false, "v0.0.1"), &agentpb.Hello{Version: "v0.0.1", SelfUpdate: true, Arch: "amd64"})
	f.nodes.onUpdate = func(id string, _ *agentpb.UpdateAgent) *agentpb.CommandResult {
		if id == "bad" {
			return &agentpb.CommandResult{Error: "download: 404 Not Found"}
		}
		return nil
	}
	done := make(chan struct{})
	go func() {
		f.m.catchUpAgents(ctx, time.Now().Add(10*time.Second))
		close(done)
	}()
	waitState(t, f.m, StepFailed)
	time.Sleep(50 * time.Millisecond)
	f.nodes.mu.Lock()
	f.nodes.connected["ctl"] = true
	f.nodes.mu.Unlock()
	f.m.OnHello(node("ctl", true, "v0.0.1"), &agentpb.Hello{Version: "v0.0.1", SelfUpdate: true, Arch: "amd64"})
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("catch-up never finished")
	}
	if u := waitState(t, f.m, StepDone, StepFailed); u.State != StepDone {
		t.Fatalf("%+v", u)
	}
	f.nodes.mu.Lock()
	defer f.nodes.mu.Unlock()
	if f.nodes.nodes["ctl"].Version != "v0.0.2" {
		t.Fatalf("the late agent was not updated: %+v (order %v)", f.nodes.nodes["ctl"], f.nodes.order)
	}
	if got := strings.Join(f.nodes.order, ","); got != "bad,ctl" {
		t.Fatalf("UpdateAgent order = %s; a failed node is tried once", got)
	}
}

// Clicking a node that the running rollout is already restarting (offline for the moment, or
// queued) is not an error: the page may show it as pending until the next poll.
func TestStartAgentsAgainWhileRolling(t *testing.T) {
	ctx := context.Background()
	f := rolloutFixture(t, node("ctl", true, "v0.0.1"))
	sent := make(chan struct{})
	f.nodes.onUpdate = func(id string, _ *agentpb.UpdateAgent) *agentpb.CommandResult {
		f.nodes.mu.Lock()
		f.nodes.connected[id] = false // restarting
		f.nodes.mu.Unlock()
		close(sent)
		return nil
	}
	if err := f.m.StartAgents(ctx, nil, ""); err != nil {
		t.Fatal(err)
	}
	<-sent
	for _, ids := range [][]string{{"ctl"}, nil} {
		if err := f.m.StartAgents(ctx, ids, "usr_admin"); err != nil {
			t.Fatalf("StartAgents(%v) during the rollout: %v", ids, err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	f.nodes.mu.Lock()
	f.nodes.connected["ctl"] = true
	f.nodes.mu.Unlock()
	if u := waitState(t, f.m, StepDone, StepFailed); u.State != StepDone || u.Agents.Total != 1 {
		t.Fatalf("%+v", u)
	}
	// Done: the node is current, asking again is a no-op.
	if err := f.m.StartAgents(ctx, []string{"ctl"}, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	f.nodes.mu.Lock()
	defer f.nodes.mu.Unlock()
	if len(f.nodes.order) != 1 {
		t.Fatalf("UpdateAgent sent %d times", len(f.nodes.order))
	}
}
