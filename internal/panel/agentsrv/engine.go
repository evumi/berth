package agentsrv

import (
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
