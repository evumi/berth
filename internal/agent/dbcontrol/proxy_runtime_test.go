package dbcontrol

import (
	"context"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/agent/docker"
)

// proxy_runtime reports a proxy as predating the agent resolver only while a container created
// now on its network would get the resolver: with the forwarder off (a rollback) nothing is
// legacy, and a container that has the resolver never is.
func TestProxyRuntime(t *testing.T) {
	ctx := context.Background()
	mk := func(labels map[string]string) container.InspectResponse {
		return container.InspectResponse{Config: &container.Config{Image: "sha256:abc", Labels: labels},
			HostConfig: &container.HostConfig{NetworkMode: "berth-env_a"}}
	}
	on := &Runner{AgentResolver: func(context.Context, string) bool { return true }}
	off := &Runner{AgentResolver: func(context.Context, string) bool { return false }}
	cases := []struct {
		name   string
		r      *Runner
		labels map[string]string
		image  string
		legacy bool
	}{
		{"old container, forwarder on", on, map[string]string{}, "sha256:abc", true},
		{"old container, forwarder off", off, map[string]string{}, "sha256:abc", false},
		{"no resolver hook", &Runner{}, map[string]string{}, "sha256:abc", false},
		{"agent resolver", on, map[string]string{docker.LabelResolver: docker.ResolverAgent, docker.LabelImageRef: "edoburu/pgbouncer:x@sha256:1"}, "edoburu/pgbouncer:x@sha256:1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.r.proxyRuntime(ctx, mk(tc.labels))
			if res.GetImage() != tc.image || res.GetLegacyResolver() != tc.legacy {
				t.Fatalf("image %q legacy %v", res.GetImage(), res.GetLegacyResolver())
			}
		})
	}
}
