//go:build docker

package eastwest

// The agent forwarder end to end, without touching this host's network: two docker:dind
// "nodes" as in eastwest_docker_test.go. The forwarder (netfwd listeners, the berth-vip dummy
// link, the vipdns resolver) must run in node A's network namespace, so this test binary is
// built again (static, CGO off), copied into node A and run there as a helper process
// (TestForwarderHelperProcess) that serves an eastwest.Manager with the real Forward wiring.
// The test drives it over the exec session's stdin/stdout, one JSON line per request, and
// creates the user containers with the agent's docker.Runtime whose Resolver asks the helper.

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/netfwd"
	"github.com/evumi/berth/internal/agent/vip"
	"github.com/evumi/berth/internal/agent/vipdns"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

const helperPrefix = "FWD:"

type helperReq struct {
	Op      string `json:"op"`
	Req     string `json:"req,omitempty"` // protojson ApplyEnvProxies
	Network string `json:"network,omitempty"`
	Key     string `json:"key,omitempty"`
	Addr    string `json:"addr,omitempty"`
}

type helperResp struct {
	Err    string          `json:"err,omitempty"`
	DNS    []string        `json:"dns,omitempty"`
	Opts   []string        `json:"opts,omitempty"`
	Search []string        `json:"search,omitempty"`
	Addr   string          `json:"addr,omitempty"`
	Raw    json.RawMessage `json:"legacy,omitempty"`
	OK     bool            `json:"ok"`
}

