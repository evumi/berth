package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
)

// podmanFake is one Podman API socket: it records compat creates and answers libpod inspects.
type podmanFake struct {
	mu        sync.Mutex
	creates   []container.HostConfig
	runtime   string // libpod OCIRuntime of every container
	userStop  bool
	defaultRT string // libpod info
	host      string
}

func newPodmanFake(t *testing.T, runtime string) *podmanFake {
	t.Helper()
	f := &podmanFake{runtime: runtime}
	sock := filepath.Join(t.TempDir(), "p.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(f.serve)}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	f.host = "unix://" + sock
	return f
}

func (f *podmanFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/containers/create"):
		var body struct{ HostConfig container.HostConfig }
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		f.creates = append(f.creates, body.HostConfig)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "c1", "Warnings": []string{}})
	case strings.Contains(r.URL.Path, "/libpod/containers/") && strings.HasSuffix(r.URL.Path, "/json"):
		_ = json.NewEncoder(w).Encode(map[string]any{"OCIRuntime": f.runtime, "State": map[string]any{"StoppedByUser": f.userStop}})
	case strings.HasSuffix(r.URL.Path, "/libpod/info"):
		_ = json.NewEncoder(w).Encode(map[string]any{"host": map[string]any{"ociRuntime": map[string]any{"name": "x", "path": f.defaultRT}}})
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		http.NotFound(w, r)
	}
}

func (f *podmanFake) created() []container.HostConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.creates)
}

