package docker

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/evumi/berth/internal/agentpb"
)

func TestPinBackendPort(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.7")
	req := validReq()
	req.ContainerPort = 5432
	req.Network = "berth-env1"
	req.ExternalPorts = []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432}}
	port, _ := network.PortFrom(5432, network.TCP)

	opts := createOptions(req, ip, "")
	pinBackendPort(&opts, req.ContainerPort, 0)
	if got := opts.HostConfig.PortBindings[port][0].HostPort; got != "" {
		t.Fatalf("0 must leave the pick to Docker, got %q", got)
	}

	pinBackendPort(&opts, req.ContainerPort, 41234)
	bs := opts.HostConfig.PortBindings[port]
	if len(bs) != 2 {
		t.Fatalf("bindings %+v", bs)
	}
	if bs[0].HostIP != ip || bs[0].HostPort != "41234" {
		t.Fatalf("backend binding %+v", bs[0])
	}
	if bs[1].HostIP.IsValid() || bs[1].HostPort != "25432" {
		t.Fatalf("external binding changed: %+v", bs[1])
	}
}

func TestBoundPorts(t *testing.T) {
	a, _ := network.PortFrom(80, network.TCP)
	b, _ := network.PortFrom(5432, network.TCP)
	got := boundPorts(network.PortMap{
		a: {{HostPort: ""}, {HostPort: "41000"}},
		b: {{HostPort: "25432"}, {HostPort: "junk"}, {HostPort: "0"}},
	})
	if len(got) != 2 || !got[41000] || !got[25432] {
		t.Fatalf("bound ports %v", got)
	}
}

func TestPortTaken(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("start container: Bind for 100.64.0.7:41000 failed: port is already allocated"), true},
		{errors.New("start container: listen tcp4 100.64.0.7:41000: bind: address already in use"), true},
		{errors.New("start container: OCI runtime create failed"), false},
	} {
		if got := portTaken(c.err); got != c.want {
			t.Fatalf("portTaken(%v) = %v", c.err, got)
		}
	}
}

func TestFreePort(t *testing.T) {
	p, err := freePort(netip.MustParseAddr("127.0.0.1"))
	if err != nil || p == 0 {
		t.Fatalf("freePort = %d, %v", p, err)
	}
	// An address that is not this host's: the caller falls back to Docker's pick.
	if _, err := freePort(netip.MustParseAddr("192.0.2.1")); err == nil {
		t.Fatal("bound a foreign address")
	}
}

func TestAnyBackendAddr(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.7")
	web, _ := network.PortFrom(8080, network.TCP)
	db, _ := network.PortFrom(5432, network.TCP)
	udp, _ := network.PortFrom(53, network.UDP)
	ins := container.InspectResponse{
		Config: &container.Config{Labels: map[string]string{LabelExternal: `[{"host_port":25432,"container_port":5432}]`}},
		NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{
			udp: {{HostIP: ip, HostPort: "40053"}},
			db:  {{HostPort: "25432"}},
			web: {{HostIP: ip, HostPort: "41000"}},
		}},
	}
	if got := anyBackendAddr(ins, ip); got != "100.64.0.7:41000" {
		t.Fatalf("backend %q", got)
	}
	ins.NetworkSettings.Ports = network.PortMap{db: {{HostPort: "25432"}}}
	if got := anyBackendAddr(ins, ip); got != "" {
		t.Fatalf("external port taken for the backend: %q", got)
	}
	if got := anyBackendAddr(container.InspectResponse{}, ip); got != "" {
		t.Fatalf("no settings: %q", got)
	}
}
