package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
)

// pausable lets the proxies of w be paused. It returns the containers paused now.
func pausable(w *writeEnv, old bool) (paused map[string]bool) {
	paused = map[string]bool{}
	inner := w.agents.hook
	w.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		reply := func(position, refused string) (*agentpb.CommandResult, error, bool) {
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: refused == "", Error: refused, Result: &agentpb.CommandResult_DatabaseControl{
				DatabaseControl: &agentpb.DatabaseControlResult{Ready: true, Position: position}}}, nil, true
		}
		w.mu.Lock()
		is := paused[q.GetContainerId()]
		switch q.GetOp() {
		case "proxy_pause":
			paused[q.GetContainerId()] = true
		case "proxy_resume":
			if w.route[q.GetContainerId()] != "pg--m0" {
				w.t.Errorf("resumed while it leads to %q", w.route[q.GetContainerId()])
			}
			delete(paused, q.GetContainerId())
		}
		w.mu.Unlock()
		switch q.GetOp() {
		case "proxy_activity":
			if old {
				return reply("", "postgres does not support proxy_activity")
			}
			raw, _ := json.Marshal(core.ProxyActivity{Paused: is})
			return reply(string(raw), "")
		case "proxy_route":
			if is && q.GetPosition() != "quick" {
				return reply("", "connect through the proxy: timed out")
			}
		}
		return inner(node, m)
	})
	return paused
}

// A proxy that maintenance left paused is resumed without another deployment, pointed at the
// recorded primary first.
func TestLeftPausedProxyIsResumed(t *testing.T) {
	for _, old := range []bool{false, true} {
		w := newWriteEnv(t, 1)
		paused := pausable(w, old)
		ctx := t.Context()
		p := w.proxies()[0]
		w.set(func() { paused[p.ContainerID] = true; w.route[p.ContainerID] = "pg--m9" })
		isPaused := func() (is bool) { w.set(func() { is = paused[p.ContainerID] }); return is }

		_, release, _ := w.o.claimRecovery(ctx, p)
		w.o.readRoutePass(ctx)
		if !isPaused() {
			t.Fatal("resumed while a deployment holds the service")
		}
		release()
		m := w.members("svc_pg")[0]
		m.PromotionPending = true
		if err := w.st.Org(w.org).PutDBMember(ctx, &m); err != nil {
			t.Fatal(err)
		}
		w.o.readRoutePass(ctx)
		if !isPaused() {
			t.Fatal("resumed while a promotion is pending")
		}
		m.PromotionPending = false
		if err := w.st.Org(w.org).PutDBMember(ctx, &m); err != nil {
			t.Fatal(err)
		}
		w.o.readRoutePass(ctx)
		if isPaused() {
			t.Fatalf("still paused (agent without proxy_activity: %v)", old)
		}
		if got := strings.Count(w.timeline(), "still paused by maintenance"); got != map[bool]int{false: 1, true: 0}[old] {
			t.Errorf("%d notes on the timeline (agent without proxy_activity: %v)", got, old)
		}
		// Nor with the periodic check in full: each call leaves zombies in an older proxy.
		w.agents.reset()
		for range 3 {
			w.advance(writeRouteVerify)
			w.o.readRoutePass(ctx)
		}
		if n := len(w.sent("proxy_resume")) + len(w.sent("proxy_activity")) + len(w.sent("proxy_primary")); n != 0 {
			t.Errorf("%d operations on a proxy that is known to run", n)
		}
		if len(w.sent("proxy_route")) < 3 {
			t.Error("the periodic check in full did not run")
		}
	}
}

// A resume that fails is tried again within the retry delay, also where the route check that
// follows succeeds on a paused proxy (an agent that opens no connection for it).
func TestFailedBackgroundResumeIsTriedAgain(t *testing.T) {
	w := newWriteEnv(t, 1)
	paused := pausable(w, false)
	p := w.proxies()[0]
	inner, fails := w.agents.hook, 1
	w.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		q := m.GetDatabaseControl()
		var fail bool
		w.set(func() {
			if fail = q.GetOp() == "proxy_resume" && fails > 0; fail {
				fails--
			}
		})
		switch {
		case fail:
			return nil, errors.New("timed out"), true
		case q.GetOp() == "proxy_route":
			return &agentpb.CommandResult{RequestId: m.RequestId, Ok: true, Result: &agentpb.CommandResult_DatabaseControl{DatabaseControl: &agentpb.DatabaseControlResult{Ready: true}}}, nil, true
		}
		return inner(node, m)
	})
	w.set(func() { paused[p.ContainerID] = true })
	isPaused := func() (is bool) { w.set(func() { is = paused[p.ContainerID] }); return is }
	w.o.readRoutePass(t.Context())
	if !isPaused() {
		t.Fatal("this test needs a resume that fails")
	}
	w.advance(time.Minute)
	w.o.readRoutePass(t.Context())
	if isPaused() {
		t.Error("a failed resume was taken for done")
	}
}