func podmanRuntime(t *testing.T, main, sandbox *podmanFake) *Runtime {
	t.Helper()
	cli, err := client.New(client.WithHost(main.host), client.WithAPIVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	sb, err := client.New(client.WithHost(sandbox.host), client.WithAPIVersion("1.44"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(engine.EnvSandboxSocket, sandbox.host)
	return &Runtime{cli: cli, sandbox: sb, libpod: engine.NewLibpod(main.host), engine: engine.Config{Kind: engine.Podman, Socket: main.host}, log: slog.New(slog.DiscardHandler)}
}

// On Podman a gVisor container is created through the runsc service with labelling off and
// checked through the native inspect; every other container goes to the main service as before.
func TestPodmanSandboxCreate(t *testing.T) {
	ctx := context.Background()
	main, sandbox := newPodmanFake(t, "/usr/local/lib/gvisor/runsc"), newPodmanFake(t, "")
	r := podmanRuntime(t, main, sandbox)

	opts := createOptions(validReq(), netip.MustParseAddr("10.0.0.1"), RuntimeGVisor)
	if _, err := r.create(ctx, opts); err != nil {
		t.Fatal(err)
	}
	if got := sandbox.created(); len(got) != 1 || !slices.Contains(got[0].SecurityOpt, "label=disable") || !slices.Contains(got[0].SecurityOpt, "no-new-privileges:true") {
		t.Fatalf("sandbox creates: %+v", got)
	}
	if slices.Contains(opts.HostConfig.SecurityOpt, "label=disable") {
		t.Fatal("caller's options were changed")
	}
	if err := r.checkRuntime(ctx, "c1", RuntimeGVisor); err != nil {
		t.Fatalf("runsc container rejected: %v", err)
	}

	if _, err := r.create(ctx, createOptions(validReq(), netip.MustParseAddr("10.0.0.1"), "")); err != nil {
		t.Fatal(err)
	}
	if got := main.created(); len(got) != 1 || slices.Contains(got[0].SecurityOpt, "label=disable") {
		t.Fatalf("main creates: %+v", got)
	}

	main.runtime = "crun"
	if err := r.checkRuntime(ctx, "c1", RuntimeGVisor); err == nil {
		t.Fatal("a crun container passed as runsc")
	}
}

// runsc counts on Podman only while its runsc API service answers with runsc.
func TestPodmanSandboxReady(t *testing.T) {
	main, sandbox := newPodmanFake(t, ""), newPodmanFake(t, "")
	r := podmanRuntime(t, main, sandbox)
	for _, tc := range []struct {
		rt   string
		want bool
	}{{"/usr/local/lib/gvisor/runsc", true}, {"/usr/bin/crun", false}} {
		sandbox.mu.Lock()
		sandbox.defaultRT = tc.rt
		sandbox.mu.Unlock()
		if got := r.sandboxReady(context.Background()); got != tc.want {
			t.Fatalf("%s: ready = %v", tc.rt, got)
		}
	}
	t.Setenv(engine.EnvSandboxSocket, "unix://"+filepath.Join(t.TempDir(), "missing.sock"))
	if r.sandboxReady(context.Background()) {
		t.Fatal("ready without a service")
	}
}

// `podman stop` reads as a stop (honoured by the panel), a reboot's or a crash's exit as a die.
func TestPodmanUserStop(t *testing.T) {
	main, sandbox := newPodmanFake(t, ""), newPodmanFake(t, "")
	r := podmanRuntime(t, main, sandbox)
	die := &agentpb.ContainerEvent{InstanceId: "ins_a", ContainerId: "c1", Action: "die", ExitCode: 137}
	if r.userStop(context.Background(), die) != nil {
		t.Fatal("a crash became a stop")
	}
	main.mu.Lock()
	main.userStop = true
	main.mu.Unlock()
	stop := r.userStop(context.Background(), die)
	if stop == nil || stop.Action != "stop" || stop.InstanceId != "ins_a" || die.Action != "die" {
		t.Fatalf("stop = %v, die = %v", stop, die)
	}
	if r.userStop(context.Background(), &agentpb.ContainerEvent{ContainerId: "c1", Action: "start"}) != nil {
		t.Fatal("start became a stop")
	}
	docker := &Runtime{engine: engine.Config{Kind: engine.Docker}}
	if docker.userStop(context.Background(), die) != nil {
		t.Fatal("docker synthesizes stops")
	}
}

// On a Podman node the forwarder's resolver is the network's own DNS address (not the gateway,
// where aardvark-dns answers), and it reaches both services a container can be created through:
// aardvark-dns forwards names it does not know to the container's --dns servers, in order, so
// the first one must be the agent's address and the rest the host's resolvers. A runsc
// container is created with the same settings through the runsc service.
func TestPodmanAgentDNS(t *testing.T) {
	ctx := context.Background()
	main, sandbox := newPodmanFake(t, "/usr/local/lib/gvisor/runsc"), newPodmanFake(t, "")
	r := podmanRuntime(t, main, sandbox)
	dnsVIP, fb := netip.MustParseAddr("198.18.0.9"), netip.MustParseAddr("192.0.2.53")
	rc := &ContainerResolver{Servers: []netip.Addr{dnsVIP, fb}, Search: []string{"agent.berth.internal"}, Options: []string{"edns0", "ndots:15"}}
	for _, tc := range []struct {
		name    string
		runtime string
		svc     *podmanFake
	}{{"runc", "", main}, {"runsc", RuntimeGVisor, sandbox}} {
		opts := createOptions(validReq(), netip.MustParseAddr("10.0.0.1"), tc.runtime)
		withResolver(&opts, rc)
		if _, err := r.create(ctx, opts); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := tc.svc.created()
		if len(got) != 1 {
			t.Fatalf("%s: creates %+v", tc.name, got)
		}
		h := got[0]
		if fmt.Sprint(h.DNS) != "[198.18.0.9 192.0.2.53]" || fmt.Sprint(h.DNSSearch) != "[agent.berth.internal]" || fmt.Sprint(h.DNSOptions) != "[edns0 ndots:15]" {
			t.Fatalf("%s: DNS %v search %v options %v", tc.name, h.DNS, h.DNSSearch, h.DNSOptions)
		}
		if opts.Config.Labels[LabelResolver] != ResolverAgent {
			t.Fatalf("%s: labels %v", tc.name, opts.Config.Labels)
		}
	}
}
