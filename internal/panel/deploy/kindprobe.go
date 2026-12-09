package deploy

import (
	"context"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// Probe names the agent understands for the service kinds (internal/agent/health).
const (
	probeGRPC      = "grpc"
	probeContainer = "container"
)

// minHealthcheckInterval is the slowest steady cadence of a Docker health command: it execs in
// every replica forever, which is not free under gVisor. Start-up checks run every second.
const minHealthcheckInterval = 10

// HealthProbe fills the probe fields of a CheckHealth for an instance of svc. The kind and the
// container health check are the instance's own (what its container was created with), never
// the service row's: a kind or health.command edit takes effect with the next deployment.
// grpc: grpc.health.v1; a Berth health check: Docker's health status; a database: its engine
// probe; anything else: path or TCP.
func HealthProbe(svc *core.Service, inst *core.Instance, req *agentpb.CheckHealth) *agentpb.CheckHealth {
	switch {
	case inst.Healthcheck:
		req.Probe, req.Path, req.BackendAddr = probeContainer, "", ""
	case inst.ServiceKind() == core.ServiceGRPC:
		req.Probe, req.GrpcService, req.Path = probeGRPC, inst.GRPCService, ""
	case inst.ServiceKind() == core.ServiceBackground:
		// Without health.command: if a TCP public port populated BackendAddr, TCP dial probe it
		// (clear HTTP Path so agent health checker performs TCP connect). Otherwise probed() is false.
		req.Probe, req.Path = "", ""
	case inst.Member == databases.ProxyMember && svc != nil && svc.Source.DatabaseKind == "postgres":
		// PgBouncer does not know the engine probe's login user and logs "no such user" for
		// every check: a TCP connect is all the pooler can answer.
		req.Probe, req.Path = "", ""
	default:
		req.Probe, req.ProbePasswordEnv = databases.HealthProbe(svc)
	}
	return req
}

// probed reports whether an instance is health checked at all: a published TCP port (including a
// background service's first TCP public port), or a Berth health check command. UDP-only and
// non-networked background services without health.command are healthy while their container runs.
func probed(inst *core.Instance) bool {
	return inst.Healthcheck || inst.BackendAddr != ""
}

// containerChecked reports a background service whose liveness is its own health command.
func containerChecked(svc *core.Service) bool {
	return svc.Kind == core.ServiceBackground && len(svc.Health.Command) > 0
}

// snapshotKind records on a new instance what its container is created as.
func snapshotKind(svc *core.Service, inst *core.Instance) {
	inst.Kind = svc.Kind
	if inst.Kind == "" {
		inst.Kind = core.ServiceHTTP
	}
	inst.Healthcheck = containerChecked(svc)
	if inst.Kind == core.ServiceGRPC {
		inst.GRPCService = svc.Health.GRPCService
	}
}

// withHealthcheck sets the container's Docker HEALTHCHECK (exec form) of a background service.
func withHealthcheck(svc *core.Service, req *agentpb.RunContainer) {
	if !containerChecked(svc) {
		return
	}
	req.HealthcheckCommand = append([]string(nil), svc.Health.Command...)
	req.HealthcheckIntervalSeconds = int32(max(svc.Health.IntervalSeconds, minHealthcheckInterval))
	req.HealthcheckTimeoutSeconds = int32(max(svc.Health.TimeoutSeconds, 1))
	// Failures in the start period do not count against Docker's retries; the deploy waits
	// start_timeout_seconds for "healthy", so the two windows match.
	req.HealthcheckStartPeriodSeconds = int32(max(svc.Health.StartTimeoutSecs, 1))
}

// WithProbeHost sets the Host header of an HTTP probe to the service's public hostname in the
// environment (the host of BERTH_PUBLIC_URL), so an app that checks Host becomes healthy. It
// does nothing for TCP, engine, gRPC and container probes, and for a service without a domain
// (the agent then sends the backend address as before). Call it after HealthProbe. An agent
// without CheckHealth.host ignores it; an older panel sends none: both mean the old behaviour.
func WithProbeHost(ctx context.Context, os store.OrgStore, svc *core.Service, envID string, req *agentpb.CheckHealth) *agentpb.CheckHealth {
	if svc == nil || !svc.Public || req.GetProbe() != "" || req.GetPath() == "" {
		return req
	}
	if domains, err := os.Domains(ctx, svc.ID, envID); err == nil {
		req.Host = core.PublicHostname(svc, envID, domains)
	}
	return req
}
