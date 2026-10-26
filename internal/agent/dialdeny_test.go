package agent

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/netguard"
)

type fakeNetworks []network.Summary

func (f fakeNetworks) NetworkList(context.Context, client.NetworkListOptions) (client.NetworkListResult, error) {
	return client.NetworkListResult{Items: f}, nil
}

func bridgeNet(name, bridge, subnet string) network.Summary {
	var n network.Summary
	n.Name = name
	n.Driver = "bridge"
	if bridge != "" {
		n.Options = map[string]string{"com.docker.network.bridge.name": bridge}
	}
	n.IPAM.Config = []network.IPAMConfig{{Subnet: netip.MustParsePrefix(subnet)}}
	return n
}

// --allow-private-dials opens the LAN for clones and backups, never other tenants' containers.
func TestDialDenyRefusesTenantContainers(t *testing.T) {
	nets := fakeNetworks{
		bridgeNet("bridge", "docker0", "172.17.0.0/16"),
		bridgeNet("berth-env_old", "", "172.18.0.0/16"),
		bridgeNet("berth-env_new", "bth-0123456789a", "172.19.0.0/16"),
		bridgeNet("berth-buildkit-org_a", "bth-aaaaaaaaaaa", "172.20.0.0/16"),
		bridgeNet("users-own-net", "br-custom", "172.30.0.0/16"),
	}
	dl := newDialDenyList(nets, "192.168.10.12", "", func() [2]uint16 { return defaultPublishedPorts })
	pol := netguard.Policy{AllowPrivate: true, HostAddrs: func() ([]netip.Addr, error) { return nil, nil }, Deny: dl.Rules}
	for _, a := range []string{
		"172.17.0.2:80", "172.18.0.5:5432", "172.19.0.9:6379", "172.20.0.2:1234",
		"100.64.0.3:32801", "192.168.10.20:45000", "[fd7a:115c:a1e0::3]:32801",
	} {
		if err := pol.CheckAddrPort(netip.MustParseAddrPort(a)); !errors.Is(err, netguard.ErrNotAllowed) {
			t.Errorf("allowed %s", a)
		}
	}
	for _, a := range []string{"172.30.0.2:443", "100.64.0.3:443", "192.168.10.20:443", "10.0.0.8:9000"} {
		if err := pol.CheckAddrPort(netip.MustParseAddrPort(a)); err != nil {
			t.Errorf("refused %s: %v", a, err)
		}
	}
}
