package publictcp

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

type fakeNodes struct {
	connected map[string]bool
	capable   map[string]bool
	proxyV2   map[string]bool
	pushed    map[string]*agentpb.ApplyPublicTCPProxy
	pushCount map[string]int
}

func (f *fakeNodes) Connected(id string) bool                      { return f.connected[id] }
func (f *fakeNodes) SupportsPublicTCPForwarder(id string) bool     { return f.capable[id] }
func (f *fakeNodes) SupportsPublicTCPProxyProtocol(id string) bool { return f.proxyV2[id] }
func (f *fakeNodes) Send(_ context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	req := cmd.GetPublicTcpProxy()
	f.pushed[nodeID] = req
	if f.pushCount != nil {
		f.pushCount[nodeID]++
	}
	st := &agentpb.PublicTCPProxyStatus{Version: req.GetVersion()}
	for _, l := range req.GetListeners() {
		st.Listeners = append(st.Listeners, &agentpb.PublicTCPProxyListenerStatus{
			Id: l.GetId(), Port: l.GetPort(), State: "serving",
		})
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PublicTcpProxy{PublicTcpProxy: st}}, nil
}

func TestManagerSyncMultiReplicaAndExtraBackends(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n_ing", Name: "ing", Status: core.NodeOnline, Ingress: true, Region: "us-east"})
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n_w1", Name: "w1", Status: core.NodeOnline, Worker: true, Region: "us-east"})
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n_w2", Name: "w2", Status: core.NodeOnline, Worker: true, Region: "eu-west"})
	_ = st.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme"}, "usr_1", &core.OrgKey{})
	os := st.Org("org_1")
	prodEnv, err := os.CreateProject(ctx, &core.Project{ID: "prj_1", Slug: "app"})
	if err != nil {
		t.Fatal(err)
	}
	_ = os.CreateEnvironment(ctx, &core.Environment{ID: "env_prev", ProjectID: "prj_1", Kind: core.EnvPreview, Name: "pr-1"})
	_ = os.CreateService(ctx, &core.Service{ID: "svc_1", ProjectID: "prj_1", Slug: "broker", Port: 1883, Replicas: 2})

	// Two forwarded TCP ports: 1883 (primary -> BackendAddr) and 8883 (extra -> ExtraBackends[8883]).
	if err := os.SetServicePublicPorts(ctx, "svc_1", []core.ServicePublicPort{
		{ID: "pp_1883", ContainerPort: 1883, Protocol: core.PublicPortTCP, HostPort: 21883, Mode: core.PublicPortForwarded, AllowCIDRs: []string{"198.51.100.0/24"}, ProxyProtocol: true, ListenerNodeID: "n_ing"},
		{ID: "pp_8883", ContainerPort: 8883, Protocol: core.PublicPortTCP, HostPort: 28883, Mode: core.PublicPortForwarded, ListenerNodeID: "n_ing"},
	}); err != nil {
		t.Fatal(err)
	}

	// Two healthy production instances (one near in us-east, one far in eu-west) + one preview + one unhealthy.
	_ = os.CreateInstance(ctx, &core.Instance{ID: "ins_1", ServiceID: "svc_1", EnvironmentID: prodEnv.ID, NodeID: "n_w1", BackendAddr: "100.64.0.10:41883", ExtraBackends: map[int]string{8883: "100.64.0.10:48883"}, State: core.InstanceHealthy, Weight: 1})
	_ = os.CreateInstance(ctx, &core.Instance{ID: "ins_2", ServiceID: "svc_1", EnvironmentID: prodEnv.ID, NodeID: "n_w2", BackendAddr: "100.64.0.20:41883", ExtraBackends: map[int]string{8883: "100.64.0.20:48883"}, State: core.InstanceHealthy, Weight: 1})
	_ = os.CreateInstance(ctx, &core.Instance{ID: "ins_prev", ServiceID: "svc_1", EnvironmentID: "env_prev", NodeID: "n_w1", BackendAddr: "100.64.0.10:49999", State: core.InstanceHealthy, Weight: 1})
	_ = os.CreateInstance(ctx, &core.Instance{ID: "ins_bad", ServiceID: "svc_1", EnvironmentID: prodEnv.ID, NodeID: "n_w1", BackendAddr: "100.64.0.10:49998", State: core.InstanceFailed, Weight: 1})

	nodes := &fakeNodes{
		connected: map[string]bool{"n_ing": true},
		capable:   map[string]bool{"n_ing": true},
		proxyV2:   map[string]bool{"n_ing": true},
		pushed:    map[string]*agentpb.ApplyPublicTCPProxy{},
	}
	mgr := New(st, nodes, Config{})
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	got := nodes.pushed["n_ing"]
	if got == nil || len(got.Listeners) != 2 {
		t.Fatalf("pushed = %+v", got)
	}
	l0 := got.Listeners[0]
	if l0.Port != 21883 || !l0.ProxyProtocol || !reflect.DeepEqual(l0.Backends, []string{"100.64.0.10:41883", "100.64.0.20:41883"}) || !reflect.DeepEqual(l0.NearBackends, []string{"100.64.0.10:41883"}) {
		t.Fatalf("listener 0 = %+v", l0)
	}
	l1 := got.Listeners[1]
	if l1.Port != 28883 || l1.ProxyProtocol || !reflect.DeepEqual(l1.Backends, []string{"100.64.0.10:48883", "100.64.0.20:48883"}) {
		t.Fatalf("listener 1 = %+v", l1)
	}

	// Removing all ports pushes an empty listener list to close listeners on n_ing.
	if err := os.SetServicePublicPorts(ctx, "svc_1", nil); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(nodes.pushed["n_ing"].Listeners) != 0 {
		t.Fatalf("expected listeners cleared, got %+v", nodes.pushed["n_ing"])
	}
}

