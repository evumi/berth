package deploy

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/routing"
	"github.com/evumi/berth/internal/panel/store"
)

// storeEdge sends every domain through the edge with the deployment metadata the gate shows:
// the live deployment, or the latest one's status while a newer one is under way.
type storeEdge struct{ st store.Store }

func (s storeEdge) EdgeInput(ctx context.Context, domains []core.Domain) (*routing.EdgeInput, error) {
	out := &routing.EdgeInput{Hosts: map[string]routing.EdgeHost{}}
	for _, d := range domains {
		os := s.st.Org(d.OrgID)
		deps, err := os.Deployments(ctx, d.ServiceID, d.EnvironmentID, 1)
		if err != nil {
			return nil, err
		}
		m := &agentpb.EdgeDeployment{}
		if live, err := os.LiveDeployment(ctx, d.ServiceID, d.EnvironmentID); err == nil {
			m.DeploymentId, m.Status = live.ID, string(live.Status)
		} else if !errors.Is(err, core.ErrNotFound) {
			return nil, err
		}
		if len(deps) > 0 && deps[0].ID != m.DeploymentId {
			m.Status = string(deps[0].Status)
		}
		out.Hosts[d.ID] = routing.EdgeHost{Toolbar: true, Deployment: m}
	}
	return out, nil
}

// newEdgeEnv is one node whose agent runs the edge proxy, with every domain through the edge.
func newEdgeEnv(t *testing.T) *tenv {
	e := newTestEnv(t, 1)
	e.stop()
	n, err := e.st.System().Node(context.Background(), "node1")
	if err != nil {
		t.Fatal(err)
	}
	n.EdgeProxy = true
	if err := e.st.System().UpsertNode(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	e.edge = storeEdge{e.st}
	e.start()
	return e
}

// lastEdge is the deployment metadata of host in the last routes the node received.
func (e *tenv) lastEdge(node, domainHost string) *agentpb.EdgeDeployment {
	e.agents.mu.Lock()
	defer e.agents.mu.Unlock()
	for i := len(e.agents.log) - 1; i >= 0; i-- {
		s := e.agents.log[i]
		r := s.msg.GetRoutes()
		if s.node != node || r == nil {
			continue
		}
		for _, h := range r.GetEdge().GetHosts() {
			if h.GetHost() == domainHost {
				return h.GetDeployment()
			}
		}
		return nil
	}
	return nil
}

// A deployment's last route push precedes its final status (rolling: routes, then live), so
// the edge must get the routes once more after the run ends, or the preview toolbar keeps
// "switching" and the previous deployment until an unrelated route change.
func TestEdgeMetadataFollowsFinalStatus(t *testing.T) {
	for _, strategy := range []core.Strategy{core.StrategyRolling, core.StrategyRecreate, core.StrategyBlueGreen} {
		t.Run(string(strategy), func(t *testing.T) {
			e := newEdgeEnv(t)
			e.service("svc_web", func(s *core.Service) { s.Strategy = strategy; s.Replicas = 2 })

			check := func(depID string, want core.DeployStatus) {
				t.Helper()
				e.wait(depID, want)
				e.settle()
				got := e.lastEdge("node1", "web.example.org")
				if got.GetDeploymentId() != depID || got.GetStatus() != string(want) {
					t.Fatalf("edge metadata = %q/%q, want %s/%s", got.GetDeploymentId(), got.GetStatus(), depID, want)
				}
			}
			d1 := e.queue("svc_web", nil)
			check(d1.ID, core.DeployLive)
			d2 := e.queue("svc_web", nil)
			check(d2.ID, core.DeployLive)
		})
	}
}

// A failed update leaves the previous deployment live; the edge shows the failure, never the
// transient status of the last push.
func TestEdgeMetadataAfterFailedUpdate(t *testing.T) {
	e := newEdgeEnv(t)
	e.service("svc_web", func(s *core.Service) { s.Strategy = core.StrategyRolling; s.Replicas = 1 })
	d1 := e.queue("svc_web", nil)
	e.wait(d1.ID, core.DeployLive)
	e.settle()

	e.agents.setHook(func(node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
		if m.GetHealth() == nil {
			return nil, nil, false
		}
		res := okRes(m)
		res.Result = &agentpb.CommandResult_Health{Health: &agentpb.HealthResult{Detail: "container is not running: exited with code 1"}}
		return res, nil, true
	})
	d2 := e.queue("svc_web", nil)
	e.wait(d2.ID, core.DeployFailed)
	e.settle()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := e.lastEdge("node1", "web.example.org")
		if got.GetDeploymentId() == d1.ID && got.GetStatus() == string(core.DeployFailed) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("edge metadata = %q/%q, want %s/failed", got.GetDeploymentId(), got.GetStatus(), d1.ID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
