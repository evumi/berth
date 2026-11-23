//go:build docker

package eastwest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// Database external access end to end, inside a docker:dind "node" (never the host's
// iptables): the agent's runtime publishes an external port, the Manager writes BERTH-EXTERNAL
// in the node's namespace, and clients on the network outside the node stand for the internet.
// Only allowed sources connect; tenants' containers on the node never reach the port through
// the node's own address; a live allowlist change and an open allowlist work.
func TestExternalAllowlistDind(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	host, err := client.New(client.FromEnv)
	if err != nil {
		t.Skip(err)
	}
	defer host.Close()
	if _, err := host.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Skip(err)
	}
	pull(ctx, t, host, nodeImage())
	pull(ctx, t, host, busyboxImage)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	runID := hex.EncodeToString(b)

	pubName := "berth-test-extpub-" + runID
	subnet := publicNetwork(ctx, t, host, pubName)
	// Two "internet" clients at fixed addresses near the end of the subnet.
	allowedIP, deniedIP := nthAddr(subnet, 200), nthAddr(subnet, 201)

	nodeA := startNode(ctx, t, host, "berth-test-ext-a-"+runID, pubName)
	pull(ctx, t, nodeA.cli, busyboxImage)
	rt := runtimeFor(ctx, t, nodeA, "127.0.0.1")
	envX, envY := "envx"+runID, "envy"+runID
	netX, netY := "berth-"+envX, "berth-"+envY
	for _, n := range []struct{ name, org, env string }{{netX, "org_x", envX}, {netY, "org_y", envY}} {
		if err := rt.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: n.name, Labels: map[string]string{"berth.org": n.org, "berth.env": n.env}}); err != nil {
			t.Fatal(err)
		}
	}

	ex := dindExec{cli: host, ctr: nodeA.name}
	m := New(Config{
		Docker: nodeAPI(nodeA.cli), External: nodeAPI(nodeA.cli),
		ExternalStateFile: t.TempDir() + "/external.json",
		Isolator:          nodeIsolator(ex), StateFile: t.TempDir() + "/state.json",
		HostAddrs: hostAddrsOf(ex), ExtraLabels: testLabels, Log: quiet(),
	})
	m.Init(ctx)
	if ok, why := m.Isolation(); !ok && !strings.HasPrefix(why, "partial") {
		t.Fatalf("isolation: %s", why)
	}

	// The "database": an HTTP server on 8080, published externally on 25080 for one source.
	const hostPort = 25080
	ports := []*agentpb.ExternalPort{{ContainerPort: 8080, HostPort: hostPort, AllowCidrs: []string{allowedIP.String() + "/32"}}}
	inst := "ins_db" + runID
	done, err := m.PrepareExternal(ctx, inst, netX, ports)
	if err != nil {
		t.Fatal(err)
	}
	db, err := rt.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: inst, Image: busyboxImage, Name: "berth-db-" + inst,
		Network: netX, NetworkAliases: []string{"db"}, ContainerPort: 8080,
		Command: []string{"httpd", "-f", "-p", "8080", "-h", "/etc"},
		Labels:  map[string]string{"berth.org": "org_x", "berth.env": envX}, ExternalPorts: ports,
	})
	done()
	if err != nil {
		t.Fatal(err)
	}
	if len(db.GetExternalHostPorts()) != 1 {
		t.Fatalf("external ports not published: %v", db)
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, why, n := m.ExternalAllowlist(); !ok || n != 1 {
		t.Fatalf("external allowlist: %v %q %d", ok, why, n)
	}
	fwdTable, _ := nodeEngine.FirewallHook()
	rules, _ := ex.Run(ctx, nil, "iptables", "-t", fwdTable, "-S", ChainExternal)
	t.Logf("node rules:\n%s", rules)

	url := "http://" + nodeA.ip.String() + ":25080/hostname"
	from := func(ip netip.Addr) bool {
		code, _ := runAt(ctx, t, host, pubName, ip, "wget", "-q", "-T", "3", "-O", "-", url)
		return code == 0
	}
	// 1. Only the allowed source connects from outside.
	if !from(allowedIP) {
		t.Fatal("the allowed source cannot connect")
	}
	if from(deniedIP) {
		t.Fatal("a source outside the allowlist connected")
	}
	// 2. No tenant container on the node gets a path through the node's own address: another
	// org's env, and the database's own env (which has the slug for that).
	for _, n := range []string{netY, netX} {
		if ok, _ := fetch(ctx, t, nodeA.cli, n, url); ok {
			t.Fatalf("a container on %s reached the external port through the node address", n)
		}
	}
	if gw := gateway(ctx, t, nodeA.cli, netY); gw != "" {
		if ok, _ := fetch(ctx, t, nodeA.cli, netY, "http://"+gw+":25080/hostname"); ok {
			t.Fatal("env Y reached the external port through its bridge gateway")
		}
	}
	if ok, _ := fetch(ctx, t, nodeA.cli, netX, "http://db:8080/hostname"); !ok {
		t.Fatal("the internal connection by slug broke")
	}
	// 3. Live allowlist change: the other source now, without a restart.
	if err := m.SetExternalAllowlist(ctx, &agentpb.SetExternalAllowlist{InstanceId: inst, ContainerId: db.GetContainerId(),
		ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 8080, HostPort: hostPort, AllowCidrs: []string{deniedIP.String() + "/32"}}}}); err != nil {
		t.Fatal(err)
	}
	if from(allowedIP) || !from(deniedIP) {
		t.Fatal("the new allowlist is not in force")
	}
	// 4. An empty allowlist opens the port to every source (the API warns about it).
	if err := m.SetExternalAllowlist(ctx, &agentpb.SetExternalAllowlist{InstanceId: inst, ContainerId: db.GetContainerId(),
		ExternalPorts: []*agentpb.ExternalPort{{ContainerPort: 8080, HostPort: hostPort}}}); err != nil {
		t.Fatal(err)
	}
	if !from(allowedIP) || !from(deniedIP) {
		t.Fatal("an empty allowlist must let every source in")
	}
	// ...still not the node's tenants.
	if ok, _ := fetch(ctx, t, nodeA.cli, netY, url); ok {
		t.Fatal("env Y reached the open external port through the node address")
	}
}

