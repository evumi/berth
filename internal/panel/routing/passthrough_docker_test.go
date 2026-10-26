//go:build docker

package routing

// Loads the rendered SNI passthrough routes into the pinned Traefik and shows that a TLS
// client for the DERP / Headscale host reaches the backend's own certificate (no termination)
// and that the tailscale-control-protocol upgrade goes through, while another SNI gets
// Traefik's default certificate.

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

const traefikImage = "traefik:v3.5.4@sha256:4df0a50fcf71b454c0d7ad17675776dc8d37359deae3291895bdaa008c1b9972"

func selfSigned(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(42), Subject: pkix.Name{CommonName: "berth-test-headscale"},
		DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
}

func TestPassthroughTraefik(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Skip(err)
	}
	defer cli.Close()
	if _, err := cli.ImageInspect(ctx, traefikImage); err != nil {
		resp, err := cli.ImagePull(ctx, traefikImage, client.ImagePullOptions{})
		if err != nil {
			t.Skipf("pull: %v", err)
		}
		_ = resp.Wait(ctx)
		resp.Close()
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	run := hex.EncodeToString(b)
	labels := map[string]string{"berth.test": "1"}

	// The "Headscale" backend: a TLS server of the test, on the gateway of a test network.
	nr, err := cli.NetworkCreate(ctx, "berth-test-pt-"+run, client.NetworkCreateOptions{Driver: "bridge", Labels: labels})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = cli.NetworkRemove(context.Background(), nr.ID, client.NetworkRemoveOptions{}) })
	ni, err := cli.NetworkInspect(ctx, nr.ID, client.NetworkInspectOptions{})
	if err != nil || len(ni.Network.IPAM.Config) == 0 {
		t.Fatal(err)
	}
	gw := ni.Network.IPAM.Config[0].Gateway.String()
	lis, err := tls.Listen("tcp", net.JoinHostPort(gw, "0"), &tls.Config{Certificates: []tls.Certificate{selfSigned(t, "mesh.example.test", "derp.example.test")}})
	if err != nil {
		t.Skipf("listen on the test network gateway: %v", err)
	}
	defer lis.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "tailscale-control-protocol" {
			fmt.Fprint(w, "headscale-ok")
			return
		}
		hj, _ := w.(http.Hijacker)
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: tailscale-control-protocol\r\nConnection: upgrade\r\n\r\n")
		_ = rw.Flush()
		_, _ = io.Copy(conn, rw) // echo the upgraded stream
	})}
	go func() { _ = srv.Serve(lis) }()
	defer srv.Close()

	rend, err := Render(Input{Now: time.Now()}, Options{Passthrough: []Passthrough{
		{Name: "headscale", Host: "mesh.example.test", Backend: lis.Addr().String()},
		{Name: "derp", Host: "derp.example.test", Backend: lis.Addr().String()},
	}})
	if err != nil {
		t.Fatal(err)
	}

	https, _ := network.PortFrom(8443, network.TCP)
	name := "berth-test-traefik-pt-" + run
	_, err = cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: name,
		Config: &container.Config{
			Image: traefikImage, Labels: labels, ExposedPorts: network.PortSet{https: {}},
			Cmd: []string{"--entrypoints.web.address=:8080", "--entrypoints.websecure.address=:8443",
				"--providers.file.directory=/dyn", "--log.level=INFO"},
		},
		HostConfig: &container.HostConfig{
			NetworkMode:  container.NetworkMode(nr.ID),
			PortBindings: network.PortMap{https: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = cli.ContainerRemove(context.Background(), name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "dyn/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "dyn/berth.yaml", Mode: 0o644, Size: int64(len(rend.YAML))})
	_, _ = tw.Write(rend.YAML)
	_ = tw.Close()
	if _, err := cli.CopyToContainer(ctx, name, client.CopyToContainerOptions{DestinationPath: "/", Content: &buf}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ContainerStart(ctx, name, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	addr := "127.0.0.1:" + ins.Container.NetworkSettings.Ports[https][0].HostPort

	dial := func(sni string) (*tls.Conn, error) {
		return tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", addr, &tls.Config{ServerName: sni, InsecureSkipVerify: true})
	}
	var conn *tls.Conn
	for i := 0; i < 60; i++ {
		if conn, err = dial("derp.example.test"); err == nil {
			if cn := conn.ConnectionState().PeerCertificates[0].Subject.CommonName; cn == "berth-test-headscale" {
				break
			}
			conn.Close()
			conn = nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	if conn == nil {
		t.Fatalf("passthrough never served the backend's certificate (last err %v)\n%s", err, rend.YAML)
	}
	conn.Close()

	// The control endpoint: plain request and the Noise upgrade, both untouched.
	conn, err = dial("mesh.example.test")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(conn, "POST /ts2021 HTTP/1.1\r\nHost: mesh.example.test\r\nUpgrade: tailscale-control-protocol\r\nConnection: upgrade\r\nContent-Length: 0\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	fmt.Fprint(conn, "noise-handshake")
	got := make([]byte, len("noise-handshake"))
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "noise-handshake" {
		t.Fatalf("upgraded stream: %q %v", got, err)
	}

	// Another name is not passed through: Traefik answers with its own default certificate.
	other, err := dial("panel.example.test")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if cn := other.ConnectionState().PeerCertificates[0].Subject.CommonName; cn == "berth-test-headscale" || !strings.Contains(strings.ToLower(cn), "traefik") {
		t.Fatalf("non-passthrough SNI got certificate %q", cn)
	}
}
