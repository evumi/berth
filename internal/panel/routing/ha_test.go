package routing

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"gopkg.in/yaml.v3"
)

func TestMovingNodeKeepsServingUntilStopped(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org1")
	if err := os.CreateService(ctx, &core.Service{ID: "svc_web", Public: true, Port: 3000}); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{ID: "i1", ServiceID: "svc_web", EnvironmentID: "env1", NodeID: "n1", State: core.InstanceHealthy, Weight: 100, BackendAddr: "100.64.0.1:3000"}); err != nil {
		t.Fatal(err)
	}
	r := NewRefresher(st, nil, nil, nil, Options{}, nil)
	for _, tt := range []struct {
		name   string
		status core.NodeStatus
		state  core.NodeOfflineState
		want   int
	}{
		{"serving", core.NodeOnline, core.NodeInService, 1},
		{"draining", core.NodeOnline, core.NodeOfflineMoving, 1},
		{"rollback", core.NodeOnline, core.NodeOfflineFailed, 1},
		{"done", core.NodeOnline, core.NodeOfflineDone, 0},
		{"disconnected", core.NodeOffline, core.NodeInService, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := st.System().UpsertNode(ctx, &core.Node{ID: "n1", Status: tt.status}); err != nil {
				t.Fatal(err)
			}
			if err := st.System().SetNodeOffline(ctx, "n1", tt.state, "", nil); err != nil {
				t.Fatal(err)
			}
			in, err := r.input(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(in.Instances) != tt.want {
				t.Fatalf("instances=%d want=%d", len(in.Instances), tt.want)
			}
		})
	}
}

