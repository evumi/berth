package api

import (
	"context"
	"fmt"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/deploy"
)

type fakeDrainer struct {
	called string
	rep    deploy.DrainReport
}

func (f *fakeDrainer) DrainNode(_ context.Context, nodeID string) (deploy.DrainReport, error) {
	f.called = nodeID
	return f.rep, nil
}

func TestNodeSchedulingAndDrain(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_s1", Name: "s1", Status: core.NodeOnline, Worker: true}))
	c := w.owner
	member := h.login("member@example.com", "member password")
	member.must(403, "PATCH", "/nodes/nod_s1", map[string]any{"builder": true}, nil)
	member.must(403, "POST", "/nodes/nod_s1/drain", nil, nil)

	var n core.Node
	c.must(200, "PATCH", "/nodes/nod_s1", map[string]any{"builder": true, "worker": false}, &n)
	if !n.Builder || n.Worker || n.Cordoned {
		t.Fatalf("roles %+v", n)
	}
	// Agent reconnects never overwrite admin-owned roles.
	got, _ := h.db.System().Node(ctx, "nod_s1")
	got.Worker, got.Builder = true, false
	must(t, h.db.System().UpdateNodeIfSerial(ctx, got, got.CertSerial))
	must(t, h.db.System().UpsertNode(ctx, got))
	got, _ = h.db.System().Node(ctx, "nod_s1")
	if !got.Builder {
		t.Fatalf("after agent writes %+v", got)
	}
	// A partial patch keeps the other fields.
	c.must(200, "PATCH", "/nodes/nod_s1", map[string]any{"worker": true}, &n)
	if !n.Builder || !n.Worker {
		t.Fatalf("partial %+v", n)
	}

	c.must(503, "POST", "/nodes/nod_s1/drain", nil, nil)
	f := &fakeDrainer{rep: deploy.DrainReport{Moved: []deploy.DrainItem{{ServiceID: "svc_1"}}, Blocked: []deploy.DrainItem{}}}
	h.s.d.Drainer = f
	c.must(404, "POST", "/nodes/nod_nope/drain", nil, nil)
	var rep deploy.DrainReport
	c.must(200, "POST", "/nodes/nod_s1/drain", nil, &rep)
	if f.called != "nod_s1" || len(rep.Moved) != 1 {
		t.Fatalf("drain %q %+v", f.called, rep)
	}
	got, _ = h.db.System().Node(ctx, "nod_s1")
	if !got.Cordoned || !got.Worker || !got.Builder {
		t.Fatalf("drain must cordon and keep roles: %+v", got)
	}
}

type fakeEndpoints struct{ eps []string }

func (f *fakeEndpoints) AgentEndpoints(context.Context) ([]string, error) { return f.eps, nil }
func (f *fakeEndpoints) SetAgentEndpoints(_ context.Context, a []string) ([]string, error) {
	f.eps, _ = agentsrv.ValidPanelEndpoints(a)
	return f.eps, nil
}
func (f *fakeEndpoints) AgentEndpointStatus() []agentsrv.EndpointStatus {
	return []agentsrv.EndpointStatus{{NodeID: "nod_1", Supported: true, Endpoints: f.eps}}
}

func TestPanelEndpointsAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	member := h.login("member@example.com", "member password")
	c.must(503, "GET", "/nodes/panel-endpoints", nil, nil)
	h.s.d.PanelEndpoints = &fakeEndpoints{eps: []string{}}
	member.must(403, "GET", "/nodes/panel-endpoints", nil, nil)
	member.must(403, "PUT", "/nodes/panel-endpoints", map[string]any{"endpoints": []string{"new.example.com:7443"}}, nil)
	c.must(422, "PUT", "/nodes/panel-endpoints", map[string]any{"endpoints": []string{"no port"}}, nil)
	var v panelEndpointsView
	c.must(200, "PUT", "/nodes/panel-endpoints", map[string]any{"endpoints": []string{"New.example.com:7443"}}, &v)
	if len(v.Endpoints) != 1 || v.Endpoints[0] != "new.example.com:7443" || len(v.Nodes) != 1 {
		t.Fatalf("%+v", v)
	}
	c.must(200, "GET", "/nodes/panel-endpoints", nil, &v)
	if len(v.Endpoints) != 1 || !v.Nodes[0].Supported {
		t.Fatalf("%+v", v)
	}
}

type disconnectedEndpoints struct{ fakeEndpoints }

func (*disconnectedEndpoints) AgentEndpointStatus() []agentsrv.EndpointStatus { return nil }

func TestPanelEndpointsEmptyListsAreArrays(t *testing.T) {
	for _, connected := range []bool{false, true} {
		t.Run(fmt.Sprint(connected), func(t *testing.T) {
			h, w, _ := p2Harness(t)
			if connected {
				h.s.d.PanelEndpoints = &fakeEndpoints{}
			} else {
				h.s.d.PanelEndpoints = &disconnectedEndpoints{}
			}
			for _, method := range []string{"GET", "PUT"} {
				var v panelEndpointsView
				var body any
				if method == "PUT" {
					body = map[string]any{"endpoints": []string{}}
				}
				w.owner.must(200, method, "/nodes/panel-endpoints", body, &v)
				if v.Endpoints == nil || v.Nodes == nil {
					t.Fatalf("%s returned null arrays: %+v", method, v)
				}
				for _, n := range v.Nodes {
					if n.Endpoints == nil {
						t.Fatalf("%s returned null agent endpoints: %+v", method, n)
					}
				}
			}
		})
	}
}

func TestNodeSchedulingRejectsOfflineStatesBeforeCombinedPatch(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_fenced", Name: "fenced", Worker: true, Status: core.NodeOnline}))
	for _, state := range []core.NodeOfflineState{core.NodeOfflineMoving, core.NodeOfflineDone, core.NodeOfflineFailed} {
		must(t, h.db.System().SetNodeOffline(ctx, "nod_fenced", state, "", nil))
		for _, field := range []string{"worker", "builder", "cordoned"} {
			w.owner.must(409, "PATCH", "/nodes/nod_fenced", map[string]any{field: false, "public_address": "new.example.com"}, nil)
			n, err := h.db.System().Node(ctx, "nod_fenced")
			must(t, err)
			if n.PublicAddress != "" || !n.Worker || n.Builder || n.Cordoned {
				t.Fatalf("rejected %s PATCH mutated node: %+v", state, n)
			}
		}
	}
	must(t, h.db.System().SetNodeOffline(ctx, "nod_fenced", core.NodeInService, "", nil))
	w.owner.must(200, "PATCH", "/nodes/nod_fenced", map[string]any{"builder": true, "public_address": "new.example.com"}, nil)
}
