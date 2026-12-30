package docker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
)

// Docker 29.0 to 29.9 removes a container's network from its stored configuration when a start
// fails (moby/moby#53928), for example because the published address does not exist yet at boot.
// The next start then succeeds with a loopback interface only: the container runs, and nothing
// reaches it. HostConfig.NetworkMode still names the network, which is how it is recognized.

// LabelNetworkAliases records the container's names on its network, comma-separated: Docker
// drops them together with the network.
const LabelNetworkAliases = "berth.network_aliases"

// lostNetworkName is the environment network mode names when attached lacks it, or "".
func lostNetworkName(mode string, attached map[string]*network.EndpointSettings) string {
	if !strings.HasPrefix(mode, NetworkPrefix) {
		return ""
	}
	if _, ok := attached[mode]; ok {
		return ""
	}
	return mode
}

// lostNetwork is the environment network the container was created on and is no longer attached
// to, or "". Podman is left out: it keeps the network, and reports the mode differently.
func (r *Runtime) lostNetwork(ins container.InspectResponse) string {
	if r.engine.EngineKind() == engine.Podman || ins.HostConfig == nil || ins.NetworkSettings == nil {
		return ""
	}
	return lostNetworkName(string(ins.HostConfig.NetworkMode), ins.NetworkSettings.Networks)
}

// repairAliases are the container's recorded names, or aliases when it predates the label.
// Without either it fails: other services would not resolve a container that then looks repaired.
func repairAliases(ins container.InspectResponse, aliases []string) ([]string, error) {
	if l, ok := ins.Config.Labels[LabelNetworkAliases]; ok {
		if l == "" {
			return nil, nil
		}
		return strings.Split(l, ","), nil
	}
	if len(aliases) == 0 {
		return nil, errors.New("the container lost its environment network and its names there are not known; redeploy the service")
	}
	return aliases, nil
}

// reconnect attaches the stopped container to the network it lost.
func (r *Runtime) reconnect(ctx context.Context, ins container.InspectResponse, name string, aliases []string) error {
	aliases, err := repairAliases(ins, aliases)
	if err != nil {
		return err
	}
	if _, err := r.cli.NetworkConnect(ctx, name, client.NetworkConnectOptions{
		Container: ins.ID, EndpointConfig: &network.EndpointSettings{Aliases: aliases},
	}); err != nil {
		return fmt.Errorf("reconnect the container to its environment network: %w", err)
	}
	r.log.Warn("container had lost its environment network; reconnected it", "container", ins.ID, "network", name)
	return nil
}

// checkReconnected refuses to report a repair Docker did not keep.
func (r *Runtime) checkReconnected(ctx context.Context, id, name string) error {
	ins, err := r.cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect container: %w", err)
	}
	if r.lostNetwork(ins.Container) != "" {
		return fmt.Errorf("the container started without its environment network %s", name)
	}
	return nil
}

// startReconnected starts a stopped container, reconnecting it first when it lost its network.
func (r *Runtime) startReconnected(ctx context.Context, ins container.InspectResponse, aliases []string) (repaired bool, err error) {
	lost := r.lostNetwork(ins)
	if lost != "" {
		if err := r.reconnect(ctx, ins, lost, aliases); err != nil {
			return false, err
		}
	}
	if err := r.startContainer(ctx, ins.ID); err != nil {
		return false, fmt.Errorf("start container: %w", err)
	}
	if lost == "" {
		return false, nil
	}
	return true, r.checkReconnected(ctx, ins.ID, lost)
}