// A node whose agent stream dropped keeps its backends for the presence grace: its containers
// run on through an agent restart or a network blip. Past the grace they leave the routes, and
// a reconnect brings them back.
func TestDisconnectedNodeKeepsBackendsForTheGrace(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	os := st.Org("org1")
	if err := os.CreateService(ctx, &core.Service{ID: "svc_web", Public: true, Port: 3000}); err != nil {
		t.Fatal(err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{ID: "i1", ServiceID: "svc_web", EnvironmentID: "env1", NodeID: "n1", State: core.InstanceHealthy, Weight: 100, BackendAddr: "100.64.0.1:3000"}); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	now := started.Add(time.Hour)
	r := NewRefresher(st, nil, nil, nil, Options{}, nil)
	r.now = func() time.Time { return now }
	r.clock.Started = started
	dropped := now
	for _, tt := range []struct {
		name   string
		status core.NodeStatus
		seen   time.Time
		at     time.Time
		want   int
	}{
		{"online", core.NodeOnline, dropped, dropped, 1},
		{"dropped 30 s ago", core.NodeOffline, dropped, dropped.Add(30 * time.Second), 1},
		{"dropped 3 min ago", core.NodeOffline, dropped, dropped.Add(3 * time.Minute), 0},
		{"back", core.NodeOnline, dropped.Add(3 * time.Minute), dropped.Add(3 * time.Minute), 1},
		{"never seen", core.NodeOffline, time.Time{}, dropped, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := st.System().UpsertNode(ctx, &core.Node{ID: "n1", Status: tt.status, LastSeen: tt.seen}); err != nil {
				t.Fatal(err)
			}
			now = tt.at
			in, err := r.input(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(in.Instances) != tt.want {
				t.Fatalf("instances=%d want=%d", len(in.Instances), tt.want)
			}
		})
	}
	// The one-shot re-render for the end of the window is armed while the node is away.
	if _, ok := r.refreshAt["n1"]; !ok {
		t.Fatal("no re-render armed for the end of the reconnect window")
	}
	for _, tm := range r.refreshAt {
		tm.Stop()
	}
}

func TestRetryIsRestrictedToReads(t *testing.T) {
	r, err := Render(Input{Services: map[string]core.Service{"svc": {ID: "svc", Port: 3000, Public: true}}, Instances: []core.Instance{inst("i", "svc", "env", "dep", "100.64.0.1:3000", 100)}, Domains: []core.Domain{{ID: "dom", ServiceID: "svc", EnvironmentID: "env", Hostname: "app.example.com"}}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var d doc
	if err := yaml.Unmarshal(r.YAML, &d); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rt := range d.HTTP.Routers {
		if slices.Contains(rt.Middlewares, retryMiddleware) {
			found = true
			if !strings.Contains(rt.Rule, "Method(`GET`)") || !strings.Contains(rt.Rule, "Method(`HEAD`)") {
				t.Fatalf("write request can reach retry router: %s", rt.Rule)
			}
		}
	}
	if !found {
		t.Fatal("no read retry route")
	}
}

func TestPanelRelayReceivesAllBackendsAndChangesHash(t *testing.T) {
	opt := Options{PanelBackend: "http://127.0.0.1:7000", StandbyPanelBackends: []string{"http://100.64.0.2:7000"}, PanelRelay: true}
	a, err := Render(Input{}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if a.PanelRelay == nil || len(a.PanelRelay.Backends) != 2 || !strings.Contains(string(a.YAML), PanelRelayURLToken) {
		t.Fatalf("relay render: %+v", a.PanelRelay)
	}
	opt.StandbyPanelBackends = []string{"http://100.64.0.3:7000"}
	b, err := Render(Input{}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if a.Hash == b.Hash {
		t.Fatal("backend change did not update version hash")
	}
	opt.PanelRelay = false
	c, err := Render(Input{}, opt)
	if err != nil {
		t.Fatal(err)
	}
	if b.Hash == c.Hash || c.PanelRelay != nil || !strings.Contains(string(c.YAML), panelHealthPath) {
		t.Fatal("legacy variant missing health checks or distinct hash")
	}
}

// Without the relay the panel must never be balanced: two healthy panels are two SQLite
// writers. A standby serves only through a failover, after every backend before it.
func TestPanelWithoutRelayFailsOverInOrderNeverBalances(t *testing.T) {
	primary, s1, s2 := "http://127.0.0.1:7000", "http://100.64.0.2:7000", "http://100.64.0.3:7000"
	r, err := Render(Input{}, Options{PanelBackend: primary, StandbyPanelBackends: []string{s1, s2}})
	if err != nil {
		t.Fatal(err)
	}
	var d doc
	if err := yaml.Unmarshal(r.YAML, &d); err != nil {
		t.Fatal(err)
	}
	for name, sv := range d.HTTP.Services {
		if sv.LoadBalancer == nil {
			continue
		}
		panels := 0
		for _, srv := range sv.LoadBalancer.Servers {
			if srv.URL == primary || srv.URL == s1 || srv.URL == s2 {
				panels++
			}
		}
		if panels > 1 {
			t.Fatalf("service %s balances %d panels", name, panels)
		}
	}
	// Walk the chain from berth-panel: each failover's primary side is the next backend.
	var order []string
	name := panelService
	for {
		sv, ok := d.HTTP.Services[name]
		if !ok {
			t.Fatalf("missing service %s", name)
		}
		if sv.LoadBalancer != nil {
			order = append(order, sv.LoadBalancer.Servers[0].URL)
			break
		}
		if sv.Failover == nil {
			t.Fatalf("service %s is neither failover nor backend", name)
		}
		if name != panelService && sv.Failover.HealthCheck == nil {
			t.Fatalf("nested failover %s does not report health", name)
		}
		head := d.HTTP.Services[sv.Failover.Service]
		if head.LoadBalancer == nil || head.LoadBalancer.HealthCheck == nil {
			t.Fatalf("failover %s head %s has no health-checked backend", name, sv.Failover.Service)
		}
		order = append(order, head.LoadBalancer.Servers[0].URL)
		name = sv.Failover.Fallback
	}
	if !slices.Equal(order, []string{primary, s1, s2}) {
		t.Fatalf("failover order %v", order)
	}
}
