package docker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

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
		{"tcp and udp same host port", func(r *agentpb.RunContainer) {
			r.ExternalPorts = append(r.ExternalPorts, &agentpb.ExternalPort{ContainerPort: 19132, HostPort: 25432, Protocol: "udp"})
		}, true},
		{"duplicate udp host port", func(r *agentpb.RunContainer) {
			r.ExternalPorts = []*agentpb.ExternalPort{
				{ContainerPort: 19132, HostPort: 25432, Protocol: "udp"},
				{ContainerPort: 19133, HostPort: 25432, Protocol: "udp"},
			}
		}, false},
		{"bad protocol", func(r *agentpb.RunContainer) {
			r.ExternalPorts[0].Protocol = "sctp"
		}, false},
		{"udp without backend port", func(r *agentpb.RunContainer) {
			r.ContainerPort = 0
			r.ExternalPorts = []*agentpb.ExternalPort{{ContainerPort: 19132, HostPort: 29132, Protocol: "udp", RateLimitPps: 200}}
		}, true},
		{"negative rate limit", func(r *agentpb.RunContainer) {
			r.ExternalPorts[0].RateLimitPps = -1
		}, false},
		{"rate limit above xt_hashlimit cap", func(r *agentpb.RunContainer) {
			r.ExternalPorts[0].RateLimitPps = 10001
		}, false},
		{"rate limit burst above xt_hashlimit cap", func(r *agentpb.RunContainer) {
			r.ExternalPorts[0].RateLimitBurst = 10001
		}, false},
		{"rate limit at max cap", func(r *agentpb.RunContainer) {
			r.ExternalPorts[0].RateLimitPps = 10000
			r.ExternalPorts[0].RateLimitBurst = 10000
		}, true},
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
			for i := range 8 {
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

func TestCreateOptionsExternalUDP(t *testing.T) {
	ip := netip.MustParseAddr("100.64.0.7")
	req := validReq()
	req.ContainerPort = 0
	req.ExternalPorts = []*agentpb.ExternalPort{
		{ContainerPort: 19132, HostPort: 29132, Protocol: "udp", AllowCidrs: []string{"198.51.100.0/24"}, RateLimitPps: 500},
	}
	opts := createOptions(req, ip, "")
	udpPort, _ := network.PortFrom(19132, network.UDP)
	bs := opts.HostConfig.PortBindings[udpPort]
	if len(bs) != 1 || bs[0].HostPort != "29132" {
		t.Fatalf("udp binding %+v", bs)
	}
	if _, ok := opts.Config.ExposedPorts[udpPort]; !ok {
		t.Fatal("udp port not exposed")
	}
	specs, err := ParseExternalLabel(opts.Config.Labels[LabelExternal])
	if err != nil || len(specs) != 1 || specs[0].Proto() != "udp" || specs[0].RateLimitPPS != 500 {
		t.Fatalf("label %q %v", opts.Config.Labels[LabelExternal], err)
	}
	ins := container.InspectResponse{
		NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{
			udpPort: {{HostIP: netip.IPv4Unspecified(), HostPort: "29132"}},
		}},
	}
	if got := publishedExternal(ins, req.ExternalPorts); len(got) != 1 || got[0] != 29132 {
		t.Fatalf("published udp %v", got)
	}
}

// P0-1: UDP-only background services have ContainerPort == 0 and ExternalPorts != nil.
// Runtime.RunContainer must inspect until the UDP external port is published and populate ExternalHostPorts.
func TestRunContainerUDPOnlyPollsExternalPorts(t *testing.T) {
	var inspects atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]any{})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/networks/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "net_1", "Name": "berth-env_1"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/create"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/images/") && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":     "sha256:udpimg",
				"Config": map[string]any{"Labels": map[string]string{}},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "ctr_udp_1"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/ctr_udp_1/start"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/ctr_udp_1/json"):
			n := inspects.Add(1)
			ports := map[string]any{}
			if n >= 2 {
				ports["19132/udp"] = []map[string]string{{"HostIp": "0.0.0.0", "HostPort": "29132"}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":              "ctr_udp_1",
				"State":           map[string]any{"Running": true},
				"NetworkSettings": map[string]any{"Ports": ports},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	rt := &Runtime{
		cli:       cli,
		backendIP: netip.MustParseAddr("127.0.0.1"),
		pulls:     NewPullLedger("", log),
		log:       log,
	}
	req := validReq()
	req.ContainerPort = 0
	req.ExternalPorts = []*agentpb.ExternalPort{
		{ContainerPort: 19132, HostPort: 29132, Protocol: "udp"},
	}
	res, err := rt.RunContainer(context.Background(), req)
	if err != nil {
		t.Fatalf("RunContainer UDP-only: %v", err)
	}
	if res.GetContainerId() != "ctr_udp_1" {
		t.Fatalf("ContainerId = %q, want ctr_udp_1", res.GetContainerId())
	}
	if len(res.GetExternalHostPorts()) != 1 || res.GetExternalHostPorts()[0] != 29132 {
		t.Fatalf("ExternalHostPorts = %v, want [29132]", res.GetExternalHostPorts())
	}
	if inspects.Load() < 2 {
		t.Fatalf("expected inspect polling until UDP binding appeared, got %d inspect(s)", inspects.Load())
	}
}
