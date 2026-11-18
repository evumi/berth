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
// container_engine drives Docker and sends the version in docker_version.
func helloEngine(hello *agentpb.Hello) (engine, version string) {
	engine = strings.ToLower(strings.TrimSpace(hello.GetContainerEngine()))
	version = strings.TrimSpace(hello.GetEngineVersion())
	if engine == "" {
		engine = core.EngineDocker
	}
	if version == "" {
		version = strings.TrimSpace(hello.GetDockerVersion())
	}
	return truncate(engine, maxEngineLen), truncate(version, maxEngineVersionLen)
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