// P0-4: Fresh Manager startup (panel restart) and NodeReconnected (offline-delete + reconnect)
// must push an empty ApplyPublicTCPProxy once to clear stale persisted listeners on the agent.
func TestManagerSyncClearsStaleOnRestartAndReconnect(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n_ing", Name: "ing", Status: core.NodeOnline, Ingress: true})

	nodes := &fakeNodes{
		connected: map[string]bool{"n_ing": true},
		capable:   map[string]bool{"n_ing": true},
		proxyV2:   map[string]bool{"n_ing": true},
		pushed:    map[string]*agentpb.ApplyPublicTCPProxy{},
		pushCount: map[string]int{},
	}
	mgr := New(st, nodes, Config{})

	// First Sync after panel restart with 0 configured ports must push an empty set once.
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if nodes.pushCount["n_ing"] != 1 || len(nodes.pushed["n_ing"].GetListeners()) != 0 {
		t.Fatalf("after restart: count=%d pushed=%+v, want 1 empty push", nodes.pushCount["n_ing"], nodes.pushed["n_ing"])
	}
	// Second Sync with no change must not re-push.
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if nodes.pushCount["n_ing"] != 1 {
		t.Fatalf("duplicate empty push: count=%d, want 1", nodes.pushCount["n_ing"])
	}

	// Simulate node disconnect + offline delete + reconnect: NodeReconnected clears m.sent -> pushes empty once again.
	mgr.NodeReconnected("n_ing")
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if nodes.pushCount["n_ing"] != 2 || len(nodes.pushed["n_ing"].GetListeners()) != 0 {
		t.Fatalf("after reconnect: count=%d pushed=%+v, want 2 empty pushes", nodes.pushCount["n_ing"], nodes.pushed["n_ing"])
	}
}

