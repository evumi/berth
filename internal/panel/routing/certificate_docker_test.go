//go:build docker

package routing

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
)

// A registered domain without a deployed backend still serves its own certificate and 404.
// Also verify that Traefik lists the unrouted content marker used by the agent's confirmation.
func TestInactiveDomainTLSAndContentMarker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	image, err := cli.ImageInspect(ctx, traefikImage)
	if err != nil {
		// A registry mirror may have cached the exact digest under a different repository.
		// Never pull or retag anything on a shared host just to run this isolated test.
		_, digest, ok := strings.Cut(traefikImage, "@")
		if !ok {
			t.Fatal("test image is not pinned")
		}
		image, err = cli.ImageInspect(ctx, digest)
		if err != nil {
			t.Skipf("test requires cached %s: %v", traefikImage, err)
		}
	}
	const host = "inactive.example.test"
	cert := selfSigned(t, host)
	keyDER, err := x509.MarshalECPrivateKey(cert.PrivateKey.(*ecdsa.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	crtPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	in := Input{Now: time.Now(),
		Services: map[string]core.Service{"app": {ID: "app", Public: true, Port: 3000}},
		Domains:  []core.Domain{{ID: "domain", ServiceID: "app", EnvironmentID: "env", Hostname: host}},
		Certs:    []core.Certificate{{ID: "cert", Domains: []string{host}, CertPEM: crtPEM, NotAfter: time.Now().Add(time.Hour)}},
	}
	rend, err := Render(in, Options{CertDir: "/dyn/certs"})
	if err != nil {
		t.Fatal(err)
	}
	https, _ := network.PortFrom(8443, network.TCP)
	api, _ := network.PortFrom(8080, network.TCP)
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name: fmt.Sprintf("berth-test-inactive-tls-%d", time.Now().UnixNano()),
		Config: &container.Config{Image: image.ID, Labels: map[string]string{"berth.test": "1"},
			ExposedPorts: network.PortSet{https: {}, api: {}},
			Cmd: []string{"--entrypoints.web.address=:8081", "--entrypoints.websecure.address=:8443",
				"--entrypoints.traefik.address=:8080", "--api.insecure=true", "--providers.file.directory=/dyn"}},
		HostConfig: &container.HostConfig{PortBindings: network.PortMap{
			https: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}},
			api:   {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_, _ = cli.ContainerRemove(cleanup, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	})
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, dir := range []string{"dyn/", "dyn/certs/"} {
		if err := tw.WriteHeader(&tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o700}); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []struct {
		name string
		data []byte
	}{
		{"dyn/berth.yaml", rend.YAML}, {"dyn/certs/cert.crt", crtPEM}, {"dyn/certs/cert.key", keyPEM},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.CopyToContainer(ctx, created.ID, client.CopyToContainerOptions{DestinationPath: "/", Content: &archive}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, created.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	addr := "127.0.0.1:" + ins.Container.NetworkSettings.Ports[https][0].HostPort
	apiURL := "http://127.0.0.1:" + ins.Container.NetworkSettings.Ports[api][0].HostPort + "/api/http/services"
	hc := &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil}}
	defer hc.CloseIdleConnections()
	marker := configMarkerPrefix + rend.Hash + "@file"
	found := false
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && !found {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if resp, err := hc.Do(req); err == nil {
			var services []struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&services)
			resp.Body.Close()
			for _, svc := range services {
				found = found || svc.Name == marker
			}
		}
		if !found {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !found {
		t.Fatal("Traefik never exposed the content marker for the loaded document")
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(crtPEM)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", addr, &tls.Config{RootCAs: roots, ServerName: host})
	if err != nil {
		t.Fatalf("inactive domain did not serve its configured certificate: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", host)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("inactive domain HTTP status = %d, want 404", resp.StatusCode)
	}
}
