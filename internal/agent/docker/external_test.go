package docker

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/evumi/berth/internal/agentpb"
)

func dbReq() *agentpb.RunContainer {
	r := validReq()
	r.ContainerPort = 5432
	r.ExternalPorts = []*agentpb.ExternalPort{{ContainerPort: 5432, HostPort: 25432, AllowCidrs: []string{"203.0.113.0/24", "2001:db8::/32"}}}
	return r
}

func TestValidateExternalPorts(t *testing.T) {
	tests := []struct {
		name string
		mod  func(r *agentpb.RunContainer)
		ok   bool
	}{
		{"valid", func(*agentpb.RunContainer) {}, true},
		{"open to all", func(r *agentpb.RunContainer) { r.ExternalPorts[0].AllowCidrs = nil }, true},
		{"two ports", func(r *agentpb.RunContainer) {
			r.ExternalPorts = append(r.ExternalPorts, &agentpb.ExternalPort{ContainerPort: 5432, HostPort: 25433})
		}, true},
		{"duplicate host port", func(r *agentpb.RunContainer) {
			r.ExternalPorts = append(r.ExternalPorts, &agentpb.ExternalPort{ContainerPort: 80, HostPort: 25432})
		}, false},
		{"low host port", func(r *agentpb.RunContainer) { r.ExternalPorts[0].HostPort = 22 }, false},
		{"ephemeral host port", func(r *agentpb.RunContainer) { r.ExternalPorts[0].HostPort = 40000 }, false},
		{"host port too big", func(r *agentpb.RunContainer) { r.ExternalPorts[0].HostPort = 70000 }, false},
		{"no container port", func(r *agentpb.RunContainer) { r.ExternalPorts[0].ContainerPort = 0 }, false},
		{"bad cidr", func(r *agentpb.RunContainer) { r.ExternalPorts[0].AllowCidrs = []string{"10.0.0.0/8 -j ACCEPT"} }, false},
		{"host bits set", func(r *agentpb.RunContainer) { r.ExternalPorts[0].AllowCidrs = []string{"10.1.2.3/8"} }, false},
		{"mapped v4", func(r *agentpb.RunContainer) { r.ExternalPorts[0].AllowCidrs = []string{"::ffff:10.0.0.0/104"} }, false},
		{"no network", func(r *agentpb.RunContainer) { r.Network, r.NetworkAliases = "", nil }, false},
		{"no backend port", func(r *agentpb.RunContainer) { r.ContainerPort = 0 }, false},
		{"too many", func(r *agentpb.RunContainer) {
			for i := 0; i < 8; i++ {
				r.ExternalPorts = append(r.ExternalPorts, &agentpb.ExternalPort{ContainerPort: 1, HostPort: int32(26000 + i)})
			}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := dbReq()
			tt.mod(r)
			err := validateRun(r)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v", err)
			}
			if err != nil && !errors.Is(err, ErrInvalid) {
				t.Fatalf("not ErrInvalid: %v", err)
			}
		})
	}
}

func TestCreateOptionsExternal(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.7")
	req := dbReq()
	req.Labels[LabelExternal] = `[{"host_port":22,"container_port":22}]` // the panel cannot set it
	opts := createOptions(req, ip, "")
	port, _ := network.PortFrom(5432, network.TCP)
	bs := opts.HostConfig.PortBindings[port]
	if len(bs) != 2 {
		t.Fatalf("bindings %+v", bs)
	}
	// The backend publish stays on the backend address at a Docker-chosen port...
	if bs[0].HostIP != ip || bs[0].HostPort != "" {
		t.Fatalf("backend binding %+v", bs[0])
	}
	// ...and the external one is on every address (0.0.0.0 and ::) at the fixed port.
	if bs[1].HostIP.IsValid() || bs[1].HostPort != "25432" {
		t.Fatalf("external binding %+v", bs[1])
	}
	if _, ok := opts.Config.ExposedPorts[port]; !ok {
		t.Fatal("port not exposed")
	}
	specs, err := ParseExternalLabel(opts.Config.Labels[LabelExternal])
	if err != nil || len(specs) != 1 || specs[0].HostPort != 25432 || specs[0].ContainerPort != 5432 || len(specs[0].AllowCIDRs) != 2 {
		t.Fatalf("label %q %v", opts.Config.Labels[LabelExternal], err)
	}
	// Without external ports the label never appears, whatever the panel sent.
	plain := validReq()
	plain.Labels[LabelExternal] = `[{"host_port":22,"container_port":22}]`
	if _, ok := createOptions(plain, ip, "").Config.Labels[LabelExternal]; ok {
		t.Fatal("panel-provided external label kept")
	}
	if bs := createOptions(plain, ip, "").HostConfig.PortBindings; len(bs) != 1 {
		t.Fatalf("plain bindings %+v", bs)
	}
}

// The backend address is never the external port, whatever order Docker lists bindings in.
func TestBackendAddrSkipsExternal(t *testing.T) {
	ip := netip.MustParseAddr("127.0.0.1")
	port, _ := network.PortFrom(5432, network.TCP)
	ins := container.InspectResponse{
		Config: &container.Config{Labels: map[string]string{LabelExternal: externalLabel(dbReq().ExternalPorts)}},
		NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{port: {
			{HostIP: netip.IPv4Unspecified(), HostPort: "25432"},
			{HostIP: netip.IPv6Unspecified(), HostPort: "25432"},
			{HostIP: ip, HostPort: "32801"},
		}}},
	}
	addr, ok := backendAddr(ins, 5432, ip)
	if !ok || addr != "127.0.0.1:32801" {
		t.Fatalf("backend %s %v", addr, ok)
	}
	if got := publishedExternal(ins, dbReq().ExternalPorts); len(got) != 1 || got[0] != 25432 {
		t.Fatalf("published %v", got)
	}
	ins.NetworkSettings.Ports[port] = ins.NetworkSettings.Ports[port][2:]
	if got := publishedExternal(ins, dbReq().ExternalPorts); len(got) != 0 {
		t.Fatalf("published without binding %v", got)
	}
}
