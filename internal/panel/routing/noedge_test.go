package routing

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// A node without a running edge proxy gets no edge table: protected hostnames fail closed
// (503), toolbar-only ones go direct, without the toolbar.
func TestRenderNoEdge(t *testing.T) {
	r, err := Render(edgeInput(), Options{NoEdge: true})
	if err != nil {
		t.Fatal(err)
	}
	y := string(r.YAML)
	if r.Edge != nil || strings.Contains(y, EdgeURLToken) || strings.Contains(y, "service: "+EdgeService+"\n") {
		t.Fatalf("edge in a no-edge document:\n%s", y)
	}
	for _, h := range []string{"web-pr-1.acme.preview.example.com", "web-pr-2.acme.preview.example.com"} {
		if !failsClosed(t, r.YAML, h) {
			t.Fatalf("%s does not fail closed:\n%s", h, y)
		}
	}
	if rt, ok := routerFor(t, r.YAML, "shop.example.org"); !ok || rt.Service != ServiceName("svc_web", "env_prod") || strings.Contains(y, "10.0.0.1:32001") {
		t.Fatalf("toolbar-only host not routed directly (or a protected backend leaked):\n%s", y)
	}
}

// failsClosed reports whether host's router is the panel's edge-unavailable page.
func failsClosed(t *testing.T, document []byte, host string) bool {
	t.Helper()
	rt, ok := routerFor(t, document, host)
	if !ok || rt.Service != panelService || len(rt.Middlewares) == 0 {
		return false
	}
	var d doc
	if err := yaml.Unmarshal(document, &d); err != nil {
		t.Fatal(err)
	}
	mw := d.HTTP.Middlewares[rt.Middlewares[0]]
	return mw.ReplacePath != nil && mw.ReplacePath.Path == "/_berth/error/edge-unavailable"
}

func routerFor(t *testing.T, document []byte, host string) (router, bool) {
	t.Helper()
	var d doc
	if err := yaml.Unmarshal(document, &d); err != nil {
		t.Fatal(err)
	}
	for _, rt := range d.HTTP.Routers {
		if rt.Rule == hostRule(host) {
			return rt, true
		}
	}
	return router{}, false
}

type recSender struct {
	mu   sync.Mutex
	msgs map[string]*agentpb.ApplyRoutes
}

func (s *recSender) Send(_ context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	s.mu.Lock()
	s.msgs[node] = m.GetRoutes()
	s.mu.Unlock()
	v := m.GetRoutes().GetVersion()
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Routes{Routes: &agentpb.ApplyRoutesResult{Version: v, Confirmed: true}}}, nil
}

type edgeSrc map[string]EdgeHost

func (e edgeSrc) EdgeInput(context.Context, []core.Domain) (*EdgeInput, error) {
	return &EdgeInput{PanelURL: "https://panel.example.com", Hosts: e}, nil
}

// Each ingress node gets the document for its own edge: only nodes that report a running edge
// proxy route hostnames through it (older agents do not substitute its URL at all).
func TestRefresherEdgePerNode(t *testing.T) {
	ctx := context.Background()
	s := &recSender{msgs: map[string]*agentpb.ApplyRoutes{}}
	r := NewRefresher(routeStore(t), s, ingress{{ID: "n1", EdgeProxy: true}, {ID: "n2"}}, kek{}, Options{}, nil)
	r.SetEdge(edgeSrc{"d1": {Protected: true}})
	if err := r.RefreshRoutes(ctx); err != nil {
		t.Fatal(err)
	}
	n1, n2 := s.msgs["n1"], s.msgs["n2"]
	if n1.GetVersion() != n2.GetVersion() {
		t.Fatalf("versions %s %s", n1.GetVersion(), n2.GetVersion())
	}
	if len(n1.GetEdge().GetHosts()) != 1 || !strings.Contains(string(n1.GetTraefikYaml()), "service: "+EdgeService) {
		t.Fatalf("n1 (edge):\n%s", n1.GetTraefikYaml())
	}
	if n2.GetEdge() != nil || !failsClosed(t, n2.GetTraefikYaml(), "web.example.org") || strings.Contains(string(n2.GetTraefikYaml()), EdgeURLToken) {
		t.Fatalf("n2 (no edge):\n%s", n2.GetTraefikYaml())
	}
}

type policyEdgeSource struct {
	policy *core.WAFClientIP
}

func (e *policyEdgeSource) EdgeInput(context.Context, []core.Domain) (*EdgeInput, error) {
	return &EdgeInput{ClientIPPolicy: e.policy}, nil
}

func TestRefresherClientIPPolicyWithoutHosts(t *testing.T) {
	ctx := context.Background()
	s := &recSender{msgs: map[string]*agentpb.ApplyRoutes{}}
	r := NewRefresher(routeStore(t), s, ingress{{ID: "n1", EdgeProxy: true}, {ID: "n2"}}, kek{}, Options{}, nil)
	source := &policyEdgeSource{policy: &core.WAFClientIP{Mode: "custom", Header: "X-Real-IP", TrustedCIDRs: []string{"192.0.2.0/24"}}}
	r.SetEdge(source)
	refresh := func() (string, []byte) {
		t.Helper()
		if err := r.RefreshRoutes(ctx); err != nil {
			t.Fatal(err)
		}
		a, b := s.msgs["n1"], s.msgs["n2"]
		if a.GetEdge() != nil || b.GetEdge() != nil {
			t.Fatal("unexpected host table")
		}
		if a.GetVersion() != b.GetVersion() || string(a.GetClientIpPolicy()) != string(b.GetClientIpPolicy()) {
			t.Fatal("node variants disagree on policy or version")
		}
		return a.GetVersion(), a.GetClientIpPolicy()
	}
	version, policy := refresh()
	var decoded core.WAFClientIP
	if err := json.Unmarshal(policy, &decoded); err != nil || decoded.Mode != "custom" || decoded.Header != "X-Real-IP" || len(decoded.TrustedCIDRs) != 1 || decoded.TrustedCIDRs[0] != "192.0.2.0/24" {
		t.Fatalf("policy %s: %v", policy, err)
	}
	same, _ := refresh()
	if same != version {
		t.Fatalf("unchanged policy changed version: %s -> %s", version, same)
	}
	source.policy.Header = "True-Client-IP"
	changed, _ := refresh()
	if changed == version {
		t.Fatal("policy change did not change version")
	}
	source.policy.Mode = "header"
	if invalid, policy := refresh(); policy != nil || invalid == changed {
		t.Fatalf("invalid policy shipped: %q", policy)
	}
	source.policy.Mode = "custom"
	source.policy = nil
	legacy, policy := refresh()
	if policy != nil || legacy == changed {
		t.Fatalf("nil policy: %q, version %s", policy, legacy)
	}
}
