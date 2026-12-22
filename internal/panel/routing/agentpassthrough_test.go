package routing

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

// An agent endpoint of the form name:443 is a route to the panel's gRPC listener on every
// ingress node: the control node's leads to the listener, the others' to the control node's
// ingress. The list changes while the panel runs, so it is read at each render.
func TestAgentPassthroughOnEveryIngressNode(t *testing.T) {
	ctx := context.Background()
	var hostsMu sync.Mutex
	hosts := []string{"agents.example.com"}
	setHosts := func(next []string) {
		hostsMu.Lock()
		hosts = next
		hostsMu.Unlock()
	}
	opts := Options{
		PanelBackend: "http://127.0.0.1:7000", RemotePanelPort: 7000,
		Passthrough: []Passthrough{{Name: "headscale", Host: "mesh.example.com", Backend: "127.0.0.1:8085"}},
		AgentPassthrough: func() []Passthrough {
			hostsMu.Lock()
			snap := append([]string(nil), hosts...)
			hostsMu.Unlock()
			var out []Passthrough
			for _, h := range snap {
				out = append(out, Passthrough{Name: "agent-" + h, Host: h, Backend: "127.0.0.1:7001"})
			}
			return out
		},
	}
	ctl := core.Node{ID: "n_ctl", Ingress: true, Worker: true, BackendIP: "100.64.0.2", PublicIP: "203.0.113.20"}
	far := core.Node{ID: "n_far", Ingress: true, Worker: true, BackendIP: "100.64.0.3", PublicIP: "203.0.113.30"}
	st := memstore.New()
	for _, n := range []*core.Node{&ctl, &far} {
		if err := st.System().UpsertNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	fs := &fakeSender{got: map[string][]*agentpb.ApplyRoutes{}, fail: map[string]string{}, unconf: map[string]bool{}}
	r := NewRefresher(st, fs, ingress{ctl, far}, kek{}, opts, nil)
	r.SetControl(func(n core.Node) bool { return n.ID == ctl.ID })
	push := func() (string, string) {
		t.Helper()
		if err := r.RefreshRoutes(ctx); err != nil {
			t.Fatal(err)
		}
		if err := r.Converge(ctx); err != nil {
			t.Fatal(err)
		}
		return fs.last(ctl.ID), fs.last(far.ID)
	}
	c, f := push()
	rule := "HostSNI(`agents.example.com`)"
	if !strings.Contains(c, rule) || !strings.Contains(c, "address: 127.0.0.1:7001") {
		t.Fatalf("the control node passes the name to the gRPC listener:\n%s", c)
	}
	if !strings.Contains(f, rule) || !strings.Contains(f, "address: 203.0.113.20:443") || strings.Contains(f, "127.0.0.1:7001") {
		t.Fatalf("another ingress node passes the name on to the control node, never to its own loopback:\n%s", f)
	}
	if !strings.Contains(c, "HostSNI(`mesh.example.com`)") || !strings.Contains(f, "HostSNI(`mesh.example.com`)") {
		t.Fatalf("the mesh's names are still routed:\n%s\n%s", c, f)
	}

	// The endpoint is taken off the list: the next push has no route for it.
	setHosts(nil)
	if c, f = push(); strings.Contains(c, rule) || strings.Contains(f, rule) {
		t.Fatalf("a removed name is still routed:\n%s\n%s", c, f)
	}
	// One added again without any flag-configured passthrough is enough to be passed on.
	setHosts([]string{"agents.example.com", "MESH.example.com"}) // the mesh's own name stays the mesh's
	c, f = push()
	if !strings.Contains(c, rule) || !strings.Contains(f, rule) || strings.Count(c, "HostSNI(`mesh.example.com`)") != 1 || !strings.Contains(c, "address: 127.0.0.1:8085") {
		t.Fatalf("after adding it back:\n%s\n%s", c, f)
	}
}

// The name is reserved like the panel's and the mesh's: a tenant domain with it gets no router.
func TestAgentPassthroughHostIsReserved(t *testing.T) {
	web := core.Service{ID: "svc_web", Port: 3000, Public: true}
	in := Input{
		Instances: []core.Instance{inst("i1", "svc_web", "env_p", "dep1", "127.0.0.1:32001", 100)},
		Services:  map[string]core.Service{web.ID: web},
		Domains: []core.Domain{
			{ID: "dom_agents", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "agents.example.com"},
			{ID: "dom_ok", ServiceID: "svc_web", EnvironmentID: "env_p", Hostname: "app.example.org"},
		},
		Now: now,
	}
	r, err := Render(in, Options{PanelHost: "panel.example.com", AgentPassthrough: func() []Passthrough {
		return []Passthrough{{Name: "agent-agents.example.com", Host: "agents.example.com", Backend: "127.0.0.1:7001"}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	y := string(r.YAML)
	if strings.Contains(y, "dom-dom_agents") || !strings.Contains(y, "dom-dom_ok") || !strings.Contains(y, "HostSNI(`agents.example.com`)") {
		t.Fatalf("yaml:\n%s", y)
	}
}