// P1-7: One listener needing proxy_protocol on an incompatible node must NOT starve other
// tenants' compatible listeners on the same node.
func TestManagerFiltersUnsupportedProxyProtocolPerListener(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n_old", Name: "old", Status: core.NodeOnline, Ingress: true, Worker: true})
	_ = st.System().CreateOrg(ctx, &core.Org{ID: "org_a", Slug: "alpha"}, "usr_a", &core.OrgKey{})
	_ = st.System().CreateOrg(ctx, &core.Org{ID: "org_b", Slug: "bravo"}, "usr_b", &core.OrgKey{})

	osA, osB := st.Org("org_a"), st.Org("org_b")
	prodA, _ := osA.CreateProject(ctx, &core.Project{ID: "prj_a", Slug: "a"})
	prodB, _ := osB.CreateProject(ctx, &core.Project{ID: "prj_b", Slug: "b"})
	_ = osA.CreateService(ctx, &core.Service{ID: "svc_a", ProjectID: "prj_a", Slug: "sa", Port: 1883, Replicas: 1})
	_ = osB.CreateService(ctx, &core.Service{ID: "svc_b", ProjectID: "prj_b", Slug: "sb", Port: 1883, Replicas: 1})
	_ = osA.CreateInstance(ctx, &core.Instance{ID: "ins_a", ServiceID: "svc_a", EnvironmentID: prodA.ID, NodeID: "n_old", BackendAddr: "100.64.0.1:41001", State: core.InstanceHealthy, Weight: 1})
	_ = osB.CreateInstance(ctx, &core.Instance{ID: "ins_b", ServiceID: "svc_b", EnvironmentID: prodB.ID, NodeID: "n_old", BackendAddr: "100.64.0.1:41002", State: core.InstanceHealthy, Weight: 1})

	_ = osA.SetServicePublicPorts(ctx, "svc_a", []core.ServicePublicPort{
		{ID: "pp_plain", ContainerPort: 1883, Protocol: core.PublicPortTCP, HostPort: 22001, Mode: core.PublicPortForwarded, ProxyProtocol: false, ListenerNodeID: "n_old"},
	})
	_ = osB.SetServicePublicPorts(ctx, "svc_b", []core.ServicePublicPort{
		{ID: "pp_v2", ContainerPort: 1883, Protocol: core.PublicPortTCP, HostPort: 22002, Mode: core.PublicPortForwarded, ProxyProtocol: true, ListenerNodeID: "n_old"},
	})

	nodes := &fakeNodes{
		connected: map[string]bool{"n_old": true},
		capable:   map[string]bool{"n_old": true},
		proxyV2:   map[string]bool{"n_old": false}, // no PROXY v2 support
		pushed:    map[string]*agentpb.ApplyPublicTCPProxy{},
	}
	mgr := New(st, nodes, Config{})
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	got := nodes.pushed["n_old"]
	if got == nil || len(got.Listeners) != 1 || got.Listeners[0].GetId() != "pp_plain" {
		t.Fatalf("pushed = %+v, want only pp_plain", got)
	}
	states := mgr.States()
	if states["pp_plain"].State != "serving" {
		t.Fatalf("pp_plain state = %+v, want serving", states["pp_plain"])
	}
	if states["pp_v2"].State != "unsupported" || states["pp_v2"].Reason != "proxy_protocol_unsupported" {
		t.Fatalf("pp_v2 state = %+v, want unsupported/proxy_protocol_unsupported", states["pp_v2"])
	}
}

