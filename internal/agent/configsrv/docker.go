package configsrv

import (
	"context"
	"fmt"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// Labels that mark the networks EnsureNetwork creates (internal/agent/docker); buildkitd's
// networks carry berth.buildkit instead and get no listener.
const (
	labelManaged  = "berth.managed"
	labelBuildkit = "berth.buildkit"
	labelSandbox  = "berth.sandbox"
)

// DockerAPI implements Docker with the moby client.
type DockerAPI struct {
	Client *client.Client
}

func envNet(n network.Network) (Net, bool) {
	if !strings.HasPrefix(n.Name, "berth-") || n.Name == "berth-sandbox" || n.Driver != "bridge" ||
		n.Labels[labelManaged] != "1" || n.Labels[labelBuildkit] != "" || n.Labels[labelSandbox] != "" {
		return Net{}, false
	}
	out := Net{Name: n.Name}
	for _, c := range n.IPAM.Config {
		if c.Gateway.IsValid() {
			out.Gateways = append(out.Gateways, c.Gateway)
		} else if c.Subnet.IsValid() && c.Subnet.Addr().Is4() {
			// Docker's default gateway is the subnet's first address when none is recorded.
			out.Gateways = append(out.Gateways, c.Subnet.Masked().Addr().Next())
		}
	}
	return out, len(out.Gateways) > 0
}

func (d DockerAPI) EnvNetworks(ctx context.Context) ([]Net, error) {
	res, err := d.Client.NetworkList(ctx, client.NetworkListOptions{Filters: client.Filters{}.Add("driver", "bridge")})
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	var out []Net
	for _, s := range res.Items {
		if !strings.HasPrefix(s.Name, "berth-") {
			continue
		}
		// Reuse IPAM.Config & labels already returned by NetworkList to avoid N NetworkInspect RPCs.
		if n, ok := envNet(s.Network); ok {
			out = append(out, n)
			continue
		}
		if s.Name == "berth-sandbox" || s.Driver != "bridge" ||
			s.Labels[labelBuildkit] != "" || s.Labels[labelSandbox] != "" ||
			(len(s.Labels) > 0 && s.Labels[labelManaged] != "1") {
			continue
		}
		// The list omits IPAM details on some engines; inspect to be sure.
		n, ok, err := d.EnvNetwork(ctx, s.Name)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, n)
		}
	}
	return out, nil
}

func (d DockerAPI) EnvNetwork(ctx context.Context, name string) (Net, bool, error) {
	res, err := d.Client.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return Net{}, false, nil
	}
	if err != nil {
		return Net{}, false, fmt.Errorf("inspect network %s: %w", name, err)
	}
	n, ok := envNet(res.Network.Network)
	return n, ok, nil
}
