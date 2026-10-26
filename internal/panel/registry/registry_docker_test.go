//go:build docker

package registry

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/authconfig"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent"
)

func freePort(t *testing.T, host string) int {
	l, err := net.Listen("tcp", host+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// TestRegistryDocker runs the real registry container: TLS from the panel CA, htpasswd auth,
// a namespaced push through dockerd, and recreation when the address changes. Docker treats
// 127.0.0.0/8 registries as insecure, so dockerd pushes without certs.d here; the TLS chain is
// checked separately with the CA pool.
func TestRegistryDocker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Skipf("docker: %v", err)
	}
	if _, err := cli.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		t.Skipf("docker: %v", err)
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	run := hex.EncodeToString(b)
	name, volume := "berth-test-registry-"+run, "berth-test-registry-"+run
	t.Cleanup(func() {
		c := context.Background()
		_, _ = cli.ContainerRemove(c, name, client.ContainerRemoveOptions{Force: true})
		_, _ = cli.VolumeRemove(c, volume, client.VolumeRemoveOptions{Force: true})
		cli.Close()
	})

	ca := testCA(t)
	host := "127.0.0.1"
	port := freePort(t, host)
	r, err := New(Config{
		Addr: ":" + strconv.Itoa(port), HostFunc: func() string { return host }, DataDir: t.TempDir(),
		Name: name, Volume: volume, Labels: map[string]string{"berth.test": "1"},
	}, newSealer(t), ca.IssueServerCert)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := r.Ensure(ctx, cli); err != nil || !changed {
		t.Fatalf("first Ensure: %v %v", changed, err)
	}
	if changed, err := r.Ensure(ctx, cli); err != nil || changed {
		t.Fatalf("second Ensure changed=%v err=%v", changed, err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert())
	hc := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	get := func(path string, auth bool) (int, string) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+r.Addr()+path, nil)
		if auth {
			req.SetBasicAuth(Username, r.Auth().GetPassword())
		}
		resp, err := hc.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	var code int
	var body string
	for i := 0; i < 60; i++ {
		if code, body = get("/v2/", false); code != 0 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if code != http.StatusUnauthorized {
		t.Fatalf("anonymous /v2/: %d %s", code, body)
	}
	if code, body = get("/v2/", true); code != http.StatusOK {
		t.Fatalf("authenticated /v2/: %d %s", code, body)
	}

	// Push a namespaced image through dockerd with the panel's credentials.
	ref := r.ImageRef("org_test", "svc_"+run, "dep_1")
	if _, err := cli.ImageInspect(ctx, "busybox:latest"); err != nil {
		resp, err := cli.ImagePull(ctx, "busybox:latest", client.ImagePullOptions{})
		if err != nil {
			t.Skipf("pull busybox: %v", err)
		}
		_ = resp.Wait(ctx)
		resp.Close()
	}
	if _, err := cli.ImageTag(ctx, client.ImageTagOptions{Source: "busybox:latest", Target: ref}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = cli.ImageRemove(context.Background(), ref, client.ImageRemoveOptions{}) })
	push := func(user, pass string) error {
		enc, _ := authconfig.Encode(registry.AuthConfig{Username: user, Password: pass, ServerAddress: r.Addr()})
		resp, err := cli.ImagePush(ctx, ref, client.ImagePushOptions{RegistryAuth: enc})
		if err != nil {
			return err
		}
		defer resp.Close()
		return resp.Wait(ctx)
	}
	if err := push(Username, "wrong-password"); err == nil {
		t.Fatal("push with a wrong password succeeded")
	}
	if err := push(Username, r.Auth().GetPassword()); err != nil {
		t.Fatalf("push: %v", err)
	}
	if code, body = get("/v2/_catalog", true); code != 200 || !strings.Contains(body, "org_test/svc_"+run) {
		t.Fatalf("catalog: %d %s", code, body)
	}

	// A new address (e.g. the control node re-joined the mesh) recreates the container with a
	// certificate for it; the storage volume survives. The new address is the gateway of a test
	// network, so another dockerd (docker:dind, standing in for a second node) reaches it
	// without the loopback "insecure registry" exemption: it must trust the panel CA.
	netName := "berth-test-reg-" + run
	nr, err := cli.NetworkCreate(ctx, netName, client.NetworkCreateOptions{Driver: "bridge", Labels: map[string]string{"berth.test": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = cli.NetworkRemove(context.Background(), nr.ID, client.NetworkRemoveOptions{}) })
	ni, err := cli.NetworkInspect(ctx, nr.ID, client.NetworkInspectOptions{})
	if err != nil || len(ni.Network.IPAM.Config) == 0 {
		t.Fatalf("network inspect: %v", err)
	}
	host = ni.Network.IPAM.Config[0].Gateway.String()
	if changed, err := r.Ensure(ctx, cli); err != nil || !changed {
		t.Fatalf("Ensure after address change: %v %v", changed, err)
	}
	for i := 0; i < 60; i++ {
		if code, body = get("/v2/_catalog", true); code != 0 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if code != 200 || !strings.Contains(body, "org_test/svc_"+run) {
		t.Fatalf("catalog after recreate: %d %s", code, body)
	}
	ins, err := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, bs := range ins.Container.HostConfig.PortBindings {
		for _, b := range bs {
			if b.HostIP.String() != host {
				t.Fatalf("bound on %v, want %s", b.HostIP, host)
			}
		}
	}
	// Same repository, now under the new address.
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Cert().Raw})
	pullFromSecondNode(ctx, t, cli, run, netName, r, r.ImageRef("org_test", "svc_"+run, "dep_1"), caPEM)
}

