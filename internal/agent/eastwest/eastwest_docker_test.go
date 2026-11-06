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
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/evumi/berth/internal/core"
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

// Nested daemons do not inherit the host's registry networking. Transfer the exact cached
// image via the Docker APIs so DNS/isolation assertions do not depend on a second image pull.
func seedImage(ctx context.Context, t *testing.T, host, target *client.Client, image string) string {
	t.Helper()
	pull(ctx, t, host, image)
	ins, err := host.ImageInspect(ctx, image)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := host.ImageSave(ctx, []string{image})
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	loaded, err := target.ImageLoad(ctx, archive, client.ImageLoadWithQuiet(true))
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Close()
	if _, err := io.Copy(io.Discard, loaded); err != nil {
		t.Fatal(err)
	}
	if _, err := target.ImageInspect(ctx, ins.ID); err != nil {
		t.Fatal(err)
	}
	return ins.ID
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
func runtimeFor(ctx context.Context, t *testing.T, n *node, backendIP string, pulledImages ...string) *docker.Runtime {
	t.Helper()
	t.Setenv("DOCKER_HOST", n.host)
	var ledger *docker.PullLedger
	if len(pulledImages) > 0 {
		entries := map[string]any{}
		for _, id := range pulledImages {
			entries[id] = map[string]any{"principals": []string{"*"}, "at": time.Now()}
		}
		data, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		path := t.TempDir() + "/pulls.json"
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		// These exact images were pulled anonymously by the outer daemon and transferred
		// unchanged above. Preserve that provenance in the fixture's agent pull ledger.
		ledger = docker.NewPullLedger(path, quiet())
	}
	rt, err := docker.New(ctx, docker.Options{BackendIP: backendIP, ExtraLabels: testLabels, Pulls: ledger})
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
	for _, kind := range []core.EnvKind{core.EnvProduction, core.EnvPreview} {
		t.Run(string(kind), func(t *testing.T) { testEastWestTwoNodes(t, kind) })
	}
}

func testEastWestTwoNodes(t *testing.T, kind core.EnvKind) {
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
	var busyboxID string
	for _, n := range []*node{nodeA, nodeB} {
		busyboxID = seedImage(ctx, t, host, n.cli, busyboxImage)
	}
	proxyImage := seedImage(ctx, t, host, nodeA.cli, DefaultImage)

	// Node B: env X's "db" (an HTTP server is enough to show TCP forwarding), published on
	// B's mesh address by the agent's runtime, as for every instance.
	rtB := runtimeFor(ctx, t, nodeB, nodeB.ip.String(), busyboxID)
	envX, envY := "envx"+runID, "envy"+runID
	netX, netY := "berth-"+envX, "berth-"+envY
	dnsEnv := core.Environment{ID: envX, Kind: kind, DNSCode: "abc234"}
	envOtherProject := "envproject" + runID
	netOtherProject := "berth-" + envOtherProject
	envPreview := "envpreview" + runID
	netPreview := "berth-" + envPreview
	if err := rtB.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netX, Labels: map[string]string{"berth.org": "org_x", "berth.env": envX}}); err != nil {
		t.Fatal(err)
	}
	db, err := rtB.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "ins_db" + runID, Image: busyboxImage, Name: "berth-db-ins_db" + runID,
		Network: netX, NetworkAliases: append([]string{"db"}, dnsEnv.ServiceHostnames("svc_db")...), ContainerPort: 8080,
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
	for _, n := range []struct{ name, org, env string }{{netX, "org_x", envX}, {netY, "org_y", envY}, {netPreview, "org_x", envPreview}, {netOtherProject, "org_x", envOtherProject}} {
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
		Image:       proxyImage,
		Docker:      DockerAPI{Client: nodeA.cli},
		Isolator:    &Isolator{Exec: ex},
		StateFile:   t.TempDir() + "/state.json",
		HostAddrs:   hostAddrsOf(ex),
		MeshRanges:  []netip.Prefix{meshRange},
		ExtraLabels: testLabels,
		// The steps below expect a replaced proxy gone at once.
		ReplaceGrace: -1,
		Log:          quiet(),
	})
	m.Init(ctx)
	if ok, why := m.Isolation(); !ok {
		t.Fatalf("isolation: %s", why)
	}
	// db has two backends: a dead one first (closed port on B) and the real one, so every
	// request that works shows the connect retry on the next backend.
	dead := netip.AddrPortFrom(nodeB.ip, 1)
	res, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "0000000000000001-a", Envs: []*agentpb.EnvProxy{{
		EnvId: envX, Network: netX, DnsCode: dnsEnv.DNSCode, EnvironmentKind: string(kind), Labels: map[string]string{LabelOrg: "org_x", LabelProject: "prj_x", LabelEnv: envX},
		Services: []*agentpb.ProxiedService{{Alias: "db", ServiceId: "svc_db", Port: 8080, Backends: []string{dead.String(), backend.String()}}},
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
	stableHost := dnsEnv.ServiceHostname("svc_db")
	for _, n := range []*node{nodeA, nodeB} {
		for _, hostname := range dnsEnv.ServiceHostnames("svc_db") {
			if ok, out := fetch(ctx, t, n.cli, netX, "http://"+hostname+":8080/hostname"); !ok || out != dbHostname {
				t.Fatalf("host %s from %s: ok=%v out=%q", hostname, n.name, ok, out)
			}
		}
	}
	// A known short address must grant neither DNS visibility nor direct-IP access
	// to another project in the same organization.
	for _, target := range []string{stableHost + ":8080", proxyIP.String() + ":8080", backend.String()} {
		if ok, _ := fetch(ctx, t, nodeA.cli, netOtherProject, "http://"+target+"/hostname"); ok {
			t.Fatal("another project reached the service")
		}
	}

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
	if ok, _ := fetch(ctx, t, nodeA.cli, netY, "http://"+stableHost+":8080/hostname"); ok {
		t.Fatal("env Y reached env X by its globally unique hostname")
	}
	if ok, _ := fetch(ctx, t, nodeA.cli, netPreview, "http://"+stableHost+":8080/hostname"); ok {
		t.Fatal("preview reached production by its stable hostname")
	}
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
	cache, err := rtB.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "ins_cache" + runID, Image: busyboxImage, Name: "berth-cache-ins_cache" + runID,
		Network: netX, NetworkAliases: append([]string{"cache"}, dnsEnv.ServiceHostnames("svc_cache")...), ContainerPort: 8080,
		Command: []string{"httpd", "-f", "-p", "8080", "-h", "/etc"},
		Labels:  map[string]string{"berth.org": "org_x", "berth.env": envX},
	})
	if err != nil {
		t.Fatal(err)
	}
	cacheInfo, err := nodeB.cli.ContainerInspect(ctx, cache.GetContainerId(), client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cacheHostname := strings.TrimSpace(cacheInfo.Container.Config.Hostname)
	if cacheHostname == dbHostname {
		t.Fatal("fixtures must be distinguishable")
	}
	before := proxy[0].ID
	if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "0000000000000002-a", Envs: []*agentpb.EnvProxy{{
		EnvId: envX, Network: netX, DnsCode: dnsEnv.DNSCode, EnvironmentKind: string(kind), Labels: map[string]string{LabelOrg: "org_x", LabelProject: "prj_x", LabelEnv: envX},
		Services: []*agentpb.ProxiedService{
			{Alias: "db", ServiceId: "svc_db", Port: 8080, Backends: []string{backend.String()}},
			{Alias: "cache", ServiceId: "svc_cache", Port: 8080, Backends: []string{cache.GetBackendAddr()}},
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
	for _, alias := range []string{"db", "cache", stableHost, dnsEnv.ServiceHostname("svc_cache"), core.ServiceHostname("svc_db", envX), core.ServiceHostname("svc_cache", envX)} {
		want := dbHostname
		if alias == "cache" || alias == dnsEnv.ServiceHostname("svc_cache") || alias == core.ServiceHostname("svc_cache", envX) {
			want = cacheHostname
		}
		if ok, out := fetch(ctx, t, nodeA.cli, netX, "http://"+alias+":8080/hostname"); !ok || out != want {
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
	if names[ProxyName(envX, 0)] != before {
		t.Fatal("db's proxy was recreated although only cache joined (in a slot of its own)")
	}
	// A replacement backend and a renamed display slug keep the exact same service hostname.
	if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "0000000000000003-a", Envs: []*agentpb.EnvProxy{{
		EnvId: envX, Network: netX, DnsCode: dnsEnv.DNSCode, EnvironmentKind: string(kind), Labels: map[string]string{LabelOrg: "org_x", LabelProject: "prj_x", LabelEnv: envX},
		Services: []*agentpb.ProxiedService{{Alias: "renamed-db", ServiceId: "svc_db", Port: 8080, Backends: []string{cache.GetBackendAddr()}}},
	}}}); err != nil {
		t.Fatal(err)
	}
	if ok, out := fetch(ctx, t, nodeA.cli, netX, "http://"+stableHost+":8080/hostname"); !ok || out != cacheHostname {
		t.Fatalf("replacement stable host: ok=%v out=%q", ok, out)
	}

	// 7. The env is no longer listed: its proxies go, the slugs stop resolving.
	if _, _, err := m.Apply(ctx, &agentpb.ApplyEnvProxies{Version: "0000000000000004-b"}); err != nil {
		t.Fatal(err)
	}
	if ps, _ := m.cfg.Docker.ListProxies(ctx); len(ps) != 0 {
		t.Fatalf("proxies left: %+v", ps)
	}
	if ok, _ := fetch(ctx, t, nodeA.cli, netX, "http://db:8080/hostname"); ok {
		t.Fatal("db still reachable after its proxy was removed")
	}
}
