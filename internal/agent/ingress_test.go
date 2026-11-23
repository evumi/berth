package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/moby/moby/client"
)

// Docker keeps the read-only bind mount it always had. Podman gets the Binds form with "z",
// the only one its Docker-compatible API passes an SELinux relabel through; a path the Binds
// syntax cannot carry falls back to the plain mount.
func TestIngressDynamicMount(t *testing.T) {
	const dir = "/var/lib/berth/agent/traefik/dynamic"
	binds, mounts := ingressDynamicMount(engine.Docker, dir)
	if len(binds) != 0 || len(mounts) != 1 || mounts[0].Source != dir || mounts[0].Target != dir || !mounts[0].ReadOnly {
		t.Fatalf("docker: binds %v mounts %+v", binds, mounts)
	}
	binds, mounts = ingressDynamicMount(engine.Podman, dir)
	if len(mounts) != 0 || len(binds) != 1 || binds[0] != dir+":"+dir+":ro,z" {
		t.Fatalf("podman: binds %v mounts %+v", binds, mounts)
	}
	binds, mounts = ingressDynamicMount(engine.Podman, "/data:odd/dynamic")
	if len(binds) != 0 || len(mounts) != 1 || !mounts[0].ReadOnly {
		t.Fatalf("podman, path with a colon: binds %v mounts %+v", binds, mounts)
	}
}

func TestIngressRefusesOpeningBeforeRoutes(t *testing.T) {
	d := &dispatcher{log: slog.Default(), ingress: &ingressSetup{}}
	r := d.execute(context.Background(), "open", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_ConfigureIngress{ConfigureIngress: &agentpb.ConfigureIngress{Public: true}}})
	if r.Ok || !strings.Contains(r.Error, "confirmed routes") {
		t.Fatalf("opened before readiness: %+v", r)
	}
}
func TestIngressPluginGate(t *testing.T) {
	d := &dispatcher{log: slog.Default(), ingress: &ingressSetup{cfg: Config{Version: "v1.2.3"}}}
	for _, r := range []*agentpb.ConfigureIngress{{WafEnabled: true}, {MoeEnabled: true}, {GeoEnabled: true, GeoRevision: "new"}} {
		if err := d.ingressPluginsReady(r); err == nil {
			t.Fatalf("accepted missing plugin: %+v", r)
		}
	}
	if pluginRunning(core.WAFPluginStatus{State: "running", Version: "v1.2.3"}, "v1.2.3") {
		t.Fatal("accepted unisolated plugin")
	}
	if pluginRunning(core.WAFPluginStatus{State: "running", Version: "v1.2.2", Isolated: true}, "v1.2.3") {
		t.Fatal("accepted old plugin")
	}
}
func TestIngressNeverReplacesUnownedContainer(t *testing.T) {
	mutations := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			mutations++
			http.Error(w, "unexpected", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "existing", "Config": map[string]any{"Labels": map[string]string{"berth.system": "traefik"}}, "State": map[string]any{"Running": true}})
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	cfg := Config{DataDir: t.TempDir()}
	cfg.defaults()
	p := &ingressSetup{cli: cli, cfg: cfg, node: "n"}
	if _, err = p.configure(context.Background(), false, false); err == nil {
		t.Fatal("adopted foreign container")
	}
	if mutations != 0 {
		t.Fatal("changed foreign container")
	}
	if ingressPrepared(cfg.DataDir) {
		t.Fatal("persisted ingress without successful preparation")
	}
}

