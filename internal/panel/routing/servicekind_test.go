package routing

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestRenderServiceKinds(t *testing.T) {
	type want struct {
		url         string // first server URL; "" = no Traefik service
		hcMode      string
		middlewares []string // of the domain router; nil = no router
		readRouter  bool
		edge        bool // the host is in the edge table
	}
	tests := []struct {
		name string
		svc  core.Service
		// running is the kind the instance was created as; "": the service's kind.
		running core.ServiceKind
		edge    *EdgeHost // the domain's edge settings, nil: not on the edge
		want    want
	}{
		{
			name: "http direct",
			svc:  core.Service{Kind: core.ServiceHTTP, Port: 8080, Public: true, Health: core.HealthCheck{Path: "/healthz"}},
			want: want{url: "http://10.0.0.1:32001", middlewares: []string{errorsMiddleware, "berth-hdr-svc_k-env_p", compressMiddleware}, readRouter: true},
		},
		{
			name: "unset kind is http",
			svc:  core.Service{Port: 8080, Public: true},
			want: want{url: "http://10.0.0.1:32001", middlewares: []string{errorsMiddleware, "berth-hdr-svc_k-env_p", compressMiddleware}, readRouter: true},
		},
		{
			name: "http on the edge",
			svc:  core.Service{Kind: core.ServiceHTTP, Port: 8080, Public: true},
			edge: &EdgeHost{Toolbar: true},
			want: want{middlewares: []string{compressMiddleware, restartMiddleware}, edge: true},
		},
		{
			name: "grpc direct",
			svc:  core.Service{Kind: core.ServiceGRPC, Port: 50051, Public: true},
			want: want{url: "h2c://10.0.0.1:32001", hcMode: "grpc", middlewares: []string{"berth-hdr-svc_k-env_p"}},
		},
		{
			name: "grpc bypasses an open edge host",
			svc:  core.Service{Kind: core.ServiceGRPC, Port: 50051, Public: true},
			edge: &EdgeHost{Toolbar: true, Analytics: &core.AnalyticsProfile{}},
			want: want{url: "h2c://10.0.0.1:32001", hcMode: "grpc", middlewares: []string{"berth-hdr-svc_k-env_p"}},
		},
		{
			name: "grpc on a protected host fails closed",
			svc:  core.Service{Kind: core.ServiceGRPC, Port: 50051, Public: true},
			edge: &EdgeHost{Protected: true},
			want: want{url: "h2c://10.0.0.1:32001", hcMode: "grpc", middlewares: []string{"berth-page-edge-unavailable", compressMiddleware}},
		},
		{
			// Edited to grpc, still running the HTTP/1.1 containers: routing stays HTTP until a
			// deployment replaces them.
			name:    "http to grpc without a redeploy",
			svc:     core.Service{Kind: core.ServiceGRPC, Port: 8080, Public: true},
			running: core.ServiceHTTP,
			want:    want{url: "http://10.0.0.1:32001", middlewares: []string{errorsMiddleware, "berth-hdr-svc_k-env_p", compressMiddleware}, readRouter: true},
		},
		{
			name:    "grpc to http without a redeploy",
			svc:     core.Service{Kind: core.ServiceHTTP, Port: 50051, Public: true, Health: core.HealthCheck{Path: "/healthz"}},
			running: core.ServiceGRPC,
			want:    want{url: "h2c://10.0.0.1:32001", hcMode: "grpc", middlewares: []string{"berth-hdr-svc_k-env_p"}},
		},
		{
			name: "grpc behind a blocking WAF fails closed",
			svc:  core.Service{Kind: core.ServiceGRPC, Port: 50051, Public: true},
			edge: &EdgeHost{WAF: &core.WAFProfile{Block: true}},
			want: want{url: "h2c://10.0.0.1:32001", hcMode: "grpc", middlewares: []string{"berth-page-edge-unavailable", compressMiddleware}},
		},
		{
			name: "grpc with a fail-open script fails closed",
			svc:  core.Service{Kind: core.ServiceGRPC, Port: 50051, Public: true},
			edge: &EdgeHost{Script: &core.ScriptProfile{VersionID: "v1"}},
			want: want{url: "h2c://10.0.0.1:32001", hcMode: "grpc", middlewares: []string{"berth-page-edge-unavailable", compressMiddleware}},
		},
		{
			name: "grpc with a log-only WAF is routed",
			svc:  core.Service{Kind: core.ServiceGRPC, Port: 50051, Public: true},
			edge: &EdgeHost{WAF: &core.WAFProfile{}},
			want: want{url: "h2c://10.0.0.1:32001", hcMode: "grpc", middlewares: []string{"berth-hdr-svc_k-env_p"}},
		},
		{
			name: "grpc with the browser check by visitor is routed",
			svc:  core.Service{Kind: core.ServiceGRPC, Port: 50051, Public: true},
			edge: &EdgeHost{AttackMode: &core.AttackModeProfile{Adaptive: core.AttackModeAdaptiveOn, V2: true}},
			want: want{url: "h2c://10.0.0.1:32001", hcMode: "grpc", middlewares: []string{"berth-hdr-svc_k-env_p"}},
		},
		{
			name: "grpc with the browser check for everyone fails closed",
			svc:  core.Service{Kind: core.ServiceGRPC, Port: 50051, Public: true},
			edge: &EdgeHost{AttackMode: &core.AttackModeProfile{Enabled: true, Adaptive: core.AttackModeAdaptiveOn, V2: true}},
			want: want{url: "h2c://10.0.0.1:32001", hcMode: "grpc", middlewares: []string{"berth-page-edge-unavailable", compressMiddleware}},
		},
		{
			name: "background has no route",
			svc:  core.Service{Kind: core.ServiceBackground},
			want: want{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.svc.ID = "svc_k"
			addr := "10.0.0.1:32001"
			if tc.svc.Port == 0 {
				addr = ""
			}
			i := inst("i1", "svc_k", "env_p", "d1", addr, 100)
			i.Kind = tc.running
			if i.Kind == "" {
				i.Kind = tc.svc.Kind
			}
			in := Input{
				Now:       now,
				Instances: []core.Instance{i},
				Services:  map[string]core.Service{"svc_k": tc.svc},
				Domains:   []core.Domain{{ID: "dom_k", OrgID: "org1", ServiceID: "svc_k", EnvironmentID: "env_p", Hostname: "k.example.org"}},
			}
			if tc.edge != nil {
				in.Edge = &EdgeInput{Hosts: map[string]EdgeHost{"dom_k": *tc.edge}}
				if tc.edge.Deployment == nil {
					h := in.Edge.Hosts["dom_k"]
					h.Deployment = &agentpb.EdgeDeployment{EnvName: "production"}
					in.Edge.Hosts["dom_k"] = h
				}
			}
			r, err := Render(in, Options{})
			if err != nil {
				t.Fatal(err)
			}
			var d doc
			if err := yaml.Unmarshal(r.YAML, &d); err != nil {
				t.Fatal(err)
			}
			sv, hasSvc := d.HTTP.Services[ServiceName("svc_k", "env_p")]
			switch {
			case tc.want.url == "" && hasSvc:
				t.Fatalf("unexpected Traefik service %+v", sv)
			case tc.want.url != "" && (!hasSvc || sv.LoadBalancer == nil || len(sv.LoadBalancer.Servers) != 1 || sv.LoadBalancer.Servers[0].URL != tc.want.url):
				t.Fatalf("service %+v, want url %s", sv, tc.want.url)
			}
			if hasSvc && tc.want.url != "" {
				hc := sv.LoadBalancer.HealthCheck
				if got := ""; hc != nil {
					got = hc.Mode
					if got != tc.want.hcMode {
						t.Fatalf("health check mode %q, want %q", got, tc.want.hcMode)
					}
				} else if tc.want.hcMode != "" {
					t.Fatalf("no health check, want mode %q", tc.want.hcMode)
				}
			}
			rt, hasRouter := d.HTTP.Routers[DomainRouterPrefix+"dom_k"]
			if tc.want.middlewares == nil {
				if hasRouter {
					t.Fatalf("unexpected router %+v", rt)
				}
			} else if !hasRouter || !slices.Equal(rt.Middlewares, tc.want.middlewares) {
				t.Fatalf("router %+v, want middlewares %v", rt, tc.want.middlewares)
			}
			if tc.edge != nil && tc.edge.guarded() && tc.svc.Kind == core.ServiceGRPC && rt.Service == ServiceName("svc_k", "env_p") {
				t.Fatal("a guarded gRPC host must never route to the app without the edge")
			}
			if _, ok := d.HTTP.Routers[DomainRouterPrefix+"dom_k-read"]; ok != tc.want.readRouter {
				t.Fatalf("read router present=%v, want %v", ok, tc.want.readRouter)
			}
			inEdge := r.Edge != nil && slices.ContainsFunc(r.Edge.GetHosts(), func(h *agentpb.EdgeHost) bool { return h.GetHost() == "k.example.org" })
			if inEdge != tc.want.edge {
				t.Fatalf("edge table has host=%v, want %v", inEdge, tc.want.edge)
			}
		})
	}
}

