package routing

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func sbxEdgeHost(ae *agentpb.ApplyEdge, host string) *agentpb.EdgeHost {
	if ae == nil {
		return nil
	}
	for _, h := range ae.GetHosts() {
		if h.GetHost() == host {
			return h
		}
	}
	return nil
}

func TestRenderSandboxPreviewProtectedAndDirect(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	in := Input{
		Now: now,
		Edge: &EdgeInput{
			PanelURL: "https://panel.example.com",
		},
		Certs: []core.Certificate{
			{ID: "crt_wild", Domains: []string{"*.acme.preview.example.com"}, CertPEM: []byte("CERT"), NotAfter: now.Add(30 * 24 * time.Hour)},
		},
		SandboxPreviewRoutes: []core.SandboxPreviewRoute{
			{
				SandboxID:   "sbx_abc12345",
				OrgID:       "org_1",
				NodeID:      "node_1",
				Hostname:    "abc12345-5173.acme.preview.example.com",
				BackendAddr: "100.64.0.2:41001",
				Protected:   true,
				TokenHash:   "deadbeef0123456789",
			},
			{
				SandboxID:   "sbx_def67890",
				OrgID:       "org_1",
				NodeID:      "node_1",
				Hostname:    "def67890-3000.acme.preview.example.com",
				BackendAddr: "100.64.0.2:41002",
				Protected:   false,
			},
			{
				// Reserved panel host must be skipped.
				SandboxID:   "sbx_evil",
				OrgID:       "org_1",
				NodeID:      "node_1",
				Hostname:    "panel.example.com",
				BackendAddr: "100.64.0.2:41003",
				Protected:   false,
			},
			{
				// Remote loopback backend on another node must be skipped when rendering for node_2.
				SandboxID:   "sbx_loop",
				OrgID:       "org_1",
				NodeID:      "node_1",
				Hostname:    "loop-8080.acme.preview.example.com",
				BackendAddr: "127.0.0.1:41004",
				Protected:   false,
			},
		},
	}

	res, err := Render(in, Options{PanelHost: "panel.example.com", NodeID: "node_2"})
	if err != nil {
		t.Fatal(err)
	}
	var parsed doc
	if err := yaml.Unmarshal(res.YAML, &parsed); err != nil {
		t.Fatal(err)
	}

	// Protected sandbox routes through EdgeService with EdgeHost entry.
	protRouter := SandboxPreviewRouterPrefix + safe("abc12345-5173.acme.preview.example.com")
	rt, ok := parsed.HTTP.Routers[protRouter]
	if !ok {
		t.Fatalf("missing protected sandbox router %q in %v", protRouter, parsed.HTTP.Routers)
	}
	if rt.Service != EdgeService || rt.TLS == nil || rt.Rule != hostRule("abc12345-5173.acme.preview.example.com") {
		t.Fatalf("unexpected protected sandbox router: %+v", rt)
	}
	if !slices.Contains(rt.EntryPoints, "websecure") || !slices.Contains(rt.Middlewares, robotsMW) {
		t.Fatalf("expected websecure and noindex middleware on protected sandbox router: %+v", rt)
	}
	eh := sbxEdgeHost(res.Edge, "abc12345-5173.acme.preview.example.com")
	if eh == nil || !eh.GetProtected() || eh.GetOrgId() != "org_1" || eh.GetEnvId() != "sbx_abc12345" || !eh.GetCacheOff() || eh.GetSandboxTokenHash() != "deadbeef0123456789" {
		t.Fatalf("unexpected EdgeHost for protected sandbox: %+v", eh)
	}
	if len(eh.GetBackends()) != 1 || eh.GetBackends()[0].GetUrl() != "http://100.64.0.2:41001" {
		t.Fatalf("unexpected EdgeHost backends: %+v", eh.GetBackends())
	}

	// Unprotected sandbox routes directly to its backend.
	pubRouter := SandboxPreviewRouterPrefix + safe("def67890-3000.acme.preview.example.com")
	pubRT, ok := parsed.HTTP.Routers[pubRouter]
	if !ok {
		t.Fatalf("missing direct sandbox router %q", pubRouter)
	}
	svc, ok := parsed.HTTP.Services[pubRT.Service]
	if !ok || svc.LoadBalancer == nil || len(svc.LoadBalancer.Servers) != 1 || svc.LoadBalancer.Servers[0].URL != "http://100.64.0.2:41002" {
		t.Fatalf("unexpected direct sandbox service %q: %+v", pubRT.Service, svc)
	}
	if !slices.Contains(res.ExpectServices, pubRT.Service) {
		t.Fatalf("direct sandbox service %q missing from ExpectServices %v", pubRT.Service, res.ExpectServices)
	}
	if sbxEdgeHost(res.Edge, "def67890-3000.acme.preview.example.com") != nil {
		t.Fatal("unprotected sandbox route must not be added to EdgeHost table")
	}

	// Reserved host and remote loopback backend must not be routed.
	if _, bad := parsed.HTTP.Routers[SandboxPreviewRouterPrefix+safe("panel.example.com")]; bad {
		t.Fatal("reserved host was routed as sandbox preview")
	}
	if _, bad := parsed.HTTP.Routers[SandboxPreviewRouterPrefix+safe("loop-8080.acme.preview.example.com")]; bad {
		t.Fatal("remote loopback sandbox backend was routed on another node")
	}

	// Wildcard cert selected for sandbox preview hosts.
	if len(res.Certs) != 1 || res.Certs[0].ID != "crt_wild" {
		t.Fatalf("expected crt_wild selected, got %+v", res.Certs)
	}

	// Same-node loopback IS reachable on node_1.
	resLocal, err := Render(in, Options{PanelHost: "panel.example.com", NodeID: "node_1"})
	if err != nil {
		t.Fatal(err)
	}
	var parsedLocal doc
	if err := yaml.Unmarshal(resLocal.YAML, &parsedLocal); err != nil {
		t.Fatal(err)
	}
	if _, ok := parsedLocal.HTTP.Routers[SandboxPreviewRouterPrefix+safe("loop-8080.acme.preview.example.com")]; !ok {
		t.Fatal("local loopback sandbox backend should be routed on its own node")
	}
}

