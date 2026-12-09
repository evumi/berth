package routing

import (
	"encoding/json"
	"gopkg.in/yaml.v3"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// edgeInput: a protected preview with a canary split, a sleeping protected preview, a
// production custom domain with the toolbar only, and another production service that stays
// a direct Traefik route.
func edgeInput() Input {
	web := core.Service{ID: "svc_web", Port: 3000, Public: true, Health: core.HealthCheck{Path: "/healthz"}}
	api := core.Service{ID: "svc_api", Port: 8080, Public: true}
	return Input{
		Now: now,
		Instances: []core.Instance{
			inst("i1", "svc_web", "env_pr1", "d1", "10.0.0.1:32001", 90),
			inst("i2", "svc_web", "env_pr1", "d2", "10.0.0.2:32002", 10),
			inst("i3", "svc_web", "env_prod", "d3", "10.0.0.3:32003", 100),
			inst("i4", "svc_api", "env_prod", "d4", "10.0.0.4:32004", 100),
		},
		Services: map[string]core.Service{web.ID: web, api.ID: api},
		Domains: []core.Domain{
			{ID: "dom_pr1", OrgID: "org1", ServiceID: "svc_web", EnvironmentID: "env_pr1", Hostname: "web-pr-1.acme.preview.example.com", Generated: true},
			{ID: "dom_pr2", OrgID: "org1", ServiceID: "svc_web", EnvironmentID: "env_pr2", Hostname: "web-pr-2.acme.preview.example.com", Generated: true},
			{ID: "dom_shop", OrgID: "org1", ServiceID: "svc_web", EnvironmentID: "env_prod", Hostname: "shop.example.org"},
			{ID: "dom_api", OrgID: "org1", ServiceID: "svc_api", EnvironmentID: "env_prod", Hostname: "api.example.org"},
		},
		Sleeping: map[string]bool{"env_pr2": true},
		Edge: &EdgeInput{
			PanelURL:   "https://berth.example.com/",
			PublicKeys: [][]byte{[]byte("0123456789abcdef0123456789abcdef")},
			Revoked:    []string{"shr_b", "shr_a"},
			Hosts: map[string]EdgeHost{
				"dom_pr1":  {Protected: true, Toolbar: true, Deployment: &agentpb.EdgeDeployment{EnvName: "pr-1", EnvKind: "preview", Status: "live"}},
				"dom_pr2":  {Protected: true, Toolbar: true, Deployment: &agentpb.EdgeDeployment{EnvName: "pr-2", EnvKind: "preview"}},
				"dom_shop": {Toolbar: true, Deployment: &agentpb.EdgeDeployment{EnvName: "production", EnvKind: "production"}},
			},
		},
	}
}

func TestRenderEdgeGolden(t *testing.T) {
	r, err := Render(edgeInput(), Options{PanelHost: "panel.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "edge", r.YAML)
	// encoding/json, not prototext/protojson: those randomize whitespace on purpose.
	table, err := json.MarshalIndent(r.Edge, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "edge-table", append(table, '\n'))
	if strings.Contains(string(r.YAML), "10.0.0.1:32001") {
		t.Fatal("edge-only backends leaked into the Traefik document")
	}
	want := configMarkerPrefix + r.Hash + ",berth-edge,svc-svc_api-env_prod"
	if got := strings.Join(r.ExpectServices, ","); got != want {
		t.Fatalf("expect services = %s, want %s", got, want)
	}
}

func TestRenderEdgeVariants(t *testing.T) {
	in := edgeInput()
	local, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	remote, err := Render(in, Options{PanelBackend: "http://100.64.0.1:7000"})
	if err != nil {
		t.Fatal(err)
	}
	if local.Hash == remote.Hash {
		t.Fatal("variants with different wake backends hash the same")
	}
	wake := func(r *Rendered) string {
		for _, h := range r.Edge.GetHosts() {
			if h.GetWake() {
				return h.GetBackends()[0].GetUrl()
			}
		}
		return ""
	}
	if wake(local) != "http://127.0.0.1:7000" || wake(remote) != "http://100.64.0.1:7000" {
		t.Fatalf("wake backends %q %q", wake(local), wake(remote))
	}
	// Changing only metadata changes the hash (so a new version reaches the edges).
	in2 := edgeInput()
	in2.Edge.Hosts["dom_pr1"] = EdgeHost{Protected: true, Toolbar: true, Deployment: &agentpb.EdgeDeployment{EnvName: "pr-1", Status: "building"}}
	r2, err := Render(in2, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if r2.Hash == local.Hash {
		t.Fatal("edge metadata is not part of the hash")
	}
	// Without an edge input nothing changes compared to before.
	in3 := edgeInput()
	in3.Edge = nil
	r3, err := Render(in3, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if r3.Edge != nil || strings.Contains(string(r3.YAML), EdgeService) {
		t.Fatal("edge rendered without an edge input")
	}
}

func TestPublicBucketDomainAlwaysUsesReadProxy(t *testing.T) {
	in := edgeInput()
	in.Domains = append(in.Domains, core.Domain{ID: "dom_bucket", OrgID: "org1", ServiceID: "svc_api", EnvironmentID: "env_prod", Hostname: "assets.example.com", StorageBucket: "uploads"})
	for _, noEdge := range []bool{false, true} {
		out, err := Render(in, Options{NoEdge: noEdge, PanelBackend: "http://100.64.0.1:7000"})
		if err != nil {
			t.Fatal(err)
		}
		var parsed struct {
			HTTP struct {
				Routers map[string]struct {
					Service string `yaml:"service"`
				} `yaml:"routers"`
			} `yaml:"http"`
		}
		if err := yaml.Unmarshal(out.YAML, &parsed); err != nil {
			t.Fatal(err)
		}
		if got := parsed.HTTP.Routers[DomainRouterPrefix+"dom_bucket"].Service; got != panelService {
			t.Fatalf("bucket bypasses safe proxy, noEdge=%v: %s", noEdge, got)
		}
	}
}

func TestStorageEndpointCanAttachPrivateServiceWithoutExposingAppDomains(t *testing.T) {
	in := Input{Services: map[string]core.Service{"storage": {ID: "storage", Public: false, Port: 9000}}, Instances: []core.Instance{inst("i", "storage", "env", "dep", "127.0.0.1:32000", 100)}, Domains: []core.Domain{
		{ID: "s3", ServiceID: "storage", EnvironmentID: "env", Hostname: "s3.example.com", StorageEndpoint: true},
		{ID: "app", ServiceID: "storage", EnvironmentID: "env", Hostname: "private.example.com"},
	}}
	out, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		HTTP struct {
			Routers map[string]struct {
				Service string `yaml:"service"`
			} `yaml:"routers"`
		} `yaml:"http"`
	}
	if err := yaml.Unmarshal(out.YAML, &parsed); err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed.HTTP.Routers[DomainRouterPrefix+"s3"]; !ok {
		t.Fatal("dedicated storage endpoint missing")
	}
	if _, ok := parsed.HTTP.Routers[DomainRouterPrefix+"app"]; ok {
		t.Fatal("private application hostname became public")
	}
}

// The edge's active check gets the service's health timeout, as Traefik's does (healthFor):
// a service that allows its check 10 s must not be judged in a fixed 2 s on edge hosts.
func TestRenderEdgeHealthTimeout(t *testing.T) {
	in := edgeInput()
	web := in.Services["svc_web"]
	web.Health.TimeoutSeconds = 10
	in.Services["svc_web"] = web
	api := in.Services["svc_api"] // no health path: no active check, so no timeout either
	api.Health.TimeoutSeconds = 7
	in.Services["svc_api"] = api
	r, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int32{}
	for _, h := range r.Edge.Hosts {
		if h.Wake {
			continue
		}
		got[h.Host] = h.HealthTimeoutSeconds
		if (h.HealthPath == "") != (h.HealthTimeoutSeconds == 0) {
			t.Errorf("%s: path %q with timeout %d", h.Host, h.HealthPath, h.HealthTimeoutSeconds)
		}
	}
	if got["shop.example.org"] != 10 || got["web-pr-1.acme.preview.example.com"] != 10 || got["api.example.org"] != 0 {
		t.Fatalf("timeouts %v", got)
	}
}

// Health checks (Traefik's and the edge's) send the service's public hostname as Host, the
// same one the agent's probe uses, so an app that validates Host keeps its backends.
func TestRenderHealthCheckHost(t *testing.T) {
	in := edgeInput()
	r, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, h := range r.Edge.Hosts {
		if !h.Wake {
			got[h.Host] = h.HealthHost
		}
	}
	if got["shop.example.org"] != "shop.example.org" || got["web-pr-1.acme.preview.example.com"] != "web-pr-1.acme.preview.example.com" || got["api.example.org"] != "" {
		t.Fatalf("edge health hosts %v", got)
	}

	// Traefik's check: the production web service has a custom domain, the preview one a generated host.
	in = edgeInput()
	in.Edge = nil
	for _, env := range []string{"env_prod", "env_pr1"} {
		want := map[string]string{"env_prod": "shop.example.org", "env_pr1": "web-pr-1.acme.preview.example.com"}[env]
		out, err := Render(in, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(out.YAML), "hostname: "+want+"\n") {
			t.Errorf("%s: traefik health check lacks hostname %s:\n%s", env, want, out.YAML)
		}
	}
	if strings.Contains(string(mustRender(t, in).YAML), "hostname: api.example.org") {
		t.Errorf("a service without a health path has no check, so no hostname")
	}

	// A wildcard domain is no Host a request carries: no hostname.
	in.Domains = []core.Domain{{ID: "dom_w", OrgID: "org1", ServiceID: "svc_web", EnvironmentID: "env_prod", Hostname: "*.example.org"}}
	if strings.Contains(string(mustRender(t, in).YAML), "hostname:") {
		t.Error("wildcard domain became a health check hostname")
	}

	// Uppercase custom domain is lowercased before validation and emitted in lowercase.
	in.Domains = []core.Domain{{ID: "dom_up", OrgID: "org1", ServiceID: "svc_web", EnvironmentID: "env_prod", Hostname: "Shop.Example.ORG"}}
	if !strings.Contains(string(mustRender(t, in).YAML), "hostname: shop.example.org\n") {
		t.Fatalf("uppercase domain not lowercased in health check:\n%s", mustRender(t, in).YAML)
	}

	// Adding a new custom domain AFTER live instances started keeps probing the older concrete
	// domain until the service redeploys, avoiding an immediate Traefik 503 outage.
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	in = edgeInput()
	in.Edge = nil
	for idx := range in.Instances {
		in.Instances[idx].CreatedAt = t0.Add(10 * time.Minute)
	}
	in.Domains = []core.Domain{
		{ID: "dom_gen", OrgID: "org1", ServiceID: "svc_web", EnvironmentID: "env_prod", Hostname: "web.apps.example.com", Generated: true, CreatedAt: t0},
		{ID: "dom_new", OrgID: "org1", ServiceID: "svc_web", EnvironmentID: "env_prod", Hostname: "brandnew.example.org", CreatedAt: t0.Add(20 * time.Minute)},
	}
	beforeRedeploy := string(mustRender(t, in).YAML)
	if !strings.Contains(beforeRedeploy, "hostname: web.apps.example.com\n") || strings.Contains(beforeRedeploy, "hostname: brandnew.example.org\n") {
		t.Fatalf("expected older concrete domain before redeploy:\n%s", beforeRedeploy)
	}
	// After redeploy, live instances are newer than the new custom domain, so Traefik switches to it.
	for idx := range in.Instances {
		in.Instances[idx].CreatedAt = t0.Add(30 * time.Minute)
	}
	afterRedeploy := string(mustRender(t, in).YAML)
	if !strings.Contains(afterRedeploy, "hostname: brandnew.example.org\n") {
		t.Fatalf("expected new custom domain after redeploy:\n%s", afterRedeploy)
	}

	// gRPC health checks omit followRedirects in YAML while HTTP checks keep followRedirects: false.
	grpcIn := Input{
		Now:       now,
		Instances: []core.Instance{{ID: "i1", ServiceID: "svc_g", EnvironmentID: "env_prod", DeploymentID: "d1", State: core.InstanceHealthy, Weight: 100, BackendAddr: "10.0.0.1:50051", Kind: core.ServiceGRPC}},
		Services:  map[string]core.Service{"svc_g": {ID: "svc_g", Kind: core.ServiceGRPC, Port: 50051, Public: true}},
		Domains:   []core.Domain{{ID: "dom_g", OrgID: "org1", ServiceID: "svc_g", EnvironmentID: "env_prod", Hostname: "grpc.example.org"}},
	}
	grpcYAML := string(mustRender(t, grpcIn).YAML)
	if strings.Contains(grpcYAML, "followRedirects") {
		t.Fatalf("gRPC health check unexpectedly emitted followRedirects:\n%s", grpcYAML)
	}
}

func mustRender(t *testing.T, in Input) *Rendered {
	t.Helper()
	r, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
