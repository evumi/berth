//go:build docker

package docker

import (
	"context"
	"slices"
	"testing"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
)

// A real engine, whichever version runs here: disconnecting the network leaves the container as
// Docker 29.0 to 29.9 does after a failed start. Recovery brings back the network, the names on
// it and the published port, both for a stopped container and for one running without a network.
func TestRecoverReconnectsNetworkDocker(t *testing.T) {
	r, run := newTestRuntime(t, imgBusybox)
	if r.engine.EngineKind() == engine.Podman {
		t.Skip("only Docker drops the network")
	}
	ctx := context.Background()
	netName := "berth-test-" + run
	if err := r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netName}); err != nil {
		t.Fatal(err)
	}
	inst := "lostnet-" + run
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: inst, Image: imgBusybox, Name: "berth-test-lostnet-" + run, Network: netName, NetworkAliases: []string{"web"},
		ContainerPort: 8080, Command: []string{"httpd", "-f", "-p", "8080"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := res.GetContainerId()
	for _, stopped := range []bool{true, false} {
		grace := 1
		if stopped {
			if _, err := r.cli.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &grace}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := r.cli.NetworkDisconnect(ctx, netName, client.NetworkDisconnectOptions{Container: id, Force: true}); err != nil {
			t.Fatal(err)
		}
		list, err := r.ListManaged(ctx)
		if err != nil || !slices.ContainsFunc(list, func(c *agentpb.RunningContainer) bool { return c.GetContainerId() == id && c.GetNetworkLost() }) {
			t.Fatalf("stopped=%v: the lost network is not reported: %v %v", stopped, list, err)
		}
		got, err := r.RecoverContainer(ctx, &agentpb.RecoverContainer{InstanceId: inst, ContainerId: id, GraceSeconds: 1})
		if err != nil || got.GetOutcome() != RecoverStarted || !got.GetNetworkRepaired() {
			t.Fatalf("stopped=%v: %v %v", stopped, got, err)
		}
		ins, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ep := ins.Container.NetworkSettings.Networks[netName]
		if ep == nil || !slices.Contains(ep.Aliases, "web") {
			t.Fatalf("stopped=%v: endpoint %+v", stopped, ep)
		}
		if addr, ok := backendAddr(ins.Container, 8080, r.backendIP); !ok || addr != res.GetBackendAddr() {
			t.Fatalf("stopped=%v: published on %q, was %q", stopped, addr, res.GetBackendAddr())
		}
	}
}
