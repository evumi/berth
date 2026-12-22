package agent

import (
	"context"
	"errors"
	"net"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

func TestExternalPortGuardOwnPorts(t *testing.T) {
	// install.sh's Traefik ports; the edge's port is reserved by startEdge the same way.
	cfg := Config{DataDir: t.TempDir(), TraefikAPI: "http://127.0.0.1:8082", TraefikMetrics: "http://127.0.0.1:8083/metrics"}
	cfg.defaults()
	reserveTraefikPorts(cfg)
	docker.ReserveHostPorts(8090)
	g := &externalPortGuard{listening: func(int) (bool, error) { return false, nil }}
	for _, p := range []int32{8082, 8083, 8090} {
		if err := g.check([]*agentpb.ExternalPort{{HostPort: p, ContainerPort: 5432}}); err == nil || !strings.Contains(err.Error(), "used by the agent") {
			t.Errorf("own port %d: %v", p, err)
		}
	}
	if err := g.check([]*agentpb.ExternalPort{{HostPort: 25432, ContainerPort: 5432}}); err != nil {
		t.Fatal(err)
	}
	var nilGuard *externalPortGuard
	if err := nilGuard.check([]*agentpb.ExternalPort{{HostPort: 8090, ContainerPort: 5432}}); err == nil {
		t.Fatal("a nil guard still validates the agent's own ports")
	}
}

// A port a host process listens on (any address, here loopback) is refused: Docker's wildcard
// bind would take it over.
func TestExternalPortGuardHostListener(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the live socket table is read from Linux /proc/net/tcp")
	}
	var l net.Listener
	var err error
	for p := 26100; p < 26200 && l == nil; p++ { // outside the ephemeral range, as external ports are
		l, err = net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(p))
	}
	if l == nil {
		t.Skip(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	g := &externalPortGuard{}
	err = g.check([]*agentpb.ExternalPort{{HostPort: int32(port), ContainerPort: 5432}})
	if err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("listened port %d: %v", port, err)
	}
	l.Close()
	if busy, err := procListening(port); err != nil || busy {
		t.Fatalf("closed listener still reported: %v %v", busy, err)
	}
}

func TestListensOn(t *testing.T) {
	const table = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:4A9A 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0000000000000000 100 0 0 10 0
   1: 00000000:1F90 0100007F:9C40 01 00000000:00000000 00:00000000 00000000     0        0 2 1 0000000000000000 20 4 30 10 -1
`
	for _, c := range []struct {
		port int
		want bool
	}{{0x4A9A, true}, {0x1F90, false}, {22, false}} {
		got, err := listensOn(strings.NewReader(table), c.port)
		if err != nil || got != c.want {
			t.Errorf("port %d: %v %v", c.port, got, err)
		}
	}
}

func TestUDPBoundOnAndGuard(t *testing.T) {
	const udpTable = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops
   0: 00000000:4ABC 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 1 2 0000000000000000 0
   1: 0100007F:4ABD 0100007F:1234 01 00000000:00000000 00:00000000 00000000     0        0 2 2 0000000000000000 0
`
	for _, c := range []struct {
		port int
		want bool
	}{{0x4ABC, true}, {0x4ABD, true}, {0x4ABE, false}} {
		got, err := boundOn(strings.NewReader(udpTable), c.port, "07", "01")
		if err != nil || got != c.want {
			t.Errorf("udp port %d: %v %v", c.port, got, err)
		}
	}
	g := &externalPortGuard{
		listening:    func(p int) (bool, error) { return p == 25565, nil },
		listeningUDP: func(p int) (bool, error) { return p == 29132, nil },
	}
	if err := g.check([]*agentpb.ExternalPort{{HostPort: 25565, ContainerPort: 25565, Protocol: "udp"}}); err != nil {
		t.Fatalf("UDP 25565 should not be blocked by TCP listener on 25565: %v", err)
	}
	if err := g.check([]*agentpb.ExternalPort{{HostPort: 29132, ContainerPort: 19132, Protocol: "udp"}}); err == nil {
		t.Fatal("UDP 29132 should be blocked by UDP listener on 29132")
	}
}