const dindImage = "docker:29-dind"

// pullFromSecondNode starts a dockerd in a container (privileged: test infrastructure only),
// shows that a pull fails before the panel CA is trusted, trusts it the way the agent does
// (agent.TrustRegistry into certs.d) and pulls with the registry credentials.
func pullFromSecondNode(ctx context.Context, t *testing.T, cli *client.Client, run, netName string, r *Registry, ref string, caPEM []byte) {
	if _, err := cli.ImageInspect(ctx, dindImage); err != nil {
		resp, err := cli.ImagePull(ctx, dindImage, client.ImagePullOptions{})
		if err != nil {
			t.Skipf("pull %s: %v", dindImage, err)
		}
		_ = resp.Wait(ctx)
		resp.Close()
	}
	apiPort, _ := network.PortFrom(2375, network.TCP)
	dname := "berth-test-dind-" + run
	_, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: dname,
		Config: &container.Config{
			Image: dindImage, Env: []string{"DOCKER_TLS_CERTDIR="}, Labels: map[string]string{"berth.test": "1"},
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
		_, _ = cli.ContainerRemove(context.Background(), dname, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	if _, err := cli.ContainerStart(ctx, dname, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, dname, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node2, err := client.New(client.WithHost("tcp://127.0.0.1:"+ins.Container.NetworkSettings.Ports[apiPort][0].HostPort), client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer node2.Close()
	up := false
	for i := 0; i < 120 && !up; i++ {
		_, err := node2.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
		up = err == nil
		if !up {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if !up {
		t.Fatal("dind did not start")
	}
	pull := func(pass string) error {
		enc, _ := authconfig.Encode(registry.AuthConfig{Username: Username, Password: pass, ServerAddress: r.Addr()})
		resp, err := node2.ImagePull(ctx, ref, client.ImagePullOptions{RegistryAuth: enc})
		if err != nil {
			return err
		}
		defer resp.Close()
		return resp.Wait(ctx)
	}
	if err := pull(r.Auth().GetPassword()); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("pull before trusting the CA: %v", err)
	}
	certs := t.TempDir()
	if err := agent.TrustRegistry(certs, r.Addr(), caPEM); err != nil {
		t.Fatal(err)
	}
	crt, err := os.ReadFile(filepath.Join(certs, r.Addr(), "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dir := "etc/docker/certs.d/" + r.Addr() + "/"
	_ = tw.WriteHeader(&tar.Header{Name: "etc/docker/certs.d/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: dir + "ca.crt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(crt))})
	_, _ = tw.Write(crt)
	_ = tw.Close()
	if _, err := cli.CopyToContainer(ctx, dname, client.CopyToContainerOptions{DestinationPath: "/", Content: &buf}); err != nil {
		t.Fatal(err)
	}
	if err := pull("wrong-password"); err == nil {
		t.Fatal("pull with a wrong password succeeded")
	}
	if err := pull(r.Auth().GetPassword()); err != nil {
		t.Fatalf("pull on the second node: %v", err)
	}
	if _, err := node2.ImageInspect(ctx, ref); err != nil {
		t.Fatalf("image missing on the second node: %v", err)
	}
}
