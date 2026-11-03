//go:build docker

package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Run in an isolated Linux Docker host network, with TMPDIR bind-mounted at the same path in
// the daemon (make test-docker). It claims host ports 80/443 (network_mode: host), so it must
// not run alongside anything else already using them.
func TestIngressDockerPrivatePublicRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if _, err = cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{}); err == nil {
		t.Fatal("existing Traefik; refusing test")
	}
	cfg := Config{DataDir: t.TempDir()}
	cfg.defaults()
	p := &ingressSetup{cfg: cfg, node: "ingress-integration-test", cli: cli}
	defer p.close()
	defer func() {
		c, e := cli.ContainerInspect(context.Background(), ingressContainer, client.ContainerInspectOptions{})
		if e == nil && c.Container.Config.Labels[ingressOwner] == p.node {
			_, _ = cli.ContainerRemove(context.Background(), c.Container.ID, client.ContainerRemoveOptions{Force: true})
		}
	}()
	worker, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Name: "berth-ingress-test-worker", Config: &container.Config{Image: "busybox:1.37", Cmd: []string{"sleep", "300"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.ContainerRemove(context.Background(), worker.ID, client.ContainerRemoveOptions{Force: true})
	if _, err = cli.ContainerStart(ctx, worker.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	restart, err := p.configure(ctx, false, false)
	if err != nil || !restart {
		t.Fatalf("private preparation %v %v", restart, err)
	}
	checkMode := func(mode, listen string) {
		t.Helper()
		c, e := cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{})
		if e != nil {
			t.Fatal(e)
		}
		if c.Container.Config.Labels[ingressOwner+".mode"] != mode || !strings.Contains(strings.Join(c.Container.Config.Cmd, " "), "--entrypoints.web.address="+listen+":80") {
			t.Fatalf("wrong mode: %+v", c.Container.Config)
		}
	}
	checkMode("private", "127.0.0.1")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("existing worker route")) }))
	defer backend.Close()
	w := &traefik.Writer{Dir: cfg.TraefikDynamicDir, StateFile: filepath.Join(cfg.DataDir, "routes-state.json"), APIURL: cfg.TraefikAPI}
	doc := fmt.Sprintf("http:\n  routers:\n    smoke:\n      rule: 'PathPrefix(`/`)'\n      entryPoints: [web]\n      service: smoke\n  services:\n    smoke:\n      loadBalancer:\n        servers:\n          - url: '%s'\n", backend.URL)
	res, warning, err := w.Apply(ctx, &agentpb.ApplyRoutes{Version: "1", TraefikYaml: []byte(doc), ExpectServices: []string{"smoke"}})
	if err != nil || !res.GetConfirmed() {
		t.Fatalf("route confirmation: %v %s", err, warning)
	}
	if _, err = p.configure(ctx, true, false); err != nil {
		t.Fatal(err)
	}
	checkMode("probe", "")
	probing, e := cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{})
	if e != nil {
		t.Fatal(e)
	}
	if probing.Container.HostConfig.RestartPolicy.Name != "no" || !strings.Contains(strings.Join(probing.Container.Config.Entrypoint, " "), "timeout -s TERM -k 5 120 traefik") {
		t.Fatal("public probe can outlive its deadline")
	}

	res, warning, err = w.Apply(ctx, &agentpb.ApplyRoutes{Version: "2", TraefikYaml: []byte(doc), ExpectServices: []string{"smoke"}})
	if err != nil || !res.GetConfirmed() {
		t.Fatalf("public route confirmation: %v %s", err, warning)
	}
	response, err := http.Get("http://127.0.0.1/")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("route status %d", response.StatusCode)
	}
	// Simulate losing the Agent's watchdog: the container must enforce the lease itself.
	p.mu.Lock()
	p.lease.Stop()
	p.lease = nil
	p.mu.Unlock()
	deadline := time.Now().Add(135 * time.Second)
	for {
		c, e := cli.ContainerInspect(ctx, ingressContainer, client.ContainerInspectOptions{})
		if e != nil {
			t.Fatal(e)
		}
		if !c.Container.State.Running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("temporary public Traefik survived its independent lease")
		}
		time.Sleep(time.Second)
	}
	t.Log("temporary Traefik exited without Agent watchdog")
	p.expire()
	checkMode("private", "127.0.0.1")
	c, err := cli.ContainerInspect(ctx, worker.ID, client.ContainerInspectOptions{})
	if err != nil || !c.Container.State.Running {
		t.Fatal("existing worker interrupted")
	}
	if _, err = p.configure(ctx, true, true); err != nil {
		t.Fatal(err)
	}
	if !p.committed() {
		t.Fatal("activation not persisted")
	}
	p.expire()
	checkMode("public", "")
	if _, err = p.configure(ctx, false, false); err == nil {
		t.Fatal("downgraded a committed ingress")
	}
}
