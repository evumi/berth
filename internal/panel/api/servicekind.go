package api

import (
	"context"
	"regexp"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// grpcServiceRe is a grpc.health.v1 service name ("pkg.Service"); "" checks the whole server.
var grpcServiceRe = regexp.MustCompile(`^[A-Za-z0-9_.\-/]{1,256}$`)

// normalizeKind validates the service kind against the fields it implies. Conflicts are
// refused rather than silently fixed, so a client never believes a port or public flag it sent
// took effect.
func normalizeKind(s *core.Service) error {
	if s.Kind == "" {
		s.Kind = core.ServiceHTTP
	}
	if !core.ValidServiceKind(s.Kind) {
		return invalid("kind", "kind must be http, grpc or background")
	}
	h := &s.Health
	if s.Kind != core.ServiceHTTP && (s.Source.Type == core.SourceDatabase || s.Source.Type == core.SourceWorker) {
		return invalid("kind", "databases and Workers are http services")
	}
	if h.GRPCService != "" && (s.Kind != core.ServiceGRPC || !grpcServiceRe.MatchString(h.GRPCService)) {
		return invalid("health.grpc_service", "health.grpc_service is a gRPC service name such as pkg.Service, for grpc services only")
	}
	if len(h.Command) > 0 && s.Kind != core.ServiceBackground {
		return invalid("health.command", "health.command is for background services; http and grpc services are probed on their port")
	}
	if err := validHealthCommand(h.Command); err != nil {
		return err
	}
	switch s.Kind {
	case core.ServiceGRPC:
		if s.Port <= 0 {
			return invalid("port", "a grpc service needs the container port its gRPC server listens on")
		}
		if h.Path != "" {
			return invalid("health.path", "grpc services are checked with grpc.health.v1: set health.grpc_service instead of health.path")
		}
	case core.ServiceBackground:
		if s.Port != 0 {
			return invalid("port", "background services expose no port: set port to 0")
		}
		if s.Public {
			return invalid("public", "background services receive no traffic, so they cannot be public")
		}
		if h.Path != "" {
			return invalid("health.path", "background services have no HTTP health check: use health.command")
		}
		if s.InstanceAddressing {
			return invalid("instance_addressing", "background services expose no port to address")
		}
	}
	return nil
}

// validHealthCommand checks a liveness argv. It runs as Docker's exec-form HEALTHCHECK, never
// through a shell, so only size and NUL bytes matter here.
func validHealthCommand(argv []string) error {
	if len(argv) == 0 {
		return nil
	}
	if len(argv) > 32 {
		return invalid("health.command", "health.command has too many arguments (at most 32)")
	}
	if strings.TrimSpace(argv[0]) == "" {
		return invalid("health.command", "health.command must start with the program to run")
	}
	for _, a := range argv {
		if len(a) > 1024 || strings.ContainsRune(a, 0) {
			return invalid("health.command", "health.command arguments must be under 1 KiB and contain no NUL")
		}
	}
	return nil
}

// checkKindChange refuses turning a service with domains into a background service: its
// domains would silently stop routing.
func checkKindChange(ctx context.Context, os store.OrgStore, cur, next *core.Service) error {
	if next.Kind != core.ServiceBackground || cur.Kind == core.ServiceBackground {
		return nil
	}
	ds, err := os.Domains(ctx, cur.ID, "")
	if err != nil {
		return err
	}
	if len(ds) > 0 {
		return invalid("kind", "remove the service's domains before making it a background service")
	}
	return nil
}

// errBackgroundDomain is the answer to attaching a domain to a background service.
func errBackgroundDomain() error {
	return invalid("hostname", "background services receive no traffic, so they have no domains; make it an http or grpc service first")
}
