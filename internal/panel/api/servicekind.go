package api

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
	"github.com/evumi/berth/internal/staticbundle"
)

// grpcServiceRe is a grpc.health.v1 service name ("pkg.Service"); "" checks the whole server.
var (
	grpcServiceRe   = regexp.MustCompile(`^[A-Za-z0-9_.\-/]{1,256}$`)
	staticBucketRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

// normalizeKind validates the service kind against the fields it implies. Conflicts are
// refused rather than silently fixed, so a client never believes a port or public flag it sent
// took effect.
func normalizeKind(s *core.Service) error {
	if s.Kind == "" {
		s.Kind = core.ServiceHTTP
	}
	if !core.ValidServiceKind(s.Kind) {
		return invalid("kind", "kind must be http, grpc, background or static")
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
	case core.ServiceKindStatic:
		if s.Port != 0 {
			return invalid("port", "static sites run without containers and expose no port: set port to 0")
		}
		if len(s.Volumes) > 0 {
			return invalid("volumes", "static sites do not support volumes")
		}
		if s.Autoscale != nil {
			return invalid("autoscale", "static sites do not support autoscaling")
		}
		if s.Stateful {
			return invalid("stateful", "static sites cannot be stateful")
		}
		if s.DuckDB != nil {
			return invalid("duckdb", "static sites do not support DuckDB")
		}
		if len(s.Command) > 0 {
			return invalid("command", "static sites run without containers; use static.build_command instead of command")
		}
		if s.Replicas > 1 {
			return invalid("replicas", "static sites run without containers and cannot set replicas above 1")
		}
		if h.Path != "" {
			return invalid("health.path", "static sites have no container health check")
		}
		if s.InstanceAddressing {
			return invalid("instance_addressing", "static sites run without containers")
		}
		if s.Static == nil {
			s.Static = core.DefaultStaticConfig()
		}
		s.Static.Defaults()
		if err := validateStaticConfig(s.Static); err != nil {
			return err
		}
	}
	return nil
}

func validateStaticConfig(sc *core.StaticConfig) error {
	outDir := strings.TrimSpace(sc.OutputDir)
	if outDir != "" {
		if outDir != "." && !validRelPath(outDir) {
			return invalid("static.output_dir", "output_dir must be a clean relative path inside the repository (or '.')")
		}
		if outDir != "." {
			for _, seg := range strings.Split(outDir, "/") {
				switch seg {
				case ".git", "_berth", ".__berth_br", ".__berth_gz":
					return invalid("static.output_dir", fmt.Sprintf("output_dir cannot contain reserved segment %q", seg))
				}
			}
		}
	}
	sc.OutputDir = outDir
	if len(sc.BuildCommand) > 32 {
		return invalid("static.build_command", "build_command has too many arguments (at most 32)")
	}
	if len(sc.BuildCommand) > 0 && strings.TrimSpace(sc.BuildCommand[0]) == "" {
		return invalid("static.build_command", "build_command must start with the executable name")
	}
	for _, arg := range sc.BuildCommand {
		if len(arg) > 1024 || strings.ContainsRune(arg, 0) {
			return invalid("static.build_command", "build_command arguments must be under 1 KiB and contain no NUL")
		}
	}
	nf := strings.TrimSpace(sc.NotFoundPage)
	if nf == "" {
		nf = "/404.html"
	}
	if !strings.HasPrefix(nf, "/") || len(nf) > 256 || strings.Contains(nf, "..") || strings.ContainsAny(nf, "\\\x00\r\n") || path.Clean(nf) != nf {
		return invalid("static.not_found_page", "not_found_page must be a clean path starting with / (e.g. /404.html)")
	}
	sc.NotFoundPage = nf
	if len(sc.Redirects) > 0 {
		compiled, err := staticbundle.CompileRedirects(sc.Redirects)
		if err != nil {
			return invalid("static.redirects", err.Error())
		}
		if err := staticbundle.DetectRedirectCycles(compiled); err != nil {
			return invalid("static.redirects", err.Error())
		}
	}
	if len(sc.Headers) > 0 {
		if _, err := staticbundle.CompileHeaders(sc.Headers); err != nil {
			return invalid("static.headers", err.Error())
		}
	}
	if sc.StorageBackend != "" {
		if !core.ValidStaticStorageBackend(sc.StorageBackend) {
			return invalid("static.storage_backend", "storage_backend must be local, internal_s3, or external_s3")
		}
		if sc.StorageBackend == core.StaticStorageInternalS3 {
			b := strings.TrimSpace(sc.StorageBucket)
			if b == "" {
				b = core.DefaultStaticBucket
			}
			if !staticBucketRe.MatchString(b) {
				return invalid("static.storage_bucket", "storage_bucket must be a valid S3 bucket name (3-63 lowercase letters, digits, dots or hyphens)")
			}
			sc.StorageBucket = b
		} else {
			sc.StorageBucket = ""
		}
	} else {
		sc.StorageBucket = ""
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

// checkKindChange refuses turning a service with domains into a background service, and
// refuses converting a static site to or from a container service.
func checkKindChange(ctx context.Context, os store.OrgStore, cur, next *core.Service) error {
	if (cur.Kind == core.ServiceKindStatic) != (next.Kind == core.ServiceKindStatic) {
		return invalid("kind", "a static site cannot be converted to or from a container service; create a new service instead")
	}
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