type fakeExtProxies struct {
	prepared int
	err      error
}

func (f *fakeExtProxies) Apply(context.Context, *agentpb.ApplyEnvProxies) (*agentpb.EnvProxiesResult, string, error) {
	return &agentpb.EnvProxiesResult{}, "", nil
}
func (f *fakeExtProxies) Isolation() (bool, string) { return true, "" }
func (f *fakeExtProxies) PrepareExternal(context.Context, string, string, []*agentpb.ExternalPort) (func(), error) {
	f.prepared++
	return func() {}, f.err
}
func (f *fakeExtProxies) SetExternalAllowlist(context.Context, *agentpb.SetExternalAllowlist) error {
	return nil
}
func (f *fakeExtProxies) ExternalAllowlist() (bool, string, int) { return true, "", 0 }

// RunContainer with an external port that is the edge proxy's, or that a host process listens
// on, is refused before any rule is written or any container created.
func TestRunRefusesOwnExternalPort(t *testing.T) {
	rt := &fakeRuntime{}
	d := newTestDispatcher(t, rt, &sink{})
	ep := &fakeExtProxies{}
	d.envProxies = ep
	docker.ReserveHostPorts(18090)
	d.extPorts = &externalPortGuard{listening: func(p int) (bool, error) { return p == 25433, nil }}
	msg := runMsg("r1", "ins_db")
	msg.GetRun().ExternalPorts = []*agentpb.ExternalPort{{HostPort: 18090, ContainerPort: 5432}}
	res := d.run(context.Background(), "r1", msg)
	if res.GetOk() || !strings.Contains(res.GetError(), "used by the agent") || ep.prepared != 0 {
		t.Fatalf("result %v prepared %d", res, ep.prepared)
	}
	msg.GetRun().ExternalPorts[0].HostPort = 25433
	res = d.run(context.Background(), "r1b", msg)
	if res.GetOk() || !strings.Contains(res.GetError(), "already in use") || ep.prepared != 0 {
		t.Fatalf("busy port: %v prepared %d", res, ep.prepared)
	}
	msg.GetRun().ExternalPorts[0].HostPort = 25432
	if res := d.run(context.Background(), "r2", msg); !res.GetOk() || ep.prepared != 1 {
		t.Fatalf("free port: %v", res)
	}
}

// A restricted port whose rules could not be written never reaches RunContainer; an open
// port still starts with the error as a warning.
func TestRunRefusesUnenforcedAllowlist(t *testing.T) {
	rt := &fakeRuntime{}
	d := newTestDispatcher(t, rt, &sink{})
	d.envProxies = &fakeExtProxies{err: errors.New("iptables lock timeout")}
	d.extPorts = &externalPortGuard{listening: func(int) (bool, error) { return false, nil }}
	for i, tc := range []struct {
		port  *agentpb.ExternalPort
		start bool
	}{
		{&agentpb.ExternalPort{HostPort: 25432, ContainerPort: 5432, AllowCidrs: []string{"203.0.113.0/24"}}, false},
		{&agentpb.ExternalPort{HostPort: 25432, ContainerPort: 5432, Closed: true}, false},
		{&agentpb.ExternalPort{HostPort: 25432, ContainerPort: 5432}, true},
	} {
		before := rt.runs.Load()
		msg := runMsg("r"+strconv.Itoa(i), "ins_db")
		msg.GetRun().ExternalPorts = []*agentpb.ExternalPort{tc.port}
		res := d.run(context.Background(), "r"+strconv.Itoa(i), msg)
		if started := rt.runs.Load() > before; res.GetOk() != tc.start || started != tc.start {
			t.Fatalf("%d: result %v started %v", i, res, started)
		}
	}
}
