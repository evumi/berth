package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func TestParseKind(t *testing.T) {
	for in, want := range map[string]Kind{"": Docker, "docker": Docker, " Podman ": Podman} {
		if got, err := ParseKind(in); err != nil || got != want {
			t.Errorf("ParseKind(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseKind("containerd"); err == nil {
		t.Error("containerd accepted")
	}
}

func TestConfigHost(t *testing.T) {
	t.Setenv(EnvKind, "")
	t.Setenv(EnvSocket, "")
	t.Setenv("CONTAINER_HOST", "")
	if h := (Config{}).Host(); h != "" {
		t.Errorf("docker default host = %q, want the client's environment default", h)
	}
	if h := (Config{Kind: Podman}).Host(); h != DefaultPodmanSocket {
		t.Errorf("podman default host = %q", h)
	}
	if h := (Config{Kind: Podman, Socket: "/run/user/0/podman.sock"}).Host(); h != "unix:///run/user/0/podman.sock" {
		t.Errorf("bare path = %q", h)
	}
	t.Setenv("CONTAINER_HOST", "tcp://127.0.0.1:1234")
	if h := (Config{Kind: Podman}).Host(); h != "tcp://127.0.0.1:1234" {
		t.Errorf("CONTAINER_HOST = %q", h)
	}
	if h := (Config{}).Host(); h != "" {
		t.Errorf("CONTAINER_HOST must not move a Docker node: %q", h)
	}
	t.Setenv(EnvKind, "podman")
	t.Setenv(EnvSocket, "unix:///tmp/p.sock")
	if c := (Config{}); c.EngineKind() != Podman || c.Host() != "unix:///tmp/p.sock" {
		t.Errorf("env selection = %q %q", c.EngineKind(), c.Host())
	}
	if c := (Config{Kind: Docker}); c.EngineKind() != Docker {
		t.Error("an explicit kind must win over the environment")
	}
	t.Setenv(EnvKind, "lxc")
	if _, err := (Config{}).NewClient(); err == nil {
		t.Error("an unknown engine in the environment must be an error, not Docker")
	}
}

// A leftover DOCKER_API_VERSION pins a version Podman does not serve; it must not reach the
// Podman client, and must keep working for Docker.
func TestPodmanClientIgnoresDockerEnv(t *testing.T) {
	t.Setenv(EnvKind, "")
	t.Setenv(EnvSocket, "")
	t.Setenv("DOCKER_API_VERSION", "1.52")
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1")
	p, err := (Config{Kind: Podman}).NewClient()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.DaemonHost() != DefaultPodmanSocket || p.ClientVersion() == "1.52" {
		t.Fatalf("podman client took Docker's environment: host %q version %q", p.DaemonHost(), p.ClientVersion())
	}
	d, err := (Config{}).NewClient()
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.DaemonHost() != "tcp://127.0.0.1:1" || d.ClientVersion() != "1.52" {
		t.Fatalf("docker client lost its environment: host %q version %q", d.DaemonHost(), d.ClientVersion())
	}
}

func TestKindContracts(t *testing.T) {
	if table, hook := Docker.FirewallHook(); table != "filter" || hook != "DOCKER-USER" || Docker.CertsDir() != "/etc/docker/certs.d" || !Docker.EmbeddedDNS() {
		t.Error("Docker's contracts changed")
	}
	if table, hook := Podman.FirewallHook(); table != "mangle" || hook != "FORWARD" || Podman.CertsDir() != "/etc/containers/certs.d" || Podman.EmbeddedDNS() {
		t.Error("Podman's contracts changed")
	}
}

func TestLogConfig(t *testing.T) {
	docker := container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}}
	if got := Docker.LogConfig(docker); got.Type != "json-file" || got.Config["max-file"] != "3" || got.Config["max-size"] != "10m" {
		t.Fatalf("docker: %+v", got)
	}
	// One file on Podman: the whole budget, and no max-file.
	if got := Podman.LogConfig(docker); got.Type != "k8s-file" || got.Config["max-size"] != "30m" || len(got.Config) != 1 {
		t.Fatalf("podman: %+v", got)
	}
	if got := Podman.LogConfig(container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10240k", "max-file": "3"}}); got.Config["max-size"] != "30720k" {
		t.Fatalf("podman k: %+v", got)
	}
	if got := Podman.LogConfig(container.LogConfig{Type: "json-file"}); got.Type != "k8s-file" || len(got.Config) != 0 {
		t.Fatalf("podman no cap: %+v", got)
	}
	if got := Podman.LogConfig(container.LogConfig{Type: "journald"}); got.Type != "journald" {
		t.Fatalf("another driver is left alone: %+v", got)
	}
}

