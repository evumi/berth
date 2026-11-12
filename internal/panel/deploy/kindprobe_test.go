package deploy

import (
	"slices"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// The probe follows what the instance's container was created as, never a later edit of the
// service: a kind change or a new health.command waits for the next deployment.
func TestHealthProbeSelection(t *testing.T) {
	const addr = "10.0.0.1:1"
	bgCmd := core.Service{Kind: core.ServiceBackground, Health: core.HealthCheck{Command: []string{"/check", "-q"}}}
	tests := []struct {
		name        string
		svc         core.Service
		inst        core.Instance
		probe, path string
		grpcService string
		addr        string
		probed      bool
	}{
		{name: "http path", svc: core.Service{Kind: core.ServiceHTTP, Port: 80, Health: core.HealthCheck{Path: "/healthz"}}, inst: core.Instance{BackendAddr: addr}, path: "/healthz", addr: addr, probed: true},
		{name: "legacy instance is http", svc: core.Service{Port: 80}, inst: core.Instance{BackendAddr: addr}, addr: addr, probed: true},
		{name: "no port", svc: core.Service{Kind: core.ServiceHTTP}, inst: core.Instance{}, addr: addr},
		{name: "database engine", svc: core.Service{Port: 5432, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres"}}, inst: core.Instance{BackendAddr: addr}, probe: "postgres", addr: addr, probed: true},
		{name: "grpc", svc: core.Service{Kind: core.ServiceGRPC, Port: 50051, Health: core.HealthCheck{GRPCService: "pkg.Svc"}}, inst: core.Instance{Kind: core.ServiceGRPC, GRPCService: "pkg.Svc", BackendAddr: addr}, probe: "grpc", grpcService: "pkg.Svc", addr: addr, probed: true},
		// Edited after the instance started: the running one keeps the name it was created with.
		{name: "grpc service renamed without a redeploy", svc: core.Service{Kind: core.ServiceGRPC, Port: 50051, Health: core.HealthCheck{GRPCService: "pkg.Typo"}}, inst: core.Instance{Kind: core.ServiceGRPC, GRPCService: "pkg.Svc", BackendAddr: addr}, probe: "grpc", grpcService: "pkg.Svc", addr: addr, probed: true},
		{name: "http to grpc without a redeploy probes HTTP", svc: core.Service{Kind: core.ServiceGRPC, Port: 8080}, inst: core.Instance{Kind: core.ServiceHTTP, BackendAddr: addr}, addr: addr, probed: true},
		{name: "grpc to http without a redeploy probes gRPC", svc: core.Service{Kind: core.ServiceHTTP, Port: 50051, Health: core.HealthCheck{Path: "/healthz"}}, inst: core.Instance{Kind: core.ServiceGRPC, BackendAddr: addr}, probe: "grpc", addr: addr, probed: true},
		{name: "background without command", svc: core.Service{Kind: core.ServiceBackground}, inst: core.Instance{Kind: core.ServiceBackground}, addr: addr},
		{name: "background command", svc: bgCmd, inst: core.Instance{Kind: core.ServiceBackground, Healthcheck: true}, probe: "container", probed: true},
		// health.command added after the container was created: it has no Docker check to read.
		{name: "command added without a redeploy", svc: bgCmd, inst: core.Instance{Kind: core.ServiceBackground}, addr: addr},
		{name: "http to background without a redeploy keeps probing the port", svc: bgCmd, inst: core.Instance{Kind: core.ServiceHTTP, BackendAddr: addr}, addr: addr, probed: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := HealthProbe(&tc.svc, &tc.inst, &agentpb.CheckHealth{BackendAddr: addr, Path: tc.svc.Health.Path, ContainerId: "c1"})
			if req.GetProbe() != tc.probe || req.GetPath() != tc.path || req.GetGrpcService() != tc.grpcService || req.GetBackendAddr() != tc.addr {
				t.Fatalf("request %+v", req)
			}
			if got := probed(&tc.inst); got != tc.probed {
				t.Fatalf("probed = %v", got)
			}
		})
	}
}

func TestHealthcheckSnapshot(t *testing.T) {
	svc := core.Service{Kind: core.ServiceBackground, Health: core.HealthCheck{Command: []string{"/check"}, IntervalSeconds: 2, TimeoutSeconds: 2, StartTimeoutSecs: 90}}
	var inst core.Instance
	snapshotKind(&svc, &inst)
	if inst.Kind != core.ServiceBackground || !inst.Healthcheck {
		t.Fatalf("snapshot %+v", inst)
	}
	run := &agentpb.RunContainer{}
	withHealthcheck(&svc, run)
	// Steady checks at least every 10 s; the start period matches the deploy's start timeout.
	if !slices.Equal(run.GetHealthcheckCommand(), []string{"/check"}) || run.GetHealthcheckIntervalSeconds() != 10 ||
		run.GetHealthcheckTimeoutSeconds() != 2 || run.GetHealthcheckStartPeriodSeconds() != 90 {
		t.Fatalf("healthcheck %+v", run)
	}
	var plain core.Instance
	snapshotKind(&core.Service{}, &plain)
	if plain.Kind != core.ServiceHTTP || plain.Healthcheck {
		t.Fatalf("http snapshot %+v", plain)
	}
	run = &agentpb.RunContainer{}
	withHealthcheck(&core.Service{Kind: core.ServiceHTTP, Health: core.HealthCheck{Command: []string{"x"}}}, run)
	if len(run.GetHealthcheckCommand()) != 0 {
		t.Fatal("http service got a Docker healthcheck")
	}
}