// TestForwarderHelperProcess is the helper's main inside node A (skipped otherwise).
func TestForwarderHelperProcess(t *testing.T) {
	if os.Getenv("BERTH_FWD_HELPER") != "1" {
		t.Skip("helper process only")
	}
	out := bufio.NewWriter(os.Stdout)
	reply := func(r helperResp) {
		b, _ := json.Marshal(r)
		fmt.Fprintf(out, "%s%s\n", helperPrefix, b)
		_ = out.Flush()
	}
	fail := func(err error) { reply(helperResp{Err: err.Error()}); os.Exit(1) }
	cli, err := client.New(client.FromEnv)
	if err != nil {
		fail(err)
	}
	mesh, err := netip.ParsePrefix(os.Getenv("BERTH_FWD_MESH"))
	if err != nil {
		fail(err)
	}
	graceMS, _ := strconv.Atoi(os.Getenv("BERTH_FWD_GRACE_MS"))
	dir := os.TempDir()
	rng := netip.MustParsePrefix(vip.DefaultRange)
	alloc, err := vip.NewAllocator(rng, filepath.Join(dir, "vips.json"))
	if err != nil {
		fail(err)
	}
	link, err := vip.NewNetlink(vip.DefaultLinkName)
	if err == nil {
		err = link.Ensure()
	}
	if err != nil {
		fail(fmt.Errorf("berth-vip: %w", err))
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	local := NewLocalBackends()
	fwd := netfwd.New(netfwd.Config{Log: log, Rewrite: local.Rewrite})
	defer fwd.Close()
	dns := vipdns.New(vipdns.Config{Log: log, Upstreams: func() []string { return vipdns.HostUpstreams("/etc/resolv.conf", "") }})
	defer dns.Close()
	api := nodeAPI(cli)
	m := New(Config{
		Image: os.Getenv("BERTH_FWD_IMAGE"), Docker: api, Containers: api, Isolator: nodeIsolator(HostExec{}),
		StateFile: filepath.Join(dir, "envproxies-state.json"), MeshRanges: []netip.Prefix{mesh},
		ExtraLabels: testLabels, ReplaceGrace: time.Duration(graceMS) * time.Millisecond, Log: log,
		Forward: &Forward{Routes: fwd, DNS: dns, Link: link, Alloc: alloc, Range: rng, Local: local,
			Fallback:      func() []netip.Addr { return vipdns.ContainerFallback("/etc/resolv.conf", "") },
			Options:       func() []string { return HostDNSOptions("/etc/resolv.conf") },
			HostListeners: ProcListeners, EngineDNS: !nodeEngine.EmbeddedDNS()},
	})
	ctx := context.Background()
	var held []net.Listener
	defer func() {
		for _, l := range held {
			_ = l.Close()
		}
	}()
	m.Init(ctx)
	reply(helperResp{OK: true})
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	for in.Scan() {
		var r helperReq
		if err := json.Unmarshal(in.Bytes(), &r); err != nil {
			reply(helperResp{Err: err.Error()})
			continue
		}
		var res helperResp
		switch r.Op {
		case "apply":
			req := &agentpb.ApplyEnvProxies{}
			if err := protojson.Unmarshal([]byte(r.Req), req); err != nil {
				res.Err = err.Error()
				break
			}
			ep, _, err := m.Apply(ctx, req)
			if err != nil {
				res.Err = err.Error()
			} else if !ep.GetIsolation() {
				res.Err = "isolation: " + ep.GetIsolationError()
			}
		case "refresh":
			if err := m.Refresh(ctx); err != nil {
				res.Err = err.Error()
			}
		case "dns":
			if rc := m.ContainerResolver(ctx, r.Network); rc != nil {
				for _, a := range rc.Servers {
					res.DNS = append(res.DNS, a.String())
				}
				res.Opts = rc.Options
				res.Search = rc.Search
			}
		case "vip":
			if a, ok := alloc.Lookup(r.Key); ok {
				res.Addr = a.String()
			}
		case "listen":
			// A host service on the wildcard address (Traefik's :80/:443, sshd's :22).
			l, err := net.Listen("tcp", r.Addr)
			if err != nil {
				res.Err = err.Error()
			} else {
				held = append(held, l)
			}
		case "rewrite":
			res.Addr = local.Rewrite(netip.MustParseAddrPort(r.Addr)).String()
		case "legacy":
			var parts []string
			lr, _ := m.LegacyResolvers(ctx)
			for _, e := range lr {
				b, _ := protojson.Marshal(e)
				parts = append(parts, string(b))
			}
			res.Raw = json.RawMessage("[" + strings.Join(parts, ",") + "]")
		default:
			res.Err = "unknown op " + r.Op
		}
		res.OK = res.Err == ""
		reply(res)
	}
}

// fwdHelper is the helper process running inside a node.
type fwdHelper struct {
	mu   sync.Mutex
	att  client.ExecAttachResult
	out  *bufio.Scanner
	logs *bytes.Buffer
}

func (h *fwdHelper) call(t *testing.T, r helperReq) helperResp {
	t.Helper()
	res, err := h.do(r)
	if err != nil {
		t.Fatalf("helper %s: %v\nhelper log:\n%s", r.Op, err, h.log())
	}
	return res
}

func (h *fwdHelper) log() string {
	logMu.Lock()
	defer logMu.Unlock()
	s := h.logs.String()
	if len(s) > 8000 {
		s = s[len(s)-8000:]
	}
	return s
}

func (h *fwdHelper) do(r helperReq) (helperResp, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, _ := json.Marshal(r)
	if _, err := h.att.Conn.Write(append(b, '\n')); err != nil {
		return helperResp{}, err
	}
	return h.read()
}

func (h *fwdHelper) read() (helperResp, error) {
	for h.out.Scan() {
		line, ok := strings.CutPrefix(h.out.Text(), helperPrefix)
		if !ok {
			continue
		}
		var res helperResp
		if err := json.Unmarshal([]byte(line), &res); err != nil {
			return res, err
		}
		if res.Err != "" {
			return res, errors.New(res.Err)
		}
		return res, nil
	}
	return helperResp{}, fmt.Errorf("helper exited: %v", h.out.Err())
}

func (h *fwdHelper) apply(t *testing.T, req *agentpb.ApplyEnvProxies) {
	t.Helper()
	b, err := protojson.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	h.call(t, helperReq{Op: "apply", Req: string(b)})
}

func (h *fwdHelper) resolver(t *testing.T) func(context.Context, string) *docker.ContainerResolver {
	return func(_ context.Context, network string) *docker.ContainerResolver {
		res, err := h.do(helperReq{Op: "dns", Network: network})
		if err != nil || len(res.DNS) == 0 {
			t.Errorf("helper dns for %s: %v", network, err)
			return nil
		}
		rc := &docker.ContainerResolver{Options: res.Opts, Search: res.Search}
		for _, a := range res.DNS {
			rc.Servers = append(rc.Servers, netip.MustParseAddr(a))
		}
		return rc
	}
}

func (h *fwdHelper) legacy(t *testing.T) []*agentpb.LegacyResolverEnv {
	t.Helper()
	res := h.call(t, helperReq{Op: "legacy"})
	var raws []json.RawMessage
	if err := json.Unmarshal(res.Raw, &raws); err != nil {
		t.Fatal(err)
	}
	var out []*agentpb.LegacyResolverEnv
	for _, r := range raws {
		e := &agentpb.LegacyResolverEnv{}
		if err := protojson.Unmarshal(r, e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

// buildHelper compiles this package's tests as a static binary for the nodes.
func buildHelper(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "ewhelper")
	cmd := exec.Command("go", "test", "-c", "-tags", "docker", "-o", out, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, b)
	}
	return out
}

func startHelper(ctx context.Context, t *testing.T, host *client.Client, n *node, bin string, env []string) *fwdHelper {
	t.Helper()
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "ewhelper", Mode: 0o755, Size: int64(len(data)), ModTime: time.Now()})
	_, _ = tw.Write(data)
	_ = tw.Close()
	if _, err := host.CopyToContainer(ctx, n.name, client.CopyToContainerOptions{DestinationPath: "/usr/local/bin", Content: &buf}); err != nil {
		t.Fatal(err)
	}
	ex, err := host.ExecCreate(ctx, n.name, client.ExecCreateOptions{
		Cmd: []string{"/usr/local/bin/ewhelper", "-test.run", "^TestForwarderHelperProcess$"},
		Env: append(helperEnv(), env...), AttachStdin: true, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	att, err := host.ExecAttach(context.Background(), ex.ID, client.ExecAttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(att.Close)
	pr, pw := io.Pipe()
	logs := &bytes.Buffer{}
	h := &fwdHelper{att: att, logs: logs, out: bufio.NewScanner(pr)}
	go func() {
		_, err := stdcopy.StdCopy(pw, lockedWriter{logs}, att.Reader)
		_ = pw.CloseWithError(err)
	}()
	// Started: the first reply comes after Init (iptables, VIP link, DNS).
	if _, err := h.read(); err != nil {
		t.Fatalf("helper start: %v\n%s", err, h.log())
	}
	return h
}

// helperEnv selects the node's engine for the helper: nodeEngine is read from the environment,
// and a Podman node serves its API on TCP only.
func helperEnv() []string {
	env := []string{"BERTH_FWD_HELPER=1"}
	if nodeEngine == engine.Podman {
		env = append(env, "BERTH_TEST_NODE_ENGINE="+string(nodeEngine), "DOCKER_HOST=tcp://127.0.0.1:2375")
	}
	return env
}

// lockedWriter appends the helper's stderr to its log, which a failing call prints.
type lockedWriter struct{ b *bytes.Buffer }

var logMu sync.Mutex

func (w lockedWriter) Write(p []byte) (int, error) {
	logMu.Lock()
	defer logMu.Unlock()
	return w.b.Write(p)
}

// execIn runs argv in a running container and returns its exit code and output.
func execIn(ctx context.Context, cli *client.Client, ctr string, argv ...string) (int, string) {
	ex, err := cli.ExecCreate(ctx, ctr, client.ExecCreateOptions{Cmd: argv, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return -1, err.Error()
	}
	att, err := cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return -1, err.Error()
	}
	defer att.Close()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, att.Reader)
	for range 100 {
		ins, err := cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
		if err != nil {
			return -1, err.Error()
		}
		if !ins.Running {
			return ins.ExitCode, strings.TrimSpace(out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	return -1, "exec did not finish"
}

func get(ctx context.Context, cli *client.Client, ctr, url string) (bool, string) {
	code, out := execIn(ctx, cli, ctr, "wget", "-q", "-T", "3", "-O", "-", url)
	return code == 0, out
}

func TestForwarderTwoNodes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
	bin := buildHelper(t)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	runID := hex.EncodeToString(b)

	meshName := "berth-test-fwmesh-" + runID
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
	nodeA := startNode(ctx, t, host, "berth-test-fw-a-"+runID, meshName)
	nodeB := startNode(ctx, t, host, "berth-test-fw-b-"+runID, meshName)
	var busyboxID string
	for _, n := range []*node{nodeA, nodeB} {
		busyboxID = seedImage(ctx, t, host, n.cli, busyboxImage)
	}
	proxyImage := seedImage(ctx, t, host, nodeA.cli, DefaultImage)
	const grace = 2 * time.Second
	h := startHelper(ctx, t, host, nodeA, bin, []string{
		"BERTH_FWD_MESH=" + meshRange.String(), "BERTH_FWD_IMAGE=" + proxyImage,
		"BERTH_FWD_GRACE_MS=" + strconv.Itoa(int(grace/time.Millisecond)),
	})

	envX, envY := "fwx"+runID, "fwy"+runID
	netX, netY := "berth-"+envX, "berth-"+envY
	httpd := []string{"httpd", "-f", "-p", "8080", "-h", "/etc"}
	labelsX := map[string]string{"berth.org": "org_x", "berth.env": envX}

	// Node B: env X's db, published on B's mesh address.
	rtB := runtimeWith(ctx, t, nodeB, nodeB.ip.String(), nil, busyboxID)
	if err := rtB.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netX, Labels: labelsX}); err != nil {
		t.Fatal(err)
	}
	db, err := rtB.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "ins_db" + runID, Image: busyboxImage, Name: "berth-db-" + runID,
		Network: netX, NetworkAliases: []string{"db"}, ContainerPort: 8080, Command: httpd, Labels: labelsX})
	if err != nil {
		t.Fatal(err)
	}
	dbIns, _ := nodeB.cli.ContainerInspect(ctx, db.GetContainerId(), client.ContainerInspectOptions{})
	dbHostname := strings.TrimSpace(dbIns.Container.Config.Hostname)

	// Node A: the agent's runtime with the forwarder's resolver.
	rtA := runtimeWith(ctx, t, nodeA, nodeA.ip.String(), h.resolver(t), busyboxID)
	for _, n := range []struct{ name, org, env string }{{netX, "org_x", envX}, {netY, "org_y", envY}} {
		if err := rtA.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: n.name, Labels: map[string]string{"berth.org": n.org, "berth.env": n.env}}); err != nil {
			t.Fatal(err)
		}
	}
	// A local backend of env X on node A (a Redis member here would be listed like this).
	local, err := rtA.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "ins_local" + runID, Image: busyboxImage, Name: "berth-local-" + runID,
		Network: netX, NetworkAliases: []string{"localalias"}, ContainerPort: 8080, Command: httpd, Labels: labelsX})
	if err != nil {
		t.Fatal(err)
	}
	localIns, _ := nodeA.cli.ContainerInspect(ctx, local.GetContainerId(), client.ContainerInspectOptions{})
	localHostname := strings.TrimSpace(localIns.Container.Config.Hostname)
	sleeper := []string{"sleep", "3600"}
	clientX, err := rtA.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "ins_cx" + runID, Image: busyboxImage, Name: "berth-cx-" + runID,
		Network: netX, Command: sleeper, Labels: labelsX})
	if err != nil {
		t.Fatal(err)
	}
	clientY, err := rtA.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "ins_cy" + runID, Image: busyboxImage, Name: "berth-cy-" + runID,
		Network: netY, Command: sleeper, Labels: map[string]string{"berth.org": "org_y", "berth.env": envY}})
	if err != nil {
		t.Fatal(err)
	}
	nx, _ := nodeA.cli.NetworkInspect(ctx, netX, client.NetworkInspectOptions{})
	gwX := nx.Network.IPAM.Config[0].Gateway
	// The containers' DNS server: the gateway, or on Podman (aardvark-dns holds the gateway's
	// port 53) the network's own address on berth-vip.
	dnsX := gwX
	if !nodeEngine.EmbeddedDNS() {
		dnsX = netip.MustParseAddr(h.call(t, helperReq{Op: "vip", Key: dnsVIPKey(netX)}).Addr)
		if dnsY := h.call(t, helperReq{Op: "vip", Key: dnsVIPKey(netY)}).Addr; !netip.MustParsePrefix(vip.DefaultRange).Contains(dnsX) || dnsY == dnsX.String() {
			t.Fatalf("DNS addresses: env X %s, env Y %s", dnsX, dnsY)
		}
	}
	cx, _ := nodeA.cli.ContainerInspect(ctx, clientX.GetContainerId(), client.ContainerInspectOptions{})
	if cx.Container.Config.Labels[docker.LabelResolver] != docker.ResolverAgent || len(cx.Container.HostConfig.DNS) == 0 || cx.Container.HostConfig.DNS[0] != dnsX {
		t.Fatalf("client X: labels %v DNS %v (want %s)", cx.Container.Config.Labels, cx.Container.HostConfig.DNS, dnsX)
	}

	apply := func(ver string) {
		t.Helper()
		h.apply(t, &agentpb.ApplyEnvProxies{Version: ver, Envs: []*agentpb.EnvProxy{
			{EnvId: envX, Network: netX, Labels: map[string]string{LabelOrg: "org_x", LabelProject: "prj_x", LabelEnv: envX}, Services: []*agentpb.ProxiedService{
				{Alias: "db", ServiceId: "svc_db", Port: 8080, Backends: []string{netip.AddrPortFrom(nodeB.ip, 1).String(), db.GetBackendAddr()}},
				{Alias: "localsvc", Port: 8080, Backends: []string{local.GetBackendAddr()}},
			}},
			{EnvId: envY, Network: netY, Labels: map[string]string{LabelOrg: "org_y", LabelProject: "prj_y", LabelEnv: envY}, Services: []*agentpb.ProxiedService{
				{Alias: "other", Port: 8080, Backends: []string{db.GetBackendAddr()}},
			}},
		}})
	}
	apply("0000000000000001-a")
	vipDB := h.call(t, helperReq{Op: "vip", Key: envX + "|db"}).Addr
	if !netip.MustParsePrefix(vip.DefaultRange).Contains(netip.MustParseAddr(vipDB)) {
		t.Fatalf("db VIP %q", vipDB)
	}
	if ps, _ := (nodeAPI(nodeA.cli)).ListProxies(ctx); len(ps) != 0 {
		t.Fatalf("envproxies without legacy containers: %+v", ps)
	}

	// 1. env X resolves db to its VIP through the agent DNS and reaches B through the forwarder
	// (the dead first backend exercises the retry on the next one).
	// "db." (absolute): busybox nslookup tries only the host's search domains for a bare name.
	if code, out := execIn(ctx, nodeA.cli, clientX.GetContainerId(), "nslookup", "db"); code != 0 || !strings.Contains(out, vipDB) {
		for _, argv := range [][]string{{"nslookup", "db.", gwX.String()}, {"cat", "/etc/resolv.conf"}, {"nslookup", "example.com."}, {"wget", "-q", "-T", "3", "-O", "-", "http://db:8080/hostname"}} {
			c, o := execIn(ctx, nodeA.cli, clientX.GetContainerId(), argv...)
			t.Logf("%v: %d %q", argv, c, o)
		}
		t.Fatalf("nslookup db in env X: %d %q (want %s)\n%s", code, out, vipDB, h.log())
	}
	for i := range 4 {
		if ok, out := get(ctx, nodeA.cli, clientX.GetContainerId(), "http://db:8080/hostname"); !ok || out != dbHostname {
			t.Fatalf("env X -> db (attempt %d): %v %q\n%s", i, ok, out, h.log())
		}
	}
	// Aliases still come from the engine's DNS: the local container by its own, next to the
	// forwarder's names.
	if ok, out := get(ctx, nodeA.cli, clientX.GetContainerId(), "http://localalias:8080/hostname"); !ok || out != localHostname {
		t.Fatalf("env X -> a local alias: %v %q\n%s", ok, out, h.log())
	}
	// A name that is neither goes to the node's resolvers: the other node's name on the mesh
	// network, which only the outer Docker's DNS knows (with the network's name: Docker's
	// embedded DNS answers a single-label name itself, see HostDNSOptions).
	external := nodeB.name + "." + meshName + "."
	if code, out := execIn(ctx, nodeA.cli, clientX.GetContainerId(), "nslookup", external); code != 0 || !strings.Contains(out, nodeB.ip.String()) {
		t.Fatalf("env X: an external name (%s): %d %q\n%s", external, code, out, h.log())
	}
	// A job on env X gets the same resolver.
	var jobOut bytes.Buffer
	jr, err := rtA.RunJob(ctx, &agentpb.RunJob{RunId: "fwjob" + runID, TimeoutSeconds: 30, Container: &agentpb.RunContainer{
		Image: busyboxImage, Network: netX, Labels: labelsX, Command: []string{"wget", "-q", "-T", "3", "-O", "-", "http://db:8080/hostname"},
	}}, nil, func(l docker.LogLine) { jobOut.Write(l.Data) })
	if err != nil || jr.GetExitCode() != 0 || !strings.Contains(jobOut.String(), dbHostname) {
		t.Fatalf("job: %v %v %q", jr, err, jobOut.String())
	}

	// 2. env Y (another org) on the same node: no name, no connection to the VIP.
	if code, out := execIn(ctx, nodeA.cli, clientY.GetContainerId(), "nslookup", "db."); code == 0 && strings.Contains(out, vipDB) {
		t.Fatalf("env Y resolved env X's db: %q", out)
	}
	if code, out := execIn(ctx, nodeA.cli, clientY.GetContainerId(), "nslookup", "db.", gwX.String()); code == 0 && strings.Contains(out, vipDB) {
		t.Fatalf("env Y asked env X's gateway for its names: %q", out)
	}
	if ok, _ := get(ctx, nodeA.cli, clientY.GetContainerId(), "http://"+vipDB+":8080/hostname"); ok {
		t.Fatal("env Y reached env X's VIP")
	}
	ex := dindExec{cli: host, ctr: nodeA.name}
	if dnsX != gwX {
		// Podman: env X's DNS address answers the engine's DNS on the node only. Another
		// environment's query is dropped, and with the rule out of the way it finds no socket
		// (the listener is bound to berth-vip, where only the node's own packets arrive).
		askX := []string{"nslookup", "-timeout=2", "db.", dnsX.String()}
		if code, out := execIn(ctx, nodeA.cli, clientY.GetContainerId(), askX...); code == 0 && strings.Contains(out, vipDB) {
			t.Fatalf("env Y asked env X's DNS address for its names: %q", out)
		}
		for _, proto := range []string{"udp", "tcp"} {
			if _, err := ex.Run(ctx, nil, "iptables", "-I", "BERTH-ISO-IN", "1", "-i", docker.BridgeName(netY), "-d", dnsX.String()+"/32", "-p", proto, "--dport", "53", "-j", "ACCEPT"); err != nil {
				t.Fatal(err)
			}
		}
		if code, out := execIn(ctx, nodeA.cli, clientY.GetContainerId(), askX...); code == 0 && strings.Contains(out, vipDB) {
			t.Fatalf("env Y asked env X's DNS address past the interface binding: %q", out)
		}
		h.call(t, helperReq{Op: "refresh"})
	}
	// ...and not even with the iptables rule out of the way: the listener is bound to env X's
	// bridge (SO_BINDTODEVICE), so the connection finds no socket.
	if _, err := ex.Run(ctx, nil, "iptables", "-I", "BERTH-ISO-IN", "1", "-i", docker.BridgeName(netY), "-d", vipDB+"/32", "-p", "tcp", "--dport", "8080", "-j", "RETURN"); err != nil {
		t.Fatal(err)
	}
	if code, out := execIn(ctx, nodeA.cli, clientY.GetContainerId(), "wget", "-q", "-T", "3", "-O", "-", "http://"+vipDB+":8080/hostname"); code == 0 {
		t.Fatalf("env Y reached env X's listener past the bridge binding: %q", out)
	} else if !strings.Contains(out, "refused") {
		t.Logf("env Y with the rule removed: %q (expected a refusal)", out)
	}
	h.call(t, helperReq{Op: "refresh"}) // the chain is rewritten whole
	if rules, _ := ex.Run(ctx, nil, "iptables", "-S", "BERTH-ISO-IN"); strings.Contains(string(rules), "-i "+docker.BridgeName(netY)+" -d "+vipDB) {
		t.Fatalf("hand-made rule survived the rewrite:\n%s", rules)
	}
	// A host service starts on the wildcard address of the routes' service port (Traefik on a
	// service's :443, sshd on :22): the listeners do not hold that port (they bind a port of
	// their own, the service port is DNAT'd there), so it binds, and the VIPs keep reaching the
	// forwarder, not the host service.
	h.call(t, helperReq{Op: "listen", Addr: ":8080"})
	h.call(t, helperReq{Op: "refresh"})
	if ok, out := get(ctx, nodeA.cli, clientX.GetContainerId(), "http://db:8080/hostname"); !ok || out != dbHostname {
		t.Fatalf("env X -> db with a host listener on :8080: %v %q\n%s", ok, out, h.log())
	}
	// env Y's own service works on its own VIP.
	if ok, out := get(ctx, nodeA.cli, clientY.GetContainerId(), "http://other:8080/hostname"); !ok || out != dbHostname {
		t.Fatalf("env Y -> other: %v %q", ok, out)
	}
	// User containers still cannot reach the backend directly.
	if ok, _ := get(ctx, nodeA.cli, clientX.GetContainerId(), "http://"+db.GetBackendAddr()+"/hostname"); ok {
		t.Fatal("a user container reached the remote backend directly")
	}

	// 3. The local backend is dialled at its bridge address: with the published port refused
	// on node A, localsvc still answers.
	localBackend := netip.MustParseAddrPort(local.GetBackendAddr())
	if got := h.call(t, helperReq{Op: "rewrite", Addr: localBackend.String()}).Addr; got != localIns.Container.NetworkSettings.Networks[netX].IPAddress.String()+":8080" {
		t.Fatalf("rewrite %s -> %s", localBackend, got)
	}
	block := []string{"OUTPUT", "-p", "tcp", "-m", "conntrack", "--ctorigdst", localBackend.Addr().String() + "/32", "--ctorigdstport", strconv.Itoa(int(localBackend.Port())), "-j", "REJECT"}
	if _, err := ex.Run(ctx, nil, "iptables", append([]string{"-I"}, block...)...); err != nil {
		t.Fatal(err)
	}
	fetchLocal := nodeFetch("http://" + localBackend.String() + "/hostname")
	if _, err := ex.Run(ctx, nil, fetchLocal[0], fetchLocal[1:]...); err == nil {
		t.Fatal("the published port is not blocked on node A")
	}
	if ok, out := get(ctx, nodeA.cli, clientX.GetContainerId(), "http://localsvc:8080/hostname"); !ok || out != localHostname {
		t.Fatalf("env X -> localsvc without the published port: %v %q\n%s", ok, out, h.log())
	}
	if _, err := ex.Run(ctx, nil, "iptables", append([]string{"-D"}, block...)...); err != nil {
		t.Fatal(err)
	}

	// 4. A legacy container (created without the agent resolver) brings env X's envproxy back
	// and is reported; it resolves db through the proxy's alias.
	rtLegacy := runtimeWith(ctx, t, nodeA, nodeA.ip.String(), nil, busyboxID)
	legacy, err := rtLegacy.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "ins_legacy" + runID, Image: busyboxImage, Name: "berth-legacy-" + runID,
		Network: netX, Command: sleeper, Labels: labelsX})
	if err != nil {
		t.Fatal(err)
	}
	if lr := h.legacy(t); len(lr) != 1 || lr[0].GetEnvId() != envX || lr[0].GetInstanceIds()[0] != "ins_legacy"+runID {
		t.Fatalf("legacy = %v", lr)
	}
	h.call(t, helperReq{Op: "refresh"})
	// db and localsvc each get a proxy of their own, both env X's.
	ps, _ := (nodeAPI(nodeA.cli)).ListProxies(ctx)
	if len(ps) != 2 || ps[0].Labels[LabelEnv] != envX || ps[1].Labels[LabelEnv] != envX {
		t.Fatalf("proxies with a legacy container: %+v", ps)
	}
	if ok, out := get(ctx, nodeA.cli, legacy.GetContainerId(), "http://db:8080/hostname"); !ok || out != dbHostname {
		t.Fatalf("legacy container -> db: %v %q", ok, out)
	}
	// The forwarder keeps serving env X next to the proxy.
	if ok, out := get(ctx, nodeA.cli, clientX.GetContainerId(), "http://"+vipDB+":8080/hostname"); !ok || out != dbHostname {
		t.Fatalf("env X -> VIP next to the proxy: %v %q", ok, out)
	}
	// Keep one Bun process alive across retirement. Its ordinary TCP connections used to
	// cache Docker's proxy IP for 600 seconds even after that proxy was removed.
	const bunImage = "oven/bun:1.3.14"
	bunID := seedImage(ctx, t, host, nodeA.cli, bunImage)
	rtBun := runtimeWith(ctx, t, nodeA, nodeA.ip.String(), h.resolver(t), bunID)
	const probe = `
const net = require("node:net");
const state = {attempts: 0, errors: 0, addresses: []};
for (;;) {
  await new Promise(resolve => {
    const socket = net.connect({host: process.env.FORWARDER_HOST, port: 8080});
    let body = "", finished = false;
    const done = ok => {
      if (finished) return;
      finished = true;
      state.attempts++;
      if (!ok) state.errors++;
      socket.destroy();
      resolve();
    };
    socket.setTimeout(3000, () => done(false));
    socket.on("error", () => done(false));
    socket.on("connect", () => {
      if (!state.addresses.includes(socket.remoteAddress)) state.addresses.push(socket.remoteAddress);
      socket.write("GET /hostname HTTP/1.0\r\nHost: db\r\nConnection: close\r\n\r\n");
    });
    socket.on("data", data => { body += data.toString(); });
    socket.on("end", () => done(body.trim().endsWith(process.env.EXPECT_HOSTNAME)));
  });
  await Bun.write("/tmp/probe.json", JSON.stringify(state));
  await Bun.sleep(100);
}`
	bc, err := rtBun.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "ins_bun" + runID, Image: bunImage, Name: "berth-bun-" + runID,
		Network: netX, Command: []string{"bun", "-e", probe}, Labels: labelsX,
		Env: map[string]string{"EXPECT_HOSTNAME": dbHostname, "FORWARDER_HOST": core.ServiceHostname("svc_db", envX)},
	})
	if err != nil {
		t.Fatal(err)
	}
	checkBun := func(minAttempts int) int {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			code, out := execIn(ctx, nodeA.cli, bc.GetContainerId(), "cat", "/tmp/probe.json")
			var state struct {
				Attempts, Errors int
				Addresses        []string
			}
			if code == 0 && json.Unmarshal([]byte(out), &state) == nil && state.Attempts >= minAttempts {
				if state.Errors != 0 || len(state.Addresses) != 1 || state.Addresses[0] != vipDB {
					t.Fatalf("Bun must keep dialing the VIP through retirement: %s", out)
				}
				return state.Attempts
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("Bun probe did not complete")
		return 0
	}
	checkBun(3)
	// The legacy container goes: the proxy runs out its grace, then goes.
	if err := rtLegacy.RemoveContainer(ctx, legacy.GetContainerId()); err != nil {
		t.Fatal(err)
	}
	if lr := h.legacy(t); len(lr) != 0 {
		t.Fatalf("legacy after removal = %v", lr)
	}
	h.call(t, helperReq{Op: "refresh"})
	if ps, _ := (nodeAPI(nodeA.cli)).ListProxies(ctx); len(ps) != 2 {
		t.Fatalf("proxy removed before its grace: %+v", ps)
	}
	time.Sleep(grace + 500*time.Millisecond)
	h.call(t, helperReq{Op: "refresh"})
	if ps, _ := (nodeAPI(nodeA.cli)).ListProxies(ctx); len(ps) != 0 {
		t.Fatalf("proxy left after its grace: %+v", ps)
	}
	checkBun(checkBun(3) + 3)
	if err := rtBun.RemoveContainer(ctx, bc.GetContainerId()); err != nil {
		t.Fatal(err)
	}
	if ok, out := get(ctx, nodeA.cli, clientX.GetContainerId(), "http://db:8080/hostname"); !ok || out != dbHostname {
		t.Fatalf("env X -> db after the proxy went: %v %q", ok, out)
	}

	// 5. The env is no longer listed: its name stops resolving, its VIP leaves the link.
	h.apply(t, &agentpb.ApplyEnvProxies{Version: "0000000000000002-a"})
	if ok, _ := get(ctx, nodeA.cli, clientX.GetContainerId(), "http://db:8080/hostname"); ok {
		t.Fatal("db still reachable after it was unlisted")
	}
	if out, _ := ex.Run(ctx, nil, "ip", "-o", "addr", "show", "dev", vip.DefaultLinkName); strings.Contains(string(out), vipDB) {
		t.Fatalf("VIP left on the link:\n%s", out)
	}
}

// runtimeWith is runtimeFor with the agent resolver.
func runtimeWith(ctx context.Context, t *testing.T, n *node, backendIP string, resolver func(context.Context, string) *docker.ContainerResolver, pulledImages ...string) *docker.Runtime {
	t.Helper()
	t.Setenv("DOCKER_HOST", n.host)
	t.Setenv(engine.EnvKind, string(nodeEngine))
	t.Setenv(engine.EnvSocket, n.host)
	entries := map[string]any{}
	for _, id := range pulledImages {
		entries[id] = map[string]any{"principals": []string{"*"}, "at": time.Now()}
	}
	data, _ := json.Marshal(entries)
	path := filepath.Join(t.TempDir(), "pulls.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := docker.New(ctx, docker.Options{BackendIP: backendIP, ExtraLabels: testLabels, Pulls: docker.NewPullLedger(path, quiet()), Resolver: resolver})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rt.Close() })
	return rt
}
