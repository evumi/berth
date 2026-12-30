package agentsrv

import (
	"fmt"
	"strings"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// Bounds on what a node may store about its engine: both strings come from the agent.
const (
	maxEngineLen        = 32
	maxEngineVersionLen = 64
)

// helloEngine is the node's container engine and its version. An agent that predates
// container_engine drives Docker and sends the version in docker_version. Both values are
// shown to operators as they are, so anything that is not a plain name or version is dropped:
// the engine becomes "unknown" (never "docker", which the node did not claim), the version "".
func helloEngine(hello *agentpb.Hello) (engine, version string) {
	engine = strings.ToLower(strings.TrimSpace(hello.GetContainerEngine()))
	version = strings.TrimSpace(hello.GetEngineVersion())
	if engine == "" {
		engine = core.EngineDocker
	}
	if version == "" {
		version = strings.TrimSpace(hello.GetDockerVersion())
	}
	engine, version = truncate(engine, maxEngineLen), truncate(version, maxEngineVersionLen)
	if !plain(engine, "") {
		engine = engineUnknown
	}
	if !plain(version, "+~:") {
		version = ""
	}
	return engine, version
}

// tailscaleVersion is a node's reported Tailscale version, "" for anything that is not a plain
// version (see helloEngine).
func tailscaleVersion(v string) string {
	v = truncate(strings.TrimSpace(v), maxEngineVersionLen)
	if !plain(v, "+~:") {
		return ""
	}
	return v
}

// EngineWarnings names a Docker release that drops a container's network when its start fails
// (moby/moby#53928: 29.0.0 up to 29.10.0). Berth repairs such containers, but only once it sees
// them.
func EngineWarnings(kind, version string) []string {
	var major, minor int
	if kind != core.EngineDocker {
		return nil
	}
	if n, _ := fmt.Sscanf(version, "%d.%d", &major, &minor); n != 2 || major != 29 || minor >= 10 {
		return nil
	}
	return []string{fmt.Sprintf("Docker %s can start a container without its network after a failed start, for example at boot, which leaves it unreachable until Berth repairs it. Upgrade Docker to 29.10.0 or later; unless live-restore is on, the upgrade restarts the node's containers.", version)}
}

// engineUnknown is recorded for an engine name that is not a plain identifier.
const engineUnknown = "unknown"

// plain reports whether s is ASCII letters, digits, '.', '_' and '-', plus the bytes in extra.
func plain(s, extra string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		case strings.IndexByte(extra, c) >= 0:
		default:
			return false
		}
	}
	return true
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
