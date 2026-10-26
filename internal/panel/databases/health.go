package databases

import "github.com/evumi/berth/internal/core"

// HealthProbe is the engine readiness probe the agent runs for a database service
// (CheckHealth.probe), and the container variable holding the password it authenticates with.
// A TCP accept is not readiness for a database: Postgres accepts during recovery, Redis while
// it loads its dataset. Other services, and engines without a probe (libSQL: its HTTP
// /health path), get "" and are checked by path or TCP.
func HealthProbe(svc *core.Service) (probe, passwordEnv string) {
	if svc == nil || svc.Source.Type != core.SourceDatabase {
		return "", ""
	}
	switch k := svc.Source.DatabaseKind; k {
	case "postgres", "mysql", "mongodb":
		return k, ""
	case "redis":
		// requirepass: without AUTH the server answers NOAUTH, never LOADING
		return k, "REDIS_PASSWORD"
	}
	return "", ""
}