// A deployment that could not resume its proxy leaves it to the next pass, not to the next hour.
func TestFailedResumeIsTriedAgain(t *testing.T) {
	w := newWriteEnv(t, 1)
	paused := pausable(w, false)
	w.o.readRoutePass(t.Context()) // everything verified: the next look in full is in ten minutes
	inner, broken := w.agents.hook, true
	w.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		var fail bool
		w.set(func() { fail = broken })
		if q := m.GetDatabaseControl(); fail && slices.Contains([]string{"proxy_primary", "proxy_resume"}, q.GetOp()) {
			return nil, errors.New("node away"), true
		}
		return inner(node, m)
	})
	d := w.queue("svc_pg", nil)
	w.wait(d.ID, core.DeployFailed)
	w.settle()
	w.set(func() { broken = false })
	if len(paused) == 0 {
		t.Fatal("the deployment left no proxy paused; this test needs one")
	}
	w.o.readRoutePass(t.Context())
	w.set(func() {
		if len(paused) != 0 {
			t.Errorf("still paused: %v", paused)
		}
	})
}

// The retry of an interrupted deployment may wait for a node that is away. The proxies on the
// others are resumed meanwhile, although the retry holds the service.
func TestWaitingRetryResumesProxies(t *testing.T) {
	w := newWriteEnv(t, 1)
	paused := pausable(w, false)
	w.stop() // the loops read cfg
	w.o.cfg.ReadRouteInterval = time.Hour
	p := w.proxies()[0]
	w.set(func() { paused[p.ContainerID] = true })
	os := w.st.Org(w.org)
	svc, err := os.Service(t.Context(), "svc_pg")
	if err != nil {
		t.Fatal(err)
	}
	_, release, _ := w.o.claimRecovery(t.Context(), p)
	defer release()
	away := map[string]string{"node1": "node2", "node2": "node1", "node3": "node1"}[p.NodeID]
	w.disconnect(away, w.o.cfg.Now())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d, err := os.LiveDeployment(ctx, "svc_pg", w.env)
	if err != nil {
		t.Fatal(err)
	}
	env, err := os.Environment(ctx, w.env)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- (&run{o: w.o, os: os, svc: svc, env: env, dep: d}).awaitNodeList(ctx, [][]string{{away}})
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		var left int
		w.set(func() { left = len(paused) })
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the proxy stays paused while the retry waits")
		}
	}
	cancel()
	<-done
}

// The deployment after a panel restart resumes the proxies before it replaces a replica, which may
// take long: it holds the service, so nothing else can.
func TestRetryResumesProxiesFirst(t *testing.T) {
	w := newWriteEnv(t, 2)
	paused := pausable(w, false)
	w.stop() // the loops read cfg
	w.start(func(c *Config) { c.ReadRouteInterval = time.Hour })
	proxies := w.proxies()
	w.set(func() {
		for _, p := range proxies {
			paused[p.ContainerID] = true
		}
	})
	// A pass that could not resume one waits before it tries again; the deployment does not.
	w.o.rr.mu.Lock()
	w.o.rr.write = map[string]*writeRoute{proxies[0].ID: {service: "svc_pg", env: w.env, node: proxies[0].NodeID,
		container: proxies[0].ContainerID, primary: "pg--m0", failures: 1, retry: time.Now().Add(time.Hour)}}
	w.o.rr.writeNoted = map[string]bool{}
	w.o.rr.mu.Unlock()
	inner, replaced := w.agents.hook, 0
	w.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetRun() != nil {
			w.set(func() {
				replaced++
				if len(paused) != 0 {
					t.Errorf("%d proxies are paused while a replica is replaced", len(paused))
				}
			})
		}
		if m.GetDatabaseControl().GetOp() == "proxy_pause" { // far enough: the replica is done
			return nil, errors.New("enough"), true
		}
		return inner(node, m)
	})
	w.wait(w.queue("svc_pg", nil).ID, core.DeployFailed)
	if replaced == 0 {
		t.Error("no replica was replaced; this test needs one")
	}
}

// A restart in place was interrupted after the primary stopped: the proxies hold it out of rotation.
// The next deployment starts it and finds it up to date, so nothing after that would put it back,
// and an agent before v0.5.25 does not say that it is paused.
func TestRetryPutsMySQLPrimaryBack(t *testing.T) {
	for _, agent := range []string{"new", "v0.5.24", "without proxy_members"} {
		t.Run(agent, func(t *testing.T) {
			p, _ := quietProxySQLEnv(t)
			p.stop()
			p.start(func(c *Config) { c.ReadRouteInterval = time.Hour })
			primary := p.primary()
			p.set(func() {
				p.old, p.silent = agent == "without proxy_members", agent == "v0.5.24"
				for _, srv := range p.servers {
					srv[primary] = "OFFLINE_SOFT"
				}
			})
			in := p.live("svc_x")[p.primaryOf("svc_x")][0]
			if err := p.st.Org(p.org).UpdateInstanceRouting(t.Context(), in.ID, "", core.InstanceStopped, 0); err != nil {
				t.Fatal(err)
			}
			p.wait(p.queue("svc_x", nil).ID, core.DeployLive)
			for _, px := range p.live("svc_x")[databases.ProxyMember] {
				if got := p.status(px, p.primary()); got != "ONLINE" {
					t.Errorf("the primary is %q on proxy %s", got, px.ID)
				}
			}
		})
	}
}
