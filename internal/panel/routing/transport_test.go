package routing

import (
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"gopkg.in/yaml.v3"
)

func TestGRPCUsesSeparateTransportWithoutShortIdleTimeout(t *testing.T) {
	ts := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	httpSvc := core.Service{ID: "svc_http", Port: 3000, Public: true, Kind: core.ServiceHTTP}
	grpcSvc := core.Service{ID: "svc_grpc", Port: 50051, Public: true, Kind: core.ServiceGRPC}
	httpInst := core.Instance{
		ID: "i_http", OrgID: "org1", ServiceID: "svc_http", EnvironmentID: "env_p",
		DeploymentID: "dep1", BackendAddr: "100.64.0.2:30001", Weight: 100, State: core.InstanceHealthy,
	}
	grpcInst := core.Instance{
		ID: "i_grpc", OrgID: "org1", ServiceID: "svc_grpc", EnvironmentID: "env_p",
		DeploymentID: "dep2", BackendAddr: "100.64.0.2:30002", Weight: 100, State: core.InstanceHealthy,
		Kind: core.ServiceGRPC,
	}

	r, err := Render(Input{
		Services:  map[string]core.Service{httpSvc.ID: httpSvc, grpcSvc.ID: grpcSvc},
		Instances: []core.Instance{httpInst, grpcInst},
		Domains: []core.Domain{
			{ID: "d_http", ServiceID: httpSvc.ID, EnvironmentID: "env_p", Hostname: "web.example.org"},
			{ID: "d_grpc", ServiceID: grpcSvc.ID, EnvironmentID: "env_p", Hostname: "rpc.example.org"},
		},
		Now: ts,
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}

	var parsed doc
	if err := yaml.Unmarshal(r.YAML, &parsed); err != nil {
		t.Fatalf("unmarshal rendered YAML: %v\n%s", err, r.YAML)
	}
	bt := parsed.HTTP.ServersTransports[tenantTransport]
	if bt.ForwardingTimeouts.DialTimeout != "3s" || bt.ForwardingTimeouts.IdleConnTimeout != "4s" {
		t.Fatalf("%s = %+v, want dialTimeout=3s idleConnTimeout=4s", tenantTransport, bt)
	}
	gt, ok := parsed.HTTP.ServersTransports[grpcTransport]
	if !ok {
		t.Fatalf("missing %s transport in:\n%s", grpcTransport, r.YAML)
	}
	if gt.ForwardingTimeouts.DialTimeout != "3s" || gt.ForwardingTimeouts.IdleConnTimeout != "" {
		t.Fatalf("%s = %+v, want dialTimeout=3s and empty idleConnTimeout", grpcTransport, gt)
	}
	if got := parsed.HTTP.Services[ServiceName("svc_http", "env_p")].LoadBalancer.ServersTransport; got != tenantTransport {
		t.Fatalf("http service transport = %q, want %q", got, tenantTransport)
	}
	if got := parsed.HTTP.Services[ServiceName("svc_grpc", "env_p")].LoadBalancer.ServersTransport; got != grpcTransport {
		t.Fatalf("grpc service transport = %q, want %q", got, grpcTransport)
	}

	// HTTP-only documents must not emit the unused gRPC transport.
	httpOnly, err := Render(Input{
		Services:  map[string]core.Service{httpSvc.ID: httpSvc},
		Instances: []core.Instance{httpInst},
		Domains:   []core.Domain{{ID: "d_http", ServiceID: httpSvc.ID, EnvironmentID: "env_p", Hostname: "web.example.org"}},
		Now:       ts,
	}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(httpOnly.YAML), grpcTransport) {
		t.Fatalf("HTTP-only document unexpectedly emitted %s:\n%s", grpcTransport, httpOnly.YAML)
	}
}