// fakeEngine serves the three endpoints Verify reads.
func fakeEngine(t *testing.T, version map[string]any, host map[string]any) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.44")
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/libpod/info"):
			t.Error("the agent must not call Podman's native API")
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "/info"):
			_ = json.NewEncoder(w).Encode(host)
		case strings.HasSuffix(r.URL.Path, "/version"):
			_ = json.NewEncoder(w).Encode(version)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost("tcp://" + strings.TrimPrefix(srv.URL, "http://")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	return cli
}

func podmanVersion(v string) map[string]any {
	return podmanVersionAPI(v, "1.44")
}

func podmanVersionAPI(v, api string) map[string]any {
	return map[string]any{"Version": v, "ApiVersion": api, "Components": []map[string]any{{"Name": "Podman Engine", "Version": v}}}
}

func podmanHost(rootless bool, cgroup string) map[string]any {
	opts := []string{"name=seccomp,profile=default"}
	if rootless {
		opts = append(opts, "name=rootless")
	}
	return map[string]any{"SecurityOptions": opts, "CgroupVersion": cgroup}
}

func TestVerify(t *testing.T) {
	ctx := context.Background()
	dockerV := map[string]any{"Version": "29.5.2", "ApiVersion": "1.52", "Components": []map[string]any{{"Name": "Engine", "Version": "29.5.2"}}}

	inf, err := (Config{Kind: Docker}).Verify(ctx, fakeEngine(t, dockerV, nil))
	if err != nil || inf.Kind != Docker || inf.Version != "29.5.2" {
		t.Fatalf("docker: %+v %v", inf, err)
	}
	inf, err = (Config{Kind: Podman}).Verify(ctx, fakeEngine(t, podmanVersion("6.2.0"), podmanHost(false, "2")))
	if err != nil || inf.Kind != Podman || inf.Version != "6.2.0" {
		t.Fatalf("podman: %+v %v", inf, err)
	}

	// Either engine behind the other's flag is refused, never adopted.
	if _, err := (Config{Kind: Docker}).Verify(ctx, fakeEngine(t, podmanVersion("6.2.0"), podmanHost(false, "2"))); !errors.Is(err, ErrMismatch) {
		t.Fatalf("podman behind docker: %v", err)
	}
	if _, err := (Config{Kind: Podman}).Verify(ctx, fakeEngine(t, dockerV, nil)); !errors.Is(err, ErrMismatch) {
		t.Fatalf("docker behind podman: %v", err)
	}

	for name, tc := range map[string]struct {
		version map[string]any
		host    map[string]any
		want    string
	}{
		"old": {podmanVersion("4.9.3"), podmanHost(false, "2"), "too old"},
		// 5.x isolates Berth's networks from each other only, and 5.8.0/5.8.1 lose
		// unless-stopped containers on reboot: the whole major is refused.
		"podman 5": {podmanVersion("5.8.10"), podmanHost(false, "2"), "too old"},
		"old api":  {podmanVersionAPI("6.0.0", "1.41"), podmanHost(false, "2"), "Docker API 1.41"},
		"garbage":  {podmanVersion("unknown"), podmanHost(false, "2"), "not understood"},
		"rootless": {podmanVersion("6.2.0"), podmanHost(true, "2"), "rootless"},
		"cgroupv1": {podmanVersion("6.2.0"), podmanHost(false, "1"), "cgroup"},
	} {
		_, err := (Config{Kind: Podman}).Verify(ctx, fakeEngine(t, tc.version, tc.host))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	for _, v := range []string{"6.0.0", "6.0.0-rc1", "6.2.0", "10.1.0"} {
		if _, err := (Config{Kind: Podman}).Verify(ctx, fakeEngine(t, podmanVersion(v), podmanHost(false, "2"))); err != nil {
			t.Errorf("podman %s refused: %v", v, err)
		}
	}
}

func TestPodmanRuntimePath(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "usr-bin"), filepath.Join(dir, "usr-local-bin")
	for _, d := range []string{first, second, filepath.Join(dir, "opt")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dirs := []string{first, second}
	stock := filepath.Join(first, "runsc") // what /info shows for an untouched containers.conf

	// Podman's /info lists runsc whether or not it is installed; only the binary counts.
	if p := podmanRuntimePath(stock, "runsc", dirs); p != "" {
		t.Fatalf("found %q with nothing installed", p)
	}
	installed := filepath.Join(second, "runsc")
	if err := os.WriteFile(installed, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := podmanRuntimePath(stock, "runsc", dirs); p != "" {
		t.Fatalf("a non-executable file counted: %q", p)
	}
	if err := os.Chmod(installed, 0o755); err != nil {
		t.Fatal(err)
	}
	if p := podmanRuntimePath(stock, "runsc", dirs); p != installed {
		t.Fatalf("stock search path: %q", p)
	}

	// A path the operator (or Berth's drop-in, once loaded) configured is the only candidate.
	custom := filepath.Join(dir, "opt", "runsc")
	if p := podmanRuntimePath(custom, "runsc", dirs); p != "" {
		t.Fatalf("configured path missing, yet found %q", p)
	}
	if err := os.WriteFile(custom, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if p := podmanRuntimePath(custom, "runsc", dirs); p != custom {
		t.Fatalf("configured path: %q", p)
	}
	// Installed is not enough: Berth registers the runtime once its smoke test passed.
	conf := filepath.Join(dir, "conf.d")
	if podmanRuntimeFound(stock, "runsc", conf, dirs) {
		t.Fatal("an unregistered runtime was found")
	}
	if _, _, err := ApplyPodmanRuntime(conf, "runsc", installed, false); err != nil {
		t.Fatal(err)
	}
	if !podmanRuntimeFound(stock, "runsc", conf, dirs) {
		t.Fatal("a registered, installed runtime was not found")
	}
	if podmanRuntimeFound("", "runsc", conf, dirs) {
		t.Fatal("a runtime /info does not list was found")
	}
	if _, _, err := ApplyPodmanRuntime(conf, "runsc", "", true); err != nil {
		t.Fatal(err)
	}
	if podmanRuntimeFound(stock, "runsc", conf, dirs) {
		t.Fatal("a runtime whose registration was removed is still found")
	}
}

func TestPodmanRuntimeDropIn(t *testing.T) {
	conf := filepath.Join(t.TempDir(), "conf.d")
	other := "/opt/gvisor/runsc"
	changed, doc, err := ApplyPodmanRuntime(conf, "runsc", other, false)
	if err != nil || !changed || string(doc) != "# Written by berth-agent setup-runtime. Removed by --remove.\n[engine.runtimes]\nrunsc = [\""+other+"\"]\n" {
		t.Fatalf("apply: %v %v %q", changed, err, doc)
	}
	if changed, _, err := ApplyPodmanRuntime(conf, "runsc", other, false); err != nil || changed {
		t.Fatalf("second apply: %v %v", changed, err)
	}
	if changed, _, err := ApplyPodmanRuntime(conf, "runsc", "", true); err != nil || !changed {
		t.Fatalf("remove: %v %v", changed, err)
	}
	if changed, _, err := ApplyPodmanRuntime(conf, "runsc", "", true); err != nil || changed {
		t.Fatalf("second remove: %v %v", changed, err)
	}

	for _, bad := range []string{"relative/runsc", "/opt/run\"sc", "/opt/a\nb", "/opt/../etc/x", `/opt/a\b`} {
		if _, err := RenderPodmanRuntime("runsc", bad); err == nil {
			t.Errorf("path %q accepted", bad)
		}
	}
	for _, bad := range []string{"", "Runsc", "a b", "x]\ny"} {
		if _, err := RenderPodmanRuntime(bad, "/usr/bin/runsc"); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
}
