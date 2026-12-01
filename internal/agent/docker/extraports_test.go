package docker

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"

	"github.com/evumi/berth/internal/agentpb"
)

func TestValidateExtraPorts(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*agentpb.RunContainer)
		ok   bool
	}{
		{"one", func(r *agentpb.RunContainer) { r.ExtraPorts = []int32{5001} }, true},
		{"service port", func(r *agentpb.RunContainer) { r.ExtraPorts = []int32{80} }, false},
		{"twice", func(r *agentpb.RunContainer) { r.ExtraPorts = []int32{5001, 5001} }, false},
		{"zero", func(r *agentpb.RunContainer) { r.ExtraPorts = []int32{0} }, false},
		{"too large", func(r *agentpb.RunContainer) { r.ExtraPorts = []int32{70000} }, false},
		{"too many", func(r *agentpb.RunContainer) { r.ExtraPorts = []int32{1, 2, 3, 4, 5, 6, 7, 8, 9} }, false},
		{"no service port", func(r *agentpb.RunContainer) { r.ExtraPorts, r.ContainerPort = []int32{5001}, 0 }, false},
		{"also external", func(r *agentpb.RunContainer) {
			r.ExtraPorts = []int32{5001}
			r.ExternalPorts = []*agentpb.ExternalPort{{ContainerPort: 5001, HostPort: 25001}}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := validReq()
			tt.mut(r)
			err := validateRun(r)
			if tt.ok != (err == nil) || (err != nil && !errors.Is(err, ErrInvalid)) {
				t.Fatalf("err %v, want ok=%v", err, tt.ok)
			}
		})
	}
}

func TestCreateOptionsExtraPorts(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.7")
	req := validReq()
	req.ExtraPorts = []int32{5001}
	req.Labels[LabelExtraPorts] = "22" // agent-owned: the panel cannot set it
	opts := createOptions(req, ip, "")
	port, _ := network.PortFrom(5001, network.TCP)
	if bs := opts.HostConfig.PortBindings[port]; len(bs) != 1 || bs[0].HostIP != ip || bs[0].HostPort != "" {
		t.Fatalf("extra binding %+v", bs)
	}
	if _, ok := opts.Config.ExposedPorts[port]; !ok {
		t.Fatal("extra port not exposed")
	}
	if l := opts.Config.Labels[LabelExtraPorts]; l != "5001" {
		t.Fatalf("label %q", l)
	}
	pinBackendPort(&opts, 5001, 40001)
	if bs := opts.HostConfig.PortBindings[port]; bs[0].HostPort != "40001" {
		t.Fatalf("pinned %+v", bs)
	}
	plain := validReq()
	plain.Labels[LabelExtraPorts] = "22"
	if _, ok := createOptions(plain, ip, "").Config.Labels[LabelExtraPorts]; ok {
		t.Fatal("panel-provided extra ports label kept")
	}
}

// The backend address is never an extra port, whichever port number is lower.
func TestBackendAddrSkipsExtraPorts(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.7")
	labels := map[string]string{LabelExtraPorts: "5001"}
	sum := container.Summary{Labels: labels, Ports: []container.PortSummary{
		{PrivatePort: 5001, PublicPort: 40001, Type: "tcp", IP: ip},
		{PrivatePort: 8080, PublicPort: 40000, Type: "tcp", IP: ip},
	}}
	if a := BackendAddrOf(sum, ip); a != "100.64.0.7:40000" {
		t.Fatalf("listed backend %q", a)
	}
	extra, _ := network.PortFrom(5001, network.TCP)
	svc, _ := network.PortFrom(8080, network.TCP)
	ins := container.InspectResponse{
		Config: &container.Config{Labels: labels},
		NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{
			extra: {{HostIP: ip, HostPort: "40001"}},
			svc:   {{HostIP: ip, HostPort: "40000"}},
		}},
	}
	if a := anyBackendAddr(ins, ip); a != "100.64.0.7:40000" {
		t.Fatalf("inspected backend %q", a)
	}
	if xs, ok := extraBackendAddrs(ins, []int32{5001}, ip); !ok || len(xs) != 1 || xs[0] != "100.64.0.7:40001" {
		t.Fatalf("extra addrs %v %v", xs, ok)
	}
}

func TestExtraAddrsOf(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.7")
	sum := container.Summary{Labels: map[string]string{LabelExtraPorts: "5001"}, Ports: []container.PortSummary{
		{PrivatePort: 5001, PublicPort: 40001, Type: "tcp", IP: ip},
		{PrivatePort: 8080, PublicPort: 40000, Type: "tcp", IP: ip},
	}}
	if x := ExtraAddrsOf(sum, ip); len(x) != 1 || x[5001] != "100.64.0.7:40001" {
		t.Fatalf("extra addrs %v", x)
	}
	if x := ExtraAddrsOf(container.Summary{Ports: sum.Ports}, ip); len(x) != 0 {
		t.Fatalf("unlabeled container %v", x)
	}
}