// P1-2 & P2-18: Background service primary port change must not misroute to old BackendAddr,
// ExtraBackends takes precedence over stale BackendAddr, and Deleting services are closed.
func TestManagerPrimaryPortGuardAndDeletingClosed(t *testing.T) {
	ctx := context.Background()
	st := memstore.New()
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "n1", Name: "n1", Status: core.NodeOnline, Ingress: true, Worker: true})
	_ = st.System().CreateOrg(ctx, &core.Org{ID: "org_1", Slug: "acme"}, "usr_1", &core.OrgKey{})
	os := st.Org("org_1")
	prod, _ := os.CreateProject(ctx, &core.Project{ID: "prj_1", Slug: "app"})
	_ = os.CreateService(ctx, &core.Service{ID: "svc_bg", ProjectID: "prj_1", Slug: "bg", Kind: core.ServiceBackground, Port: 0, Replicas: 1})

	// Old container created at T1 had primary=1883 (BackendAddr :41883) and extra=8883 (ExtraBackends[8883] :48883).
	t1 := time.Now().Add(-time.Minute)
	_ = os.CreateInstance(ctx, &core.Instance{
		ID: "ins_old", ServiceID: "svc_bg", EnvironmentID: prod.ID, NodeID: "n1",
		BackendAddr: "100.64.0.1:41883", ExtraBackends: map[int]string{8883: "100.64.0.1:48883"},
		State: core.InstanceHealthy, Weight: 1, CreatedAt: t1,
	})

	// Case 1: User replaced 1883 with brand-new 1885 (CreatedAt > ins_old.CreatedAt) and kept 8883.
	t2 := time.Now()
	_ = os.SetServicePublicPorts(ctx, "svc_bg", []core.ServicePublicPort{
		{ID: "pp_new", ContainerPort: 1885, Protocol: core.PublicPortTCP, HostPort: 21885, Mode: core.PublicPortForwarded, ListenerNodeID: "n1", CreatedAt: t2},
		{ID: "pp_8883", ContainerPort: 8883, Protocol: core.PublicPortTCP, HostPort: 28883, Mode: core.PublicPortForwarded, ListenerNodeID: "n1", CreatedAt: t1.Add(-time.Second)},
	})
	nodes := &fakeNodes{
		connected: map[string]bool{"n1": true},
		capable:   map[string]bool{"n1": true},
		proxyV2:   map[string]bool{"n1": true},
		pushed:    map[string]*agentpb.ApplyPublicTCPProxy{},
	}
	mgr := New(st, nodes, Config{})
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	byID := map[string]*agentpb.PublicTCPProxyListener{}
	for _, l := range nodes.pushed["n1"].GetListeners() {
		byID[l.GetId()] = l
	}
	// pp_new (1885) MUST NOT misroute to ins_old's BackendAddr (:41883)!
	if len(byID["pp_new"].GetBackends()) != 0 {
		t.Fatalf("pp_new misrouted to old BackendAddr: %v", byID["pp_new"].GetBackends())
	}
	// pp_8883 STILL routes to its true ExtraBackends[8883] (:48883).
	if !reflect.DeepEqual(byID["pp_8883"].GetBackends(), []string{"100.64.0.1:48883"}) {
		t.Fatalf("pp_8883 backends = %v, want [100.64.0.1:48883]", byID["pp_8883"].GetBackends())
	}

	// Case 2: Dropping 1885 so 8883 becomes primary -> still routes to ExtraBackends[8883], NOT BackendAddr :41883!
	_ = os.SetServicePublicPorts(ctx, "svc_bg", []core.ServicePublicPort{
		{ID: "pp_8883", ContainerPort: 8883, Protocol: core.PublicPortTCP, HostPort: 28883, Mode: core.PublicPortForwarded, ListenerNodeID: "n1", CreatedAt: t1.Add(-time.Second)},
	})
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := nodes.pushed["n1"].GetListeners()[0].GetBackends(); !reflect.DeepEqual(got, []string{"100.64.0.1:48883"}) {
		t.Fatalf("promoted 8883 backends = %v, want [100.64.0.1:48883] (not stale BackendAddr)", got)
	}

	// Case 3 (P2-18): Marking service Deleting closes the listener with 0 backends.
	_ = os.MarkServiceDeleting(ctx, "svc_bg")
	if err := mgr.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	l := nodes.pushed["n1"].GetListeners()[0]
	if !l.GetClosed() || len(l.GetBackends()) != 0 {
		t.Fatalf("deleting service listener = %+v, want Closed=true and 0 backends", l)
	}
}