// TestIngressResetRemovesContainerAndMarker reproduces the leftover state after a failed
// promotion: the agent had already written its durable ingress-enabled marker (on the first
// successful "prepare") and created its owned Traefik container, but the panel never reached
// "ready". A ConfigureIngress{Reset: true} dispatch (what manager.rollback now sends) must
// remove both, so a later agent restart does not start Edge, relay and the plugin managers for
// a node the panel no longer considers an ingress candidate.
func TestIngressResetRemovesContainerAndMarker(t *testing.T) {
	var removed bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "existing", "Config": map[string]any{"Labels": map[string]string{ingressOwner: "n"}}, "State": map[string]any{"Running": true}})
		case http.MethodDelete:
			removed = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected method "+r.Method, 500)
		}
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	cfg := Config{DataDir: t.TempDir()}
	cfg.defaults()
	if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "ingress-enabled"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &ingressSetup{cli: cli, cfg: cfg, node: "n"}
	d := &dispatcher{log: slog.Default(), ingress: p}
	r := d.execute(context.Background(), "reset", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_ConfigureIngress{ConfigureIngress: &agentpb.ConfigureIngress{Reset_: true}}})
	if !r.Ok {
		t.Fatalf("reset refused: %+v", r)
	}
	if !removed {
		t.Fatal("did not remove the owned Traefik container")
	}
	if ingressPrepared(cfg.DataDir) {
		t.Fatal("ingress-enabled marker survived a reset")
	}
}

// TestIngressResetRefusesAfterCommit mirrors the existing downgrade guard: a reset must never
// undo a node that actually committed (a lost commit ACK means the panel's "never committed"
// belief cannot be trusted).
func TestIngressResetRefusesAfterCommit(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	cfg.defaults()
	if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "ingress-committed"), []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &ingressSetup{cfg: cfg, node: "n"}
	if err := p.reset(context.Background()); err == nil {
		t.Fatal("reset a committed ingress")
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "ingress-committed")); err != nil {
		t.Fatal("removed state for a committed node")
	}
}
func TestIngressRejectsPublicManagementEndpoints(t *testing.T) {
	for _, addr := range []string{"http://0.0.0.0:8082", "http://example.com:8082", "https://127.0.0.1:8082", "http://127.0.0.1", "http://user@127.0.0.1:8082"} {
		if _, err := loopbackEndpoint(addr); err == nil {
			t.Fatalf("accepted %s", addr)
		}
	}
}

// TestTraefikArgsHTTP3OnlyOnCommittedPublicListener: HTTP/3 is advertised to real clients only
// once a node's ingress is actually committed. A probe listener (torn down within two minutes if
// the panel never confirms it) and the private/loopback listener must never carry it.
func TestTraefikArgsHTTP3OnlyOnCommittedPublicListener(t *testing.T) {
	for _, tc := range []struct {
		mode, listen string
		want         bool
	}{
		{"private", "127.0.0.1", false},
		{"probe", "", false},
		{"public", "", true},
	} {
		args := traefikArgs(tc.mode, tc.listen, "127.0.0.1:8082", "127.0.0.1:8083", "/data/traefik/dynamic")
		cmd := strings.Join(args, " ")
		if got := strings.Contains(cmd, "--entrypoints.websecure.http3"); got != tc.want {
			t.Fatalf("mode %s: http3 present=%v, want %v (%v)", tc.mode, got, tc.want, args)
		}
		// Unconditional flags still carry the listener's own address, whatever mode decides.
		if !strings.Contains(cmd, "--entrypoints.websecure.address="+tc.listen+":443") {
			t.Fatalf("mode %s: missing websecure address: %v", tc.mode, args)
		}
	}
}

// A failed public probe removes the marker but leaves healthy Edge/relay listeners.
// Retrying must recreate the marker without a delayed restart erasing fresh routes.
func TestIngressRetryDoesNotRestartHealthyListeners(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "prepared", "Config": map[string]any{"Labels": map[string]string{ingressOwner: "n", ingressOwner + ".mode": "private"}}, "State": map[string]any{"Running": true}})
	}))
	defer srv.Close()
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	cfg := Config{DataDir: t.TempDir()}
	cfg.defaults()
	d := &dispatcher{
		log: slog.Default(), ingress: &ingressSetup{cli: cli, cfg: cfg, node: "n"},
		ingressListenersReady: func() bool { return true }, ingressRoutesReady: true,
		// No updater: scheduling an unnecessary restart panics, as the old retry did.
	}
	r := d.execute(context.Background(), "retry", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_ConfigureIngress{ConfigureIngress: &agentpb.ConfigureIngress{}}})
	if !r.Ok || !ingressPrepared(cfg.DataDir) {
		t.Fatalf("retry: %+v", r)
	}
	if d.ingressRoutesReady {
		t.Fatal("retry retained the previous container's route confirmation")
	}
}
