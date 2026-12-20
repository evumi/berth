package api

import (
	"context"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/panel/agentsrv"
)

type fakeRetiredEndpoints struct {
	fakeEndpoints
	retired []string
}

func (f *fakeRetiredEndpoints) AgentRetiredEndpoints(context.Context) ([]string, error) {
	return f.retired, nil
}

func (f *fakeRetiredEndpoints) SetAgentRetiredEndpoints(_ context.Context, a []string) ([]string, error) {
	f.retired, _ = agentsrv.ValidRetiredEndpoints(a)
	return f.retired, nil
}

func TestPanelEndpointsRetiredAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	c := w.owner
	member := h.login("member@example.com", "member password")
	f := &fakeRetiredEndpoints{}
	h.s.d.PanelEndpoints = f
	member.must(403, "PUT", "/nodes/panel-endpoints", map[string]any{"retired": []string{"old.example.com:7001"}}, nil)

	// Empty is an array, not null.
	var v panelEndpointsView
	c.must(200, "GET", "/nodes/panel-endpoints", nil, &v)
	if v.Retired == nil || len(v.Retired) != 0 {
		t.Fatalf("retired = %#v", v.Retired)
	}

	// A PUT without retired leaves it unchanged.
	f.retired = []string{"old.example.com:7001"}
	c.must(200, "PUT", "/nodes/panel-endpoints", map[string]any{"endpoints": []string{"new.example.com:7443"}}, &v)
	if !slices.Equal(v.Retired, []string{"old.example.com:7001"}) || !slices.Equal(v.Endpoints, []string{"new.example.com:7443"}) {
		t.Fatalf("%+v", v)
	}

	// Retired alone keeps the live list.
	c.must(200, "PUT", "/nodes/panel-endpoints", map[string]any{"retired": []string{"Gone.example.com:7001"}}, &v)
	if !slices.Equal(v.Retired, []string{"gone.example.com:7001"}) || !slices.Equal(v.Endpoints, []string{"new.example.com:7443"}) {
		t.Fatalf("%+v", v)
	}

	// Invalid, and live-and-retired, are 422 and change nothing.
	c.must(422, "PUT", "/nodes/panel-endpoints", map[string]any{"retired": []string{"no port"}}, nil)
	c.must(422, "PUT", "/nodes/panel-endpoints", map[string]any{"endpoints": []string{"a.example.com:1"}, "retired": []string{"A.example.com:1"}}, nil)
	if !slices.Equal(f.eps, []string{"new.example.com:7443"}) || !slices.Equal(f.retired, []string{"gone.example.com:7001"}) {
		t.Fatalf("changed on error: %v %v", f.eps, f.retired)
	}

	// [] clears it.
	c.must(200, "PUT", "/nodes/panel-endpoints", map[string]any{"retired": []string{}}, &v)
	if v.Retired == nil || len(v.Retired) != 0 {
		t.Fatalf("%+v", v)
	}

	// A panel without the retired list answers [] and refuses to set one.
	h.s.d.PanelEndpoints = &fakeEndpoints{eps: []string{}}
	c.must(200, "GET", "/nodes/panel-endpoints", nil, &v)
	if v.Retired == nil {
		t.Fatalf("%+v", v)
	}
	c.must(503, "PUT", "/nodes/panel-endpoints", map[string]any{"retired": []string{"a.example.com:1"}}, nil)
}

type meshRetiredEndpoints struct{ fakeRetiredEndpoints }

func (f *meshRetiredEndpoints) MeshControlAddr() string     { return "100.64.0.4:7001" }
func (f *meshRetiredEndpoints) MeshControlConfigured() bool { return true }

// A request that sets both lists is refused as a whole when its retired list cannot be
// stored: the endpoints are not saved and pushed first, with a 422 and no audit record after.
func TestPanelEndpointsRefusesBeforeStoring(t *testing.T) {
	h, w, _ := p2Harness(t)
	f := &meshRetiredEndpoints{}
	f.eps = []string{"old.example.com:7001"}
	h.s.d.PanelEndpoints = f
	r := w.owner.do("PUT", "/nodes/panel-endpoints", map[string]any{
		"endpoints": []string{"new.example.com:7001"}, "retired": []string{"100.64.0.4:7001"}})
	if r.status != 422 || r.errField() != "retired" {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if !slices.Equal(f.eps, []string{"old.example.com:7001"}) || len(f.retired) != 0 {
		t.Fatalf("stored before the refusal: %v %v", f.eps, f.retired)
	}
}