// A rollout from http to grpc: old HTTP/1.1 and new h2c instances of one weight are separate
// pools with their own scheme and health check, weighted per instance.
func TestRenderMixedKindRollout(t *testing.T) {
	svc := core.Service{ID: "svc_k", Kind: core.ServiceGRPC, Port: 50051, Public: true}
	old1, old2, neu := inst("i1", "svc_k", "env_p", "d1", "10.0.0.1:1", 100), inst("i2", "svc_k", "env_p", "d1", "10.0.0.1:2", 100), inst("i3", "svc_k", "env_p", "d2", "10.0.0.1:3", 100)
	old1.Kind, old2.Kind, neu.Kind = core.ServiceHTTP, core.ServiceHTTP, core.ServiceGRPC
	r, err := Render(Input{Now: now, Instances: []core.Instance{old1, old2, neu}, Services: map[string]core.Service{"svc_k": svc},
		Domains: []core.Domain{{ID: "dom_k", OrgID: "org1", ServiceID: "svc_k", EnvironmentID: "env_p", Hostname: "k.example.org"}}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var d doc
	if err := yaml.Unmarshal(r.YAML, &d); err != nil {
		t.Fatal(err)
	}
	name := ServiceName("svc_k", "env_p")
	w := d.HTTP.Services[name].Weighted
	if w == nil || len(w.Services) != 2 || w.Services[0].Name != name+"-w100" || w.Services[0].Weight != 200 || w.Services[1].Name != name+"-w100-h2c" || w.Services[1].Weight != 100 {
		t.Fatalf("weighted %+v", w)
	}
	h2c := d.HTTP.Services[name+"-w100-h2c"].LoadBalancer
	if h2c.Servers[0].URL != "h2c://10.0.0.1:3" || h2c.HealthCheck == nil || h2c.HealthCheck.Mode != "grpc" {
		t.Fatalf("h2c pool %+v", h2c)
	}
	if plain := d.HTTP.Services[name+"-w100"].LoadBalancer; plain.Servers[0].URL != "http://10.0.0.1:1" || plain.HealthCheck != nil {
		t.Fatalf("http pool %+v", plain)
	}
	if rt := d.HTTP.Routers[DomainRouterPrefix+"dom_k"]; !slices.Equal(rt.Middlewares, []string{"berth-hdr-svc_k-env_p"}) {
		t.Fatalf("router %+v", rt)
	}
}
