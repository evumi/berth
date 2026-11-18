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

// A client on the node's L2 segment that routes the container subnet via the node and dials
// container-IP:container-port directly is not DNAT'd, so the external allowlist (matched on
// DNAT) never sees it; Docker before 28 forwards it. The isolation chain drops new connections
// into a Berth bridge that are not DNAT'd and do not come from the bridge itself. The normal
// paths keep working: the published external port from an allowed source, the backend address
// from another node (Traefik or an east-west proxy elsewhere) and from the node itself (Traefik
// and the edge on the host), and the slug within the environment. Run against Docker 27 and 29
// with BERTH_TEST_DIND_IMAGE=docker:27-dind / docker:29-dind.
func TestExternalDirectRouteBlockedDind(t *testing.T) {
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
	pubName := "berth-test-rtpub-" + runID
	nr, err := host.NetworkCreate(ctx, pubName, client.NetworkCreateOptions{Driver: "bridge", Labels: testLabels})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = host.NetworkRemove(context.Background(), nr.ID, client.NetworkRemoveOptions{}) })
	ni, err := host.NetworkInspect(ctx, nr.ID, client.NetworkInspectOptions{})
	if err != nil || len(ni.Network.IPAM.Config) == 0 {
		t.Fatalf("network: %v", err)
	}
	subnet := ni.Network.IPAM.Config[0].Subnet
	allowedIP, deniedIP := nthAddr(subnet, 200), nthAddr(subnet, 201)

	nodeA := startNode(ctx, t, host, "berth-test-rt-a-"+runID, pubName)
	ex := dindExec{cli: host, ctr: nodeA.name}
	v, _ := ex.Run(ctx, nil, string(nodeEngine), "version", "--format", "{{.Server.Version}}")
	t.Logf("node %s %s (%s)", nodeEngine, strings.TrimSpace(string(v)), nodeImage())
	pull(ctx, t, nodeA.cli, busyboxImage)
	// Backends are published on the node's address on the shared network (the mesh IP's
	// stand-in), as on a multi-node install.
	rt := runtimeFor(ctx, t, nodeA, nodeA.ip.String())
	envX := "envx" + runID
	netX := "berth-" + envX
	if err := rt.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netX, Labels: map[string]string{"berth.org": "org_x", "berth.env": envX}}); err != nil {
		t.Fatal(err)
	}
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
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	ins, err := nodeA.cli.ContainerInspect(ctx, db.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctrIP := ins.Container.NetworkSettings.Networks[netX].IPAddress
	xn, err := nodeA.cli.NetworkInspect(ctx, netX, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	xSubnet := xn.Network.IPAM.Config[0].Subnet
	backend := db.GetBackendAddr()
	t.Logf("db %s on %s, backend %s, node %s", ctrIP, xSubnet, backend, nodeA.ip)

	// A host next to the node, with a route to the container subnet via the node.
	viaNode := func(src netip.Addr, url string) bool {
		res, err := host.ContainerCreate(ctx, client.ContainerCreateOptions{
			Config: &container.Config{Image: busyboxImage, Labels: testLabels,
				Cmd: []string{"sh", "-c", "ip route add " + xSubnet.String() + " via " + nodeA.ip.String() + " && wget -q -T 3 -O - " + url}},
			HostConfig: &container.HostConfig{NetworkMode: container.NetworkMode(pubName), CapAdd: []string{"NET_ADMIN"}},
			NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{
				pubName: {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: src}},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			_, _ = host.ContainerRemove(context.Background(), res.ID, client.ContainerRemoveOptions{Force: true})
		}()
		if _, err := host.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		wr := host.ContainerWait(ctx, res.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
		select {
		case st := <-wr.Result:
			return st.StatusCode == 0
		case err := <-wr.Error:
			t.Fatal(err)
		}
		return false
	}
	pub := "http://" + nodeA.ip.String() + ":25080/hostname"
	direct := "http://" + ctrIP.String() + ":8080/hostname"

	// The external port: the allowlist decides.
	if !viaNode(allowedIP, pub) {
		t.Fatal("the allowed source cannot reach the external port")
	}
	if viaNode(deniedIP, pub) {
		t.Fatal("a denied source reached the external port")
	}
	// Direct routing to the container: never, whatever the source.
	if viaNode(deniedIP, direct) {
		t.Error("BYPASS: a source outside the allowlist reached the database by routing to the container IP")
	}
	if viaNode(allowedIP, direct) {
		t.Error("direct routing to a container IP must not be a path in at all")
	}
	// The backend address from another node (Traefik on another ingress, an east-west proxy).
	if !viaNode(deniedIP, "http://"+backend+"/hostname") {
		t.Error("the backend address is not reachable from another node")
	}
	// From the node itself (Traefik and the edge run on the host network).
	argv := nodeFetch("http://" + backend + "/hostname")
	if out, err := ex.Run(ctx, nil, argv[0], argv[1:]...); err != nil {
		t.Errorf("the backend address is not reachable from the node: %v %s", err, out)
	}
	// Within the environment, by slug.
	if ok, _ := fetch(ctx, t, nodeA.cli, netX, "http://db:8080/hostname"); !ok {
		t.Error("the internal connection by slug broke")
	}
	fwdTable, _ := nodeEngine.FirewallHook()
	rules, _ := ex.Run(ctx, nil, "iptables", "-t", fwdTable, "-S", ChainForward)
	t.Logf("BERTH-ISOLATION:\n%s", rules)

	// Removing the container removes its external rules at the next rewrite.
	if err := rt.RemoveContainer(ctx, db.GetContainerId()); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	out, _ := ex.Run(ctx, nil, "iptables", "-S", ChainExternal)
	out2, _ := ex.Run(ctx, nil, "iptables", "-S", ChainExternalInput)
	if strings.Contains(string(out)+string(out2), "25080") {
		t.Errorf("rules left after the container is gone:\n%s%s", out, out2)
	}
}