func TestRenderSandboxPreviewNoEdgeFailsClosed(t *testing.T) {
	in := Input{
		SandboxPreviewRoutes: []core.SandboxPreviewRoute{
			{
				SandboxID:   "sbx_prot",
				OrgID:       "org_1",
				NodeID:      "node_1",
				Hostname:    "prot-5173.acme.preview.example.com",
				BackendAddr: "100.64.0.2:41010",
				Protected:   true,
			},
			{
				SandboxID:   "sbx_pub",
				OrgID:       "org_1",
				NodeID:      "node_1",
				Hostname:    "pub-5173.acme.preview.example.com",
				BackendAddr: "100.64.0.2:41011",
				Protected:   false,
			},
		},
	}

	res, err := Render(in, Options{NoEdge: true, NodeID: "node_1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Edge != nil {
		t.Fatalf("expected nil Edge table under NoEdge, got %+v", res.Edge)
	}
	y := string(res.YAML)
	if strings.Contains(y, "100.64.0.2:41010") {
		t.Fatalf("protected sandbox backend leaked into YAML under NoEdge:\n%s", y)
	}

	var parsed doc
	if err := yaml.Unmarshal(res.YAML, &parsed); err != nil {
		t.Fatal(err)
	}
	protRouter := SandboxPreviewRouterPrefix + safe("prot-5173.acme.preview.example.com")
	rt, ok := parsed.HTTP.Routers[protRouter]
	if !ok || rt.Service != panelService || len(rt.Middlewares) == 0 {
		t.Fatalf("protected sandbox did not fail closed: %+v", rt)
	}
	mw := parsed.HTTP.Middlewares[rt.Middlewares[0]]
	if mw.ReplacePath == nil || mw.ReplacePath.Path != "/_berth/error/edge-unavailable" {
		t.Fatalf("expected edge-unavailable fail-closed middleware, got %+v", mw)
	}

	// Unprotected sandbox still routes directly under NoEdge.
	pubRouter := SandboxPreviewRouterPrefix + safe("pub-5173.acme.preview.example.com")
	if _, ok := parsed.HTTP.Routers[pubRouter]; !ok {
		t.Fatal("unprotected sandbox route should still render under NoEdge")
	}
}

type fakeSbxStore struct {
	store.Store
	sys *fakeSbxSysStore
}

func (f *fakeSbxStore) System() store.SystemStore { return f.sys }

type fakeSbxSysStore struct {
	store.SystemStore
	nodes  []core.Node
	routes []core.SandboxPreviewRoute
}

func (f *fakeSbxSysStore) AllLiveInstances(context.Context) ([]core.Instance, error) { return nil, nil }
func (f *fakeSbxSysStore) ListNodes(context.Context) ([]core.Node, error)            { return f.nodes, nil }
func (f *fakeSbxSysStore) AllDomains(context.Context) ([]core.Domain, error)         { return nil, nil }
func (f *fakeSbxSysStore) Certificates(context.Context) ([]core.Certificate, error)  { return nil, nil }
func (f *fakeSbxSysStore) StatusPageCustomDomains(context.Context) ([]string, error) { return nil, nil }
func (f *fakeSbxSysStore) AllLiveStaticDeployments(context.Context) ([]core.LiveStaticDeployment, error) {
	return nil, nil
}
func (f *fakeSbxSysStore) SystemSetting(context.Context, string) ([]byte, error) {
	return nil, core.ErrNotFound
}
func (f *fakeSbxSysStore) AllActiveSandboxPreviewRoutes(context.Context) ([]core.SandboxPreviewRoute, error) {
	return f.routes, nil
}

func TestRefresherLoadsSandboxPreviewRoutes(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	st := &fakeSbxStore{
		sys: &fakeSbxSysStore{
			nodes: []core.Node{
				{ID: "n_online", Status: core.NodeOnline, LastSeen: now},
				{ID: "n_offline", Status: core.NodeOffline, LastSeen: now.Add(-time.Hour)},
			},
			routes: []core.SandboxPreviewRoute{
				{SandboxID: "sbx_1", OrgID: "org_1", NodeID: "n_online", Hostname: "s1-5173.acme.preview.example.com", BackendAddr: "100.64.0.2:41001", Protected: true},
				{SandboxID: "sbx_2", OrgID: "org_1", NodeID: "n_offline", Hostname: "s2-5173.acme.preview.example.com", BackendAddr: "100.64.0.3:41002", Protected: false},
			},
		},
	}
	ref := NewRefresher(st, nil, nil, nil, Options{PanelHost: "panel.example.com"}, nil)
	ref.now = func() time.Time { return now }

	res, err := ref.Build(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sbxEdgeHost(res.Edge, "s1-5173.acme.preview.example.com") == nil {
		t.Fatal("expected online sandbox preview route in Edge table")
	}
	if strings.Contains(string(res.YAML), "s2-5173.acme.preview.example.com") {
		t.Fatal("expected out-of-service node's sandbox preview route to be filtered out")
	}
}
