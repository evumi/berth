//go:build docker

package eastwest

// End to end on this host without touching its iptables: two docker:dind containers
// (privileged: test infrastructure only) stand in for two nodes on a shared "mesh" network.
// Node B runs a backend published on its mesh address, the way the agent publishes instances.
// Node A runs the agent's east-west code path for real (Manager + DockerAPI + Isolator, with
// iptables executed inside A's network namespace through the Docker exec API) and user
// containers of two environments (two orgs).

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

const busyboxImage = "busybox:1.37"

// dindImage is the node's Docker; BERTH_TEST_DIND_IMAGE runs the suite against another version
// (docker:27-dind: before Docker 28 blocked direct routing to containers itself).
var dindImage = func() string {
	if v := os.Getenv("BERTH_TEST_DIND_IMAGE"); v != "" {
		return v
	}
	return "docker:29-dind"
}()

var testLabels = map[string]string{"berth.test": "1"}

// dindExec runs argv inside a dind container (its network namespace is the "node").
type dindExec struct {
	cli *client.Client
	ctr string
}

func (d dindExec) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	ex, err := d.cli.ExecCreate(ctx, d.ctr, client.ExecCreateOptions{
		Cmd: append([]string{name}, args...), AttachStdin: stdin != nil, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return nil, err
	}
	att, err := d.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return nil, err
	}
	defer att.Close()
	if stdin != nil {
		if _, err := att.Conn.Write(stdin); err != nil {
			return nil, err
		}
		_ = att.CloseWrite()
	}
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, att.Reader)
	for i := 0; i < 50; i++ {
		ins, err := d.cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
		if err != nil {
			return out.Bytes(), err
		}
		if !ins.Running {
			if ins.ExitCode != 0 {
				return out.Bytes(), fmt.Errorf("%s: exit %d: %s", name, ins.ExitCode, strings.TrimSpace(out.String()))
			}
			return out.Bytes(), nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return out.Bytes(), errors.New("exec did not finish")
}

type node struct {
	name string
	ip   netip.Addr // address on the mesh network
	cli  *client.Client
	host string // DOCKER_HOST
}

func pull(ctx context.Context, t *testing.T, cli *client.Client, image string) {
	t.Helper()
	if _, err := cli.ImageInspect(ctx, image); err == nil {
		return
	}
	resp, err := cli.ImagePull(ctx, image, client.ImagePullOptions{})
	if err != nil {
		t.Skipf("pull %s: %v", image, err)
	}
	defer resp.Close()
	if err := resp.Wait(ctx); err != nil {
		t.Skipf("pull %s: %v", image, err)
	}
}

func startNode(ctx context.Context, t *testing.T, cli *client.Client, name, netName string) *node {
	t.Helper()
	apiPort, _ := network.PortFrom(2375, network.TCP)
	_, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{
			Image: dindImage, Env: []string{"DOCKER_TLS_CERTDIR="}, Labels: testLabels,
			ExposedPorts: network.PortSet{apiPort: {}},
		},
		HostConfig: &container.HostConfig{
			Privileged:   true,
			NetworkMode:  container.NetworkMode(netName),
			PortBindings: network.PortMap{apiPort: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.Background(), name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	if _, err := cli.ContainerStart(ctx, name, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	host := "tcp://127.0.0.1:" + ins.Container.NetworkSettings.Ports[apiPort][0].HostPort
	nc, err := client.New(client.WithHost(host), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	up := false
	for i := 0; i < 120 && !up; i++ {
		_, err := nc.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
		up = err == nil
		if !up {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if !up {
		t.Fatalf("dind %s did not start", name)
	}
	return &node{name: name, ip: ins.Container.NetworkSettings.Networks[netName].IPAddress, cli: nc, host: host}
}

// runtimeFor builds the agent's container runtime against a node's dockerd.
func runtimeFor(ctx context.Context, t *testing.T, n *node, backendIP string) *docker.Runtime {
	t.Helper()
	t.Setenv("DOCKER_HOST", n.host)
	rt, err := docker.New(ctx, docker.Options{BackendIP: backendIP, ExtraLabels: testLabels})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close() })
	return rt
}

// run starts a one-off busybox container on netName and returns its exit code and output.
func run(ctx context.Context, t *testing.T, cli *client.Client, netName string, argv ...string) (int, string) {
	t.Helper()
	cfg := &container.Config{Image: busyboxImage, Cmd: argv, Labels: testLabels}
	hc := &container.HostConfig{NetworkMode: container.NetworkMode(netName)}
	res, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: cfg, HostConfig: hc})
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
	var code int
	select {
	case st := <-wr.Result:
		code = int(st.StatusCode)
	case err := <-wr.Error:
		t.Fatal(err)
	}
	logs, err := cli.ContainerLogs(ctx, res.ID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, logs)
	return code, strings.TrimSpace(out.String())
}

func fetch(ctx context.Context, t *testing.T, cli *client.Client, netName, url string) (bool, string) {
	code, out := run(ctx, t, cli, netName, "wget", "-q", "-T", "3", "-O", "-", url)
	return code == 0, out
}

func hostAddrsOf(ex dindExec) func() ([]netip.Addr, error) {
	return func() ([]netip.Addr, error) {
		out, err := ex.Run(context.Background(), nil, "ip", "-o", "addr", "show")
		if err != nil {
			return nil, err
		}
		var addrs []netip.Addr
		for _, l := range strings.Split(string(out), "\n") {
			f := strings.Fields(l)
			if len(f) >= 4 && (f[2] == "inet" || f[2] == "inet6") {
				if p, err := netip.ParsePrefix(f[3]); err == nil {
					addrs = append(addrs, p.Addr())
				}
			}
		}
		return addrs, nil
	}
}

func TestEastWestTwoNodes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	host, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Skip(err)
	}
	defer host.Close()
	if _, err := host.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Skip(err)
	}
	pull(ctx, t, host, dindImage)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	runID := hex.EncodeToString(b)

	// The "mesh": a plain test network between the two dind nodes. Its subnet plays the role
	// of 100.64.0.0/10 for the isolation rules (a real 100.64/10 bridge here would collide
	// with the host's tailscale).
	meshName := "berth-test-ewmesh-" + runID
	nr, err := host.NetworkCreate(ctx, meshName, client.NetworkCreateOptions{Driver: "bridge", Labels: testLabels})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = host.NetworkRemove(context.Background(), nr.ID, client.NetworkRemoveOptions{}) })
	ni, err := host.NetworkInspect(ctx, nr.ID, client.NetworkInspectOptions{})
	if err != nil || len(ni.Network.IPAM.Config) == 0 {
		t.Fatalf("mesh network: %v", err)
	}
	meshRange := ni.Network.IPAM.Config[0].Subnet

	nodeA := startNode(ctx, t, host, "berth-test-ew-a-"+runID, meshName)
	nodeB := startNode(ctx, t, host, "berth-test-ew-b-"+runID, meshName)
	t.Logf("mesh %s, node A %s, node B %s", meshRange, nodeA.ip, nodeB.ip)
	for _, n := range []*node{nodeA, nodeB} {
		pull(ctx, t, n.cli, busyboxImage)
	}
	pull(ctx, t, nodeA.cli, DefaultImage)

	// Node B: env X's "db" (an HTTP server is enough to show TCP forwarding), published on
	// B's mesh address by the agent's runtime, as for every instance.
	rtB := runtimeFor(ctx, t, nodeB, nodeB.ip.String())
	envX, envY := "envx"+runID, "envy"+runID
	netX, netY := "berth-"+envX, "berth-"+envY
	if err := rtB.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netX, Labels: map[string]string{"berth.org": "org_x", "berth.env": envX}}); err != nil {
		t.Fatal(err)
	}
	db, err := rtB.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "ins_db" + runID, Image: busyboxImage, Name: "berth-db-ins_db" + runID,
		Network: netX, NetworkAliases: []string{"db"}, ContainerPort: 8080,
		Command: []string{"httpd", "-f", "-p", "8080", "-h", "/etc"},
		Labels:  map[string]string{"berth.org": "org_x", "berth.env": envX},
	})
	if err != nil {
		t.Fatal(err)
	}
	backend := netip.MustParseAddrPort(db.GetBackendAddr())
	if backend.Addr() != nodeB.ip {
		t.Fatalf("instance published on %s, want only the backend IP %s", backend, nodeB.ip)
	}
	ins, err := nodeB.cli.ContainerInspect(ctx, db.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, bs := range ins.Container.HostConfig.PortBindings {
		for _, pb := range bs {
			if pb.HostIP != nodeB.ip {
				t.Fatalf("port bound on %v", pb.HostIP)
			}
		}
	}
	dbHostname := strings.TrimSpace(ins.Container.Config.Hostname)

	// Node A: networks of env X (org X) and env Y (org Y), created by the agent's runtime.
	rtA := runtimeFor(ctx, t, nodeA, nodeA.ip.String())
	for _, n := range []struct{ name, org, env string }{{netX, "org_x", envX}, {netY, "org_y", envY}} {
		if err := rtA.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: n.name, Labels: map[string]string{"berth.org": n.org, "berth.env": n.env}}); err != nil {
			t.Fatal(err)
		}
	}
	gwX := ""
	if nx, err := nodeA.cli.NetworkInspect(ctx, netX, client.NetworkInspectOptions{}); err == nil {
		if nx.Network.Options[BridgeOption] != docker.BridgeName(netX) {
			t.Fatalf("bridge name %q, want %q", nx.Network.Options[BridgeOption], docker.BridgeName(netX))
		}
		gwX = nx.Network.IPAM.Config[0].Gateway.String()
	}
	dockerAPIonA := "http://" + nodeA.ip.String() + ":2375/_ping"

	// Before the agent programs anything, a user container reaches everything: the baseline
	// that makes the checks below meaningful.
	if ok, _ := fetch(ctx, t, nodeA.cli, netX, "http://"+backend.String()+"/hostname"); !ok {
		t.Fatal("baseline: the backend is not reachable at all")
	}
	if ok, out := fetch(ctx, t, nodeA.cli, netX, dockerAPIonA); !ok || out != "OK" {
		t.Fatalf("baseline: node A's dockerd not reachable (%v %q)", ok, out)
	}

	ex := dindExec{cli: host, ctr: nodeA.name}
	m := New(Config{
		Docker:      DockerAPI{Client: nodeA.cli},
		Isolator:    &Isolator{Exec: ex},
		StateFile:   t.TempDir() + "/state.json",
		HostAddrs:   hostAddrsOf(ex),
		MeshRanges:  []netip.Prefix{meshRange},
		ExtraLabels: testLabels,
		Log:         quiet(),
	})
	m.Init(ctx)
	if ok, why := m.Isolation(); !ok {
		t.Fatalf("isolation: %s", why)
	}
	// db has two backends: a dead one first (closed port on B) and the real one, so every
	// request that works shows the connect retry on the next backend.
	dead := netip.AddrPortFrom(nodeB.ip, 1)
	res, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "0000000000000001-a", Envs: []*agentpb.EnvProxy{{
		EnvId: envX, Network: netX, Labels: map[string]string{LabelOrg: "org_x", LabelProject: "prj_x", LabelEnv: envX},
		Services: []*agentpb.ProxiedService{{Alias: "db", Port: 8080, Backends: []string{dead.String(), backend.String()}}},
	}}})
	if err != nil || !res.GetIsolation() {
		t.Fatalf("apply: %v %v", res, err)
	}
	rules, _ := ex.Run(ctx, nil, "iptables", "-S", "BERTH-ISO-FWD")
	t.Logf("node A rules:\n%s", rules)
	proxy, _ := m.cfg.Docker.ListProxies(ctx)
	if len(proxy) != 1 || proxy[0].Name != ProxyName(envX, 0) || proxy[0].Labels[LabelOrg] != "org_x" {
		t.Fatalf("proxies = %+v", proxy)
	}
	proxyIP := proxy[0].IPs[netX]

	// 1. env X reaches its db on node B by slug, through the proxy, every time.
	for i := 0; i < 4; i++ {
		ok, out := fetch(ctx, t, nodeA.cli, netX, "http://db:8080/hostname")
		if !ok || out != dbHostname {
			t.Fatalf("env X -> db:8080 (attempt %d): ok=%v out=%q", i, ok, out)
		}
	}
	// 2. ...but not the backend directly: only the proxy may.
	if ok, _ := fetch(ctx, t, nodeA.cli, netX, "http://"+backend.String()+"/hostname"); ok {
		t.Fatal("a user container reached the remote backend directly")
	}
	// 3. Host addresses are closed: node A's dockerd on its mesh IP and the bridge gateway.
	if ok, _ := fetch(ctx, t, nodeA.cli, netX, dockerAPIonA); ok {
		t.Fatal("a user container reached node A's dockerd on the mesh address")
	}
	if gwX != "" {
		if ok, _ := fetch(ctx, t, nodeA.cli, netX, "http://"+gwX+":2375/_ping"); ok {
			t.Fatal("a user container reached node A's dockerd on the bridge gateway")
		}
	}
	// 4. Env Y (another org) on the same node: no slug, no proxy, no backend.
	if ok, _ := fetch(ctx, t, nodeA.cli, netY, "http://db:8080/hostname"); ok {
		t.Fatal("env Y resolved env X's db")
	}
	if ok, _ := fetch(ctx, t, nodeA.cli, netY, "http://"+proxyIP.String()+":8080/hostname"); ok {
		t.Fatal("env Y reached env X's proxy")
	}
	if ok, _ := fetch(ctx, t, nodeA.cli, netY, "http://"+backend.String()+"/hostname"); ok {
		t.Fatal("env Y reached env X's backend")
	}
	// 5. A container outside Berth's networks is not affected (the rules are scoped to
	// Berth bridges): it still reaches dockerd.
	if ok, _ := fetch(ctx, t, nodeA.cli, "bridge", dockerAPIonA); !ok {
		t.Fatal("the rules leaked onto a non-Berth network")
	}

	// 6. New set: db loses its dead backend (HAProxy reloads in place) and a second service on
	// the same port needs a second proxy container (one address per container and network).
	before := proxy[0].ID
	if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "0000000000000002-a", Envs: []*agentpb.EnvProxy{{
		EnvId: envX, Network: netX, Labels: map[string]string{LabelOrg: "org_x", LabelProject: "prj_x", LabelEnv: envX},
		Services: []*agentpb.ProxiedService{
			{Alias: "db", Port: 8080, Backends: []string{backend.String()}},
			{Alias: "cache", Port: 8080, Backends: []string{backend.String()}},
		},
	}}}); err != nil {
		t.Fatal(err)
	}
	ps, _ := m.cfg.Docker.ListProxies(ctx)
	names := map[string]string{}
	for _, p := range ps {
		names[p.Name] = p.ID
	}
	if len(ps) != 2 || names[ProxyName(envX, 1)] == "" {
		t.Fatalf("proxies = %+v", ps)
	}
	for _, alias := range []string{"db", "cache"} {
		if ok, out := fetch(ctx, t, nodeA.cli, netX, "http://"+alias+":8080/hostname"); !ok || out != dbHostname {
			rules, _ := ex.Run(ctx, nil, "iptables", "-S", "BERTH-ISO-FWD")
			for _, p := range ps {
				lr, _ := nodeA.cli.ContainerLogs(ctx, p.ID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
				var lb bytes.Buffer
				_, _ = stdcopy.StdCopy(&lb, &lb, lr)
				t.Logf("%s %v:\n%s", p.Name, p.IPs, lb.String())
			}
			t.Fatalf("env X -> %s:8080 after the update: ok=%v out=%q\n%s", alias, ok, out, rules)
		}
	}
	t.Logf("db proxy kept its container: %v (cache sorts first, so slot 0 changed aliases and was replaced)", names[ProxyName(envX, 0)] == before)

	// 7. The env is no longer listed: its proxies go, the slugs stop resolving.
	if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "0000000000000003-b"}); err != nil {
		t.Fatal(err)
	}
	if ps, _ := m.cfg.Docker.ListProxies(ctx); len(ps) != 0 {
		t.Fatalf("proxies left: %+v", ps)
	}
	if ok, _ := fetch(ctx, t, nodeA.cli, netX, "http://db:8080/hostname"); ok {
		t.Fatal("db still reachable after its proxy was removed")
	}
}
