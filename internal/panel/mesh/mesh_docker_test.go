//go:build docker

package mesh

// Integration test against a real Headscale (pinned image) and two containerized tailscaled
// nodes on their own Docker network. The host's tailscale/tailscaled is never used: every
// tailscale command runs inside a test container through the Docker exec API. Everything the
// test creates carries berth.test=1 and is removed at the end.

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	agentmesh "github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

const (
	headscaleImage = "headscale/headscale:0.29.9@sha256:283bc78297214ae91da36c90ac0ee71c81a98afc2d47e0f4bd1eecde049ae1c8"
	// The version Berth installs (core.TailscaleVersion).
	tailscaleImage = "tailscale/tailscale:v" + core.TailscaleVersion + "@sha256:72c1e19e0aedca96b8533bbb0b4368564410ff20b17e53b804eb6c1f04a31be4"
	// The line whose handshake older peers do not answer (juanfont/headscale#3724).
	tailscaleNewImage = "tailscale/tailscale:v1.106.6@sha256:b6f00ab1c0a8423591e587847c58ac21f64c043fc644a161a7f85791dbd94f45"
)

const headscaleConfig = `server_url: https://headscale:8443
listen_addr: 0.0.0.0:8443
metrics_listen_addr: 127.0.0.1:9090
grpc_listen_addr: 127.0.0.1:50443
noise:
  private_key_path: /var/lib/headscale/noise_private.key
prefixes:
  v4: 100.64.0.0/10
  v6: fd7a:115c:a1e0::/48
  allocation: sequential
derp:
  server:
    enabled: true
    region_id: 999
    region_code: "berth"
    region_name: "Berth embedded DERP"
    stun_listen_addr: "0.0.0.0:3478"
    private_key_path: /var/lib/headscale/derp_server_private.key
    automatically_add_embedded_derp_region: true
  urls: []
  paths: []
  auto_update_enabled: false
disable_check_updates: true
database:
  type: sqlite
  sqlite:
    path: /var/lib/headscale/db.sqlite
tls_cert_path: /etc/headscale/tls.crt
tls_key_path: /etc/headscale/tls.key
log:
  level: info
policy:
  mode: database
dns:
  magic_dns: false
  override_local_dns: false
  nameservers:
    global: []
unix_socket: /var/run/headscale/headscale.sock
unix_socket_permission: "0770"
logtail:
  enabled: false
`

type dockerEnv struct {
	t   *testing.T
	cli *client.Client
	run string
}

func (d *dockerEnv) labels() map[string]string {
	return map[string]string{"berth.test": "1", "berth.test.run": d.run}
}

func tarFiles(files map[string][]byte) io.Reader {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for name, data := range files {
		if i := strings.LastIndex(name, "/"); i > 0 && !dirs[name[:i]] {
			dirs[name[:i]] = true
			_ = tw.WriteHeader(&tar.Header{Name: name[:i] + "/", Typeflag: tar.TypeDir, Mode: 0o755})
		}
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(data))})
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	return &buf
}

func (d *dockerEnv) ensureImage(ctx context.Context, ref string) {
	if _, err := d.cli.ImageInspect(ctx, ref); err == nil {
		return
	}
	resp, err := d.cli.ImagePull(ctx, ref, client.ImagePullOptions{})
	if err != nil {
		d.t.Skipf("pull %s: %v", ref, err)
	}
	defer resp.Close()
	if err := resp.Wait(ctx); err != nil {
		d.t.Skipf("pull %s: %v", ref, err)
	}
}

// exec runs argv in a container and returns combined output and the exit code.
func (d *dockerEnv) exec(ctx context.Context, ctr string, argv ...string) (string, int, error) {
	ex, err := d.cli.ExecCreate(ctx, ctr, client.ExecCreateOptions{Cmd: argv, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return "", -1, err
	}
	att, err := d.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return "", -1, err
	}
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, att.Reader)
	att.Close()
	res, err := d.cli.ExecInspect(ctx, ex.ID, client.ExecInspectOptions{})
	if err != nil {
		return out.String(), -1, err
	}
	return out.String(), res.ExitCode, nil
}

// containerExec is a mesh.Executor that runs the tailscale CLI inside a test container. The
// agent writes the auth key to a local file (--auth-key=file:PATH); it is copied into the
// container and the argument rewritten.
type containerExec struct {
	d   *dockerEnv
	ctr string
}

