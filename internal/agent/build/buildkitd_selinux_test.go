package build

import (
	"slices"
	"testing"

	"github.com/evumi/berth/internal/agent/engine"
)

func TestBuildkitSELinuxTypeOnPodmanOnly(t *testing.T) {
	const label = "label=type:container_engine_t"
	base := []string{"seccomp=unconfined", "apparmor=unconfined"}
	for _, mode := range []Mode{ModeStandard, ModeRootless} {
		docker := (&daemons{cfg: &Config{Engine: engine.Config{Kind: engine.Docker}}}).spec(mode)
		podman := (&daemons{cfg: &Config{Engine: engine.Config{Kind: engine.Podman}}}).spec(mode)
		if !slices.Equal(docker.secOpts, base) {
			t.Fatalf("%s: docker secOpts changed: %v", mode, docker.secOpts)
		}
		if !slices.Equal(podman.secOpts, append(slices.Clone(base), label)) {
			t.Fatalf("%s: podman secOpts = %v", mode, podman.secOpts)
		}
		if docker.runtimeKey() == podman.runtimeKey() {
			t.Fatalf("%s: podman runtimeKey equals docker's, so an old daemon would not be recreated", mode)
		}
	}
}