func nthAddr(p netip.Prefix, n int) netip.Addr {
	a := p.Masked().Addr()
	for range n {
		a = a.Next()
	}
	return a
}

func gateway(ctx context.Context, t *testing.T, cli *client.Client, netName string) string {
	n, err := cli.NetworkInspect(ctx, netName, client.NetworkInspectOptions{})
	if err != nil || len(n.Network.IPAM.Config) == 0 {
		return ""
	}
	return n.Network.IPAM.Config[0].Gateway.String()
}

// publicNetwork creates the test's "internet": a bridge network on the outer Docker whose
// subnet is configured explicitly, which Docker requires before a container may ask for a
// fixed address on it. Docker picks a free subnet first; the network is then made again with
// that subnet spelled out, and once more from the start when another network took the
// subnet in between. It returns the subnet; the network goes with the test.
func publicNetwork(ctx context.Context, t *testing.T, host *client.Client, name string) netip.Prefix {
	t.Helper()
	var last error
	for range 5 {
		probe, err := host.NetworkCreate(ctx, name, client.NetworkCreateOptions{Driver: "bridge", Labels: testLabels})
		if err != nil {
			t.Fatal(err)
		}
		ni, err := host.NetworkInspect(ctx, probe.ID, client.NetworkInspectOptions{})
		if _, rerr := host.NetworkRemove(ctx, probe.ID, client.NetworkRemoveOptions{}); rerr != nil {
			t.Fatal(rerr)
		}
		if err != nil || len(ni.Network.IPAM.Config) == 0 {
			t.Fatalf("network: %v", err)
		}
		subnet := ni.Network.IPAM.Config[0].Subnet
		nr, err := host.NetworkCreate(ctx, name, client.NetworkCreateOptions{
			Driver: "bridge", Labels: testLabels,
			IPAM: &network.IPAM{Config: []network.IPAMConfig{{Subnet: subnet}}},
		})
		if err != nil {
			last = err
			continue
		}
		t.Cleanup(func() { _, _ = host.NetworkRemove(context.Background(), nr.ID, client.NetworkRemoveOptions{}) })
		return subnet
	}
	t.Fatalf("public network: %v", last)
	return netip.Prefix{}
}

// runAt is run with a fixed address on netName.
func runAt(ctx context.Context, t *testing.T, cli *client.Client, netName string, ip netip.Addr, argv ...string) (int, string) {
	t.Helper()
	res, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     &container.Config{Image: busyboxImage, Cmd: argv, Labels: testLabels},
		HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(netName)},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
			netName: {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: ip}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = cli.ContainerRemove(context.Background(), res.ID, client.ContainerRemoveOptions{Force: true})
	}()
	if _, err := cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	wr := cli.ContainerWait(ctx, res.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case st := <-wr.Result:
		return int(st.StatusCode), ""
	case err := <-wr.Error:
		t.Fatal(err)
	}
	return -1, ""
}