func (c containerExec) Run(ctx context.Context, name string, args []string, _ []string) ([]byte, error) {
	argv := []string{name}
	for _, a := range args {
		if p, ok := strings.CutPrefix(a, "--auth-key=file:"); ok {
			key, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			if _, err := c.d.cli.CopyToContainer(ctx, c.ctr, client.CopyToContainerOptions{
				DestinationPath: "/", Content: tarFiles(map[string][]byte{"tmp/berth-key": key}),
			}); err != nil {
				return nil, err
			}
			a = "--auth-key=file:/tmp/berth-key"
		}
		argv = append(argv, a)
	}
	out, code, err := c.d.exec(ctx, c.ctr, argv...)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit status %d", code)
	}
	return []byte(out), err
}

func selfSigned(t *testing.T, host string) (certPEM, keyPEM []byte, pool *x509.CertPool) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: host},
		DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	cert, _ := x509.ParseCertificate(der)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), pool
}

// containerAgents answers JoinMesh like berth-agent: tailscale up through the real Joiner, then
// the mesh IP and DERP-only state.
type containerAgents struct {
	mu      sync.Mutex
	joiners map[string]*agentmesh.Joiner
}

func (a *containerAgents) Send(ctx context.Context, nodeID string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	j := cmd.GetMesh()
	if j == nil {
		return &agentpb.CommandResult{Ok: true}, nil
	}
	a.mu.Lock()
	joiner := a.joiners[nodeID]
	a.mu.Unlock()
	if err := joiner.Join(ctx, &agentmesh.Request{LoginServer: j.GetLoginServer(), AuthKey: j.GetAuthKey(), Tags: j.GetTags(), Hostname: strings.ReplaceAll(nodeID, "_", "-")}); err != nil {
		return &agentpb.CommandResult{Error: err.Error()}, nil
	}
	var ip string
	var err error
	for range 40 {
		if ip, err = joiner.MeshIP(ctx); err == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err != nil {
		return &agentpb.CommandResult{Error: err.Error()}, nil
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_Mesh{Mesh: &agentpb.MeshResult{MeshIp: ip}}}, nil
}

func TestHeadscaleMeshDocker(t *testing.T) {
	for _, tc := range []struct{ name, ingress, worker string }{
		{"pinned", tailscaleImage, tailscaleImage},
		// A node upgraded ahead of the others must still reach them, and be reached.
		{"newer ingress", tailscaleNewImage, tailscaleImage},
		{"newer worker", tailscaleImage, tailscaleNewImage},
	} {
		t.Run(tc.name, func(t *testing.T) { testHeadscaleMesh(t, tc.ingress, tc.worker) })
	}
}

func testHeadscaleMesh(t *testing.T, ingressImage, workerImage string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Skipf("docker: %v", err)
	}
	if _, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Skipf("docker: %v", err)
	}
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		t.Skip("no /dev/net/tun on this host")
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	d := &dockerEnv{t: t, cli: cli, run: hex.EncodeToString(b)}
	t.Cleanup(func() {
		c := context.Background()
		f := client.Filters{}.Add("label", "berth.test.run="+d.run)
		list, _ := cli.ContainerList(c, client.ContainerListOptions{All: true, Filters: f})
		for _, it := range list.Items {
			_, _ = cli.ContainerRemove(c, it.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		nets, _ := cli.NetworkList(c, client.NetworkListOptions{Filters: f})
		for _, n := range nets.Items {
			_, _ = cli.NetworkRemove(c, n.ID, client.NetworkRemoveOptions{})
		}
		cli.Close()
	})
	d.ensureImage(ctx, headscaleImage)
	d.ensureImage(ctx, ingressImage)
	d.ensureImage(ctx, workerImage)

	netName := "berth-test-mesh-" + d.run
	if _, err := cli.NetworkCreate(ctx, netName, client.NetworkCreateOptions{Driver: "bridge", Labels: d.labels()}); err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, pool := selfSigned(t, "headscale")

	// Headscale, REST published on a random loopback port for the panel side.
	hsPort, _ := network.PortFrom(8443, network.TCP)
	hs, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:   "berth-test-headscale-" + d.run,
		Config: &container.Config{Image: headscaleImage, Cmd: []string{"serve"}, Labels: d.labels(), ExposedPorts: network.PortSet{hsPort: {}}},
		HostConfig: &container.HostConfig{
			NetworkMode:  container.NetworkMode(netName),
			PortBindings: network.PortMap{hsPort: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}}},
		},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{netName: {Aliases: []string{"headscale"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.CopyToContainer(ctx, hs.ID, client.CopyToContainerOptions{DestinationPath: "/", Content: tarFiles(map[string][]byte{
		"etc/headscale/config.yaml": []byte(headscaleConfig), "etc/headscale/tls.crt": certPEM, "etc/headscale/tls.key": keyPEM,
	})}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ContainerStart(ctx, hs.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, hs.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	restURL := "https://127.0.0.1:" + ins.Container.NetworkSettings.Ports[hsPort][0].HostPort
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "headscale"}}}

	var apiKey string
	for range 60 {
		out, code, _ := d.exec(ctx, hs.ID, "headscale", "apikeys", "create", "--expiration", "1h")
		if code == 0 {
			lines := strings.Fields(out)
			apiKey = lines[len(lines)-1]
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if apiKey == "" {
		logs, _ := cli.ContainerLogs(ctx, hs.ID, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
		if logs != nil {
			b, _ := io.ReadAll(logs)
			t.Logf("headscale logs:\n%s", b)
		}
		t.Fatal("no API key")
	}

	// Two tailscaled nodes with TUN, in-memory state, trusting the test CA.
	startNode := func(name, image string) string {
		r, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
			Name: "berth-test-ts-" + name + "-" + d.run,
			Config: &container.Config{
				Image: image, Labels: d.labels(),
				Entrypoint: []string{"tailscaled"}, Cmd: []string{"--state=mem:", "--tun=tailscale0", "--statedir=/tmp/ts"},
				Env: []string{"SSL_CERT_FILE=/berth-ca/ca.crt"},
			},
			HostConfig: &container.HostConfig{
				NetworkMode: container.NetworkMode(netName),
				CapAdd:      []string{"NET_ADMIN", "NET_RAW"},
				Resources:   container.Resources{Devices: []container.DeviceMapping{{PathOnHost: "/dev/net/tun", PathInContainer: "/dev/net/tun", CgroupPermissions: "rwm"}}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cli.CopyToContainer(ctx, r.ID, client.CopyToContainerOptions{DestinationPath: "/", Content: tarFiles(map[string][]byte{"berth-ca/ca.crt": certPEM})}); err != nil {
			t.Fatal(err)
		}
		if _, err := cli.ContainerStart(ctx, r.ID, client.ContainerStartOptions{}); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	ingCtr, wrkCtr := startNode("ing", ingressImage), startNode("wrk", workerImage)
	time.Sleep(time.Second)

	st := memstore.New()
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "node_ing", Status: core.NodeOnline, Ingress: true, Worker: true, BackendIP: "127.0.0.1"})
	_ = st.System().UpsertNode(ctx, &core.Node{ID: "node_wrk", Status: core.NodeOnline, Worker: true, BackendIP: "127.0.0.1"})
	ingJoiner := &agentmesh.Joiner{Exec: containerExec{d, ingCtr}, TempDir: t.TempDir()}
	wrkJoiner := &agentmesh.Joiner{Exec: containerExec{d, wrkCtr}, TempDir: t.TempDir()}
	agents := &containerAgents{joiners: map[string]*agentmesh.Joiner{"node_ing": ingJoiner, "node_wrk": wrkJoiner}}
	m, err := New(Config{
		HeadscaleURL: restURL, APIKey: apiKey, LoginServer: "https://headscale:8443", HTTPClient: hc,
		ControlPorts: []int{7001}, SyncInterval: time.Hour,
		// The ingress container plays the control node (the panel host).
		LocalAddrs: func() ([]netip.Addr, error) {
			n, err := st.System().Node(context.Background(), "node_ing")
			if err != nil {
				return nil, err
			}
			a, err := netip.ParseAddr(n.BackendIP)
			if err != nil {
				return nil, nil
			}
			return []netip.Addr{a}, nil
		},
	}, st.System(), agents)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-auth keys through REST: one-time and tagged.
	key, login, err := m.PreAuthKey(ctx, false)
	if err != nil || !strings.HasPrefix(key, "hskey-auth-") || login != "https://headscale:8443" {
		t.Fatalf("pre-auth key %q %q %v", key, login, err)
	}

	m.OnHello(ctx, core.Node{ID: "node_ing"}, &agentpb.Hello{BackendIp: "127.0.0.1", Tun: true, Ingress: true})
	m.OnHello(ctx, core.Node{ID: "node_wrk"}, &agentpb.Hello{BackendIp: "127.0.0.1", Tun: true})
	if !m.Ready("node_ing") || !m.Ready("node_wrk") {
		t.Fatal("nodes did not join")
	}
	ing, _ := st.System().Node(ctx, "node_ing")
	wrk, _ := st.System().Node(ctx, "node_wrk")
	hsNodes, err := m.Client().ListNodes(ctx)
	if err != nil || len(hsNodes) != 2 {
		t.Fatalf("headscale nodes %+v %v", hsNodes, err)
	}
	for _, n := range hsNodes {
		want := TagWorker
		if n.HasIP(ing.BackendIP) {
			want = TagIngress + "," + TagWorker
		}
		if got := strings.Join(n.Tags, ","); got != want || !n.Online {
			t.Fatalf("node %s tags %q online %v, want %q", n.Name, got, n.Online, want)
		}
	}
	policy, err := m.Client().Policy(ctx)
	if err != nil || !strings.Contains(policy, `"berth-node-wrk": "`+wrk.BackendIP+`/32"`) {
		t.Fatalf("policy %v:\n%s", err, policy)
	}
	keys := 0
	var pk struct {
		PreAuthKeys []PreAuthKey `json:"preAuthKeys"`
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, restURL+"/api/v1/preauthkey", nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	if resp, err := hc.Do(req); err == nil {
		_ = json.NewDecoder(resp.Body).Decode(&pk)
		resp.Body.Close()
		for _, k := range pk.PreAuthKeys {
			keys++
			if k.Reusable || k.Ephemeral {
				t.Fatalf("key %+v", k)
			}
		}
	}
	t.Logf("ingress %s, worker %s, %d pre-auth keys", ing.BackendIP, wrk.BackendIP, keys)

	// ACL: ingress -> worker and worker -> worker on the published range are open; anything
	// outside the range is closed.
	for _, ctr := range []string{ingCtr, wrkCtr} {
		for _, port := range []string{"40000", "8500", "7001"} {
			ex, err := cli.ExecCreate(ctx, ctr, client.ExecCreateOptions{Cmd: []string{"nc", "-lk", "-p", port, "-e", "/bin/true"}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cli.ExecStart(ctx, ex.ID, client.ExecStartOptions{Detach: true}); err != nil {
				t.Fatal(err)
			}
		}
	}
	reach := func(from, ip, port string) bool {
		_, code, _ := d.exec(ctx, from, "nc", "-z", "-w", "3", ip, port)
		return code == 0
	}
	ok := false
	for i := 0; i < 30 && !ok; i++ {
		ok = reach(ingCtr, wrk.BackendIP, "40000")
		if !ok {
			time.Sleep(time.Second)
		}
	}
	if !ok {
		t.Fatal("ingress cannot reach the worker's published port")
	}
	if m.ControlIP() != ing.BackendIP || !strings.Contains(policy, `"berth-control": "`+ing.BackendIP+`/32"`) {
		t.Fatalf("control node not detected (%q):\n%s", m.ControlIP(), policy)
	}
	if !reach(wrkCtr, ing.BackendIP, "7001") {
		t.Fatal("worker cannot reach the control node's gRPC port")
	}
	// Worker to worker on the published range is open (east-west proxies; the ingress node is a
	// worker too), outside it closed.
	if !reach(wrkCtr, ing.BackendIP, "40000") {
		t.Fatal("worker cannot reach another worker's published port")
	}
	if reach(wrkCtr, ing.BackendIP, "8500") {
		t.Fatal("worker reached a port outside the published range")
	}
	if reach(ingCtr, wrk.BackendIP, "8500") {
		t.Fatal("ingress reached a worker port outside the published range")
	}

	// Direct path first; with UDP blocked on the worker only DERP (TLS over the Headscale port)
	// is left and the agent's check reports the node as relayed.
	if relayed, checked, err := wrkJoiner.Relayed(ctx); err != nil || relayed || checked == 0 {
		t.Fatalf("before blocking UDP: relayed=%v checked=%d err=%v", relayed, checked, err)
	}
	for _, chain := range []string{"INPUT", "OUTPUT"} {
		if out, code, err := d.exec(ctx, wrkCtr, "iptables", "-I", chain, "-p", "udp", "-j", "DROP"); err != nil || code != 0 {
			t.Fatalf("iptables: %v %d %s", err, code, out)
		}
	}
	relayed := false
	for i := 0; i < 20 && !relayed; i++ {
		relayed, _, err = wrkJoiner.Relayed(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}
	if !relayed {
		t.Fatal("DERP-only path not detected")
	}
	if !reach(ingCtr, wrk.BackendIP, "40000") {
		t.Fatal("relayed path does not carry traffic")
	}

	// Removal deletes the node from Headscale and from the policy.
	m.NodeRemoved(ctx, "node_wrk")
	hsNodes, _ = m.Client().ListNodes(ctx)
	policy, _ = m.Client().Policy(ctx)
	if len(hsNodes) != 1 || strings.Contains(policy, "berth-node-wrk") {
		t.Fatalf("after removal: %d nodes\n%s", len(hsNodes), policy)
	}
}
