package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/mesh"
	"github.com/evumi/berth/internal/agentpb"
)

// fakeTailscale is a tailscale CLI that never touches the host: `up` succeeds and `status`
// reports the configured address once logged in.
type fakeTailscale struct {
	mu   sync.Mutex
	ip   string
	up   bool
	args [][]string
}

func (f *fakeTailscale) Run(_ context.Context, name string, args []string, _ []string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.args = append(f.args, args)
	switch args[0] {
	case "up":
		f.up = true
		return nil, nil
	case "status":
		if !f.up {
			return []byte(`{"BackendState":"NeedsLogin","Self":{}}`), nil
		}
		return []byte(`{"BackendState":"Running","Self":{"TailscaleIPs":["` + f.ip + `"],"Tags":["tag:berth-worker"]},
			"Peer":{"p":{"TailscaleIPs":["100.64.0.1"],"Tags":["tag:berth-ingress"],"Online":true}}}`), nil
	case "ping":
		return []byte("pong from ing (100.64.0.1) via DERP(berth) in 2ms\ndirect connection not established\n"), errors.New("exit status 1")
	}
	return nil, errors.New("unexpected tailscale call")
}

// noTailscale is a host without the CLI: a developer's own tailscale is never run.
type noTailscale struct{}

func (noTailscale) Run(context.Context, string, []string, []string) ([]byte, error) {
	return nil, exec.ErrNotFound
}

type switchingRuntime struct {
	*fakeRuntime
	mu      sync.Mutex
	backend string
}

func (s *switchingRuntime) SetBackendIP(_ context.Context, ip string) error {
	s.mu.Lock()
	s.backend = ip
	s.mu.Unlock()
	return nil
}

func TestJoinMeshSwitchesBackend(t *testing.T) {
	ts := &fakeTailscale{ip: "100.64.0.7"}
	rt := &switchingRuntime{fakeRuntime: &fakeRuntime{}, backend: "127.0.0.1"}
	s := newSink()
	d := newTestDispatcher(t, rt.fakeRuntime, s)
	dir := t.TempDir()
	d.mesh = &mesh.Joiner{Exec: ts, TempDir: dir}
	d.meshNode = &meshNode{joiner: d.mesh, dataDir: dir, rt: rt, backend: "127.0.0.1"}
	d.nodeID = "node_ABC"

	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "j1", Cmd: &agentpb.PanelMessage_Mesh{Mesh: &agentpb.JoinMesh{
		LoginServer: "https://hs.example.com", AuthKey: "hskey-auth-secret-1",
	}}})
	res := s.nextResult(t, "j1")
	if !res.GetOk() || res.GetMesh().GetMeshIp() != "100.64.0.7" || !res.GetMesh().GetRelayed() {
		t.Fatalf("result %v", res)
	}
	if rt.backend != "100.64.0.7" {
		t.Fatalf("backend %s", rt.backend)
	}
	backend, meshIP, relayed := d.meshNode.snapshot()
	if backend != "100.64.0.7" || meshIP != "100.64.0.7" || !relayed {
		t.Fatalf("snapshot %s %s %v", backend, meshIP, relayed)
	}
	st, ok := loadMeshState(dir)
	if !ok || st.MeshIP != "100.64.0.7" || st.LoginServer != "https://hs.example.com" {
		t.Fatalf("mesh state %+v", st)
	}
	if fi, _ := os.Stat(filepath.Join(dir, MeshFile)); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mesh.json mode %v", fi.Mode())
	}
	up := strings.Join(ts.args[0], " ")
	if !strings.Contains(up, "--hostname=berth-node-abc") || strings.Contains(up, "hskey-auth-secret-1") {
		t.Fatalf("tailscale up %q", up)
	}

	// An explicit --backend-ip is never replaced.
	mn := &meshNode{joiner: d.mesh, dataDir: t.TempDir(), rt: rt, backend: "10.0.0.9", explicit: true}
	rt.backend = "10.0.0.9"
	if _, err := mn.join(context.Background(), &agentpb.JoinMesh{LoginServer: "https://hs", AuthKey: "k"}, "h"); err != nil {
		t.Fatal(err)
	}
	if rt.backend != "10.0.0.9" {
		t.Fatal("explicit backend replaced")
	}
}

type recordingPusher struct {
	image string
	auth  *agentpb.RegistryAuth
	err   error
}

func (p *recordingPusher) PushImage(_ context.Context, image string, auth *agentpb.RegistryAuth) error {
	p.image, p.auth = image, auth
	return p.err
}

type pushCheckBuilder struct{ sawPush bool }

func (b *pushCheckBuilder) Build(_ context.Context, req *agentpb.Build, log func([]byte)) (*agentpb.BuildResult, error) {
	b.sawPush = req.GetPush() != nil
	return &agentpb.BuildResult{Image: req.GetImage(), Builder: "dockerfile"}, nil
}

func TestRegistryPushAndTrust(t *testing.T) {
	const ca = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	s := newSink()
	d := newTestDispatcher(t, &fakeRuntime{}, s)
	b := &pushCheckBuilder{}
	p := &recordingPusher{}
	certs := t.TempDir()
	d.builder, d.pusher, d.certsDir = b, p, certs
	d.caPEM = func() []byte { return []byte(ca) }
	auth := &agentpb.RegistryAuth{Server: "100.64.0.1:5000", Username: "berth", Password: "registry-pass-123"}
	img := "100.64.0.1:5000/org_a/svc_b:dep_c"
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "b1", Cmd: &agentpb.PanelMessage_Build{Build: &agentpb.Build{
		OrgId: "org_a", Image: img, Push: auth,
	}}})
	if res := s.nextResult(t, "b1"); !res.GetOk() {
		t.Fatalf("build %v", res)
	}
	if b.sawPush || p.image != img || p.auth.GetPassword() != "registry-pass-123" {
		t.Fatalf("builder saw push %v, pushed %q", b.sawPush, p.image)
	}
	got, err := os.ReadFile(filepath.Join(certs, "100.64.0.1:5000", "ca.crt"))
	if err != nil || string(got) != ca {
		t.Fatalf("ca.crt %q %v", got, err)
	}

	// A failed push fails the build, redacted.
	p.err = errors.New("push denied: registry-pass-123")
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "b2", Cmd: &agentpb.PanelMessage_Build{Build: &agentpb.Build{
		OrgId: "org_a", Image: img, Push: auth,
	}}})
	res := s.nextResult(t, "b2")
	if res.GetOk() || strings.Contains(res.GetError(), "registry-pass-123") {
		t.Fatalf("failed push %v", res)
	}

	// Pulls from the registry trust it first.
	certs2 := t.TempDir()
	d.certsDir = certs2
	d.handle(context.Background(), context.Background(), &agentpb.PanelMessage{RequestId: "p1", Cmd: &agentpb.PanelMessage_Pull{Pull: &agentpb.PullImage{Image: img, Auth: auth}}})
	s.nextResult(t, "p1") // the fake runtime refuses pulls; the CA is written before
	if _, err := os.Stat(filepath.Join(certs2, "100.64.0.1:5000", "ca.crt")); err != nil {
		t.Fatal(err)
	}
}

func TestTrustRegistryRejectsPaths(t *testing.T) {
	dir := t.TempDir()
	for _, s := range []string{"../etc:5000", "a/b:5000", "host", "host:5000/x", "..:1"} {
		if err := TrustRegistry(dir, s, []byte("x")); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
	for _, s := range []string{"100.64.0.1:5000", "registry.internal:5000", "[fd7a::1]:5000"} {
		if err := TrustRegistry(dir, s, []byte("x")); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
	}
	if meshHostname("node_ABC_def") != "berth-node-abc-def" {
		t.Fatal(meshHostname("node_ABC_def"))
	}
}

func startFakeExecDockerSocket(t *testing.T, name string, execHits *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.51")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
		case strings.HasSuffix(r.URL.Path, "/version"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Version":    "28.0.0",
				"ApiVersion": "1.51",
				"Components": []map[string]any{{"Name": "Engine", "Version": "28.0.0"}},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			if strings.Contains(r.URL.RawQuery, docker.LabelSandboxWarm) {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_ = json.NewEncoder(w).Encode([]container.Summary{{
				ID:    "ctr_sbx_1",
				State: container.StateRunning,
				Labels: map[string]string{
					docker.LabelManaged: "1",
					docker.LabelSandbox: "sbx_1",
					docker.LabelOrg:     "org_a",
				},
			}})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/ctr_sbx_1/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:    "ctr_sbx_1",
				State: &container.State{Running: true},
				Config: &container.Config{
					Labels: map[string]string{
						docker.LabelManaged:   "1",
						docker.LabelSandbox:   "sbx_1",
						docker.LabelOrg:       "org_a",
						docker.LabelRedactEnv: "SECRET_KEY",
					},
					Env: []string{"SECRET_KEY=sbx_secret_" + name},
				},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/ctr_svc_1/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:    "ctr_svc_1",
				State: &container.State{Running: true},
				Config: &container.Config{
					Labels: map[string]string{
						docker.LabelManaged:  "1",
						docker.LabelInstance: "ins_1",
					},
				},
			})
		case r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/archive"):
			w.Header().Set("X-Docker-Container-Path-Stat", "e30=")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec"):
			execHits.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"Id": "ex_" + name})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/exec/") && strings.HasSuffix(r.URL.Path, "/start"):
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			_ = rw.Flush()
			_ = conn.Close()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return "tcp://" + srv.Listener.Addr().String()
}

func TestMeshRuntimeExecRoutesSandboxToJobsAndServiceToCur(t *testing.T) {
	ctx := context.Background()
	var jobsHits, curHits atomic.Int32
	jobsSock := startFakeExecDockerSocket(t, "jobs", &jobsHits)
	curSock := startFakeExecDockerSocket(t, "cur", &curHits)

	m, err := newMeshRuntime(ctx, docker.Options{
		Engine:    engine.Config{Kind: engine.Docker, Socket: jobsSock},
		BackendIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Replace m.cur via SetBackendIP (pointing the new runtime at curSock so we can observe
	// routing unambiguously while m.jobs remains on jobsSock).
	m.opts.Engine.Socket = curSock
	if err := m.SetBackendIP(ctx, "100.64.0.7"); err != nil {
		t.Fatal(err)
	}
	if m.rt() == m.jobs {
		t.Fatal("expected SetBackendIP to replace m.cur while preserving m.jobs")
	}

	// 1. Sandbox PTY Exec MUST route to m.jobs (never m.cur).
	sbxHandle, err := m.Exec(ctx, &agentpb.ExecStart{
		SandboxId: "sbx_1",
		OrgId:     "org_a",
		Argv:      []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatalf("sandbox Exec err = %v", err)
	}
	_ = sbxHandle.Proc.Close()
	if jobsHits.Load() != 1 || curHits.Load() != 0 {
		t.Fatalf("sandbox Exec routed wrong: jobsHits=%d curHits=%d", jobsHits.Load(), curHits.Load())
	}
	if !slices.Contains(sbxHandle.Redact, "sbx_secret_jobs") {
		t.Fatalf("sandbox Exec did not use m.jobs redaction state: %v", sbxHandle.Redact)
	}

	// 2. Service PTY Exec MUST route to m.cur (never m.jobs).
	svcHandle, err := m.Exec(ctx, &agentpb.ExecStart{
		InstanceId:  "ins_1",
		ContainerId: "ctr_svc_1",
		Argv:        []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatalf("service Exec err = %v", err)
	}
	_ = svcHandle.Proc.Close()
	if jobsHits.Load() != 1 || curHits.Load() != 1 {
		t.Fatalf("service Exec routed wrong: jobsHits=%d curHits=%d", jobsHits.Load(), curHits.Load())
	}
}

// Hello reads the Tailscale version once; heartbeats and later Hellos reuse what the mesh loop
// read. A node that has Tailscale but did not join reports it too.
func TestTailscaleVersionReuse(t *testing.T) {
	ctx := context.Background()
	ts := &versionExec{version: "1.104.7-t0a1b2c3d4-g5e6f7a8b9"}
	m := &meshNode{joiner: &mesh.Joiner{Exec: ts}}
	for range 3 {
		if v := m.tailscaleVersion(ctx); v != "1.104.7" {
			t.Fatalf("version %q", v)
		}
	}
	if ts.calls != 1 {
		t.Fatalf("status ran %d times for Hello, want 1", ts.calls)
	}
	ts.version = "1.106.1-t0a1b2c3d4"
	if err := m.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if v := m.joiner.Version(); v != "1.106.1" || ts.calls != 2 {
		t.Fatalf("after an upgrade: %q after %d calls", v, ts.calls)
	}
	none := &meshNode{joiner: &mesh.Joiner{Exec: noTailscale{}}}
	if v := none.tailscaleVersion(ctx); v != "" {
		t.Fatalf("no tailscale: %q", v)
	}
	if err := none.refresh(ctx); err != nil {
		t.Fatalf("a node outside the mesh without tailscale: %v", err)
	}
}

type versionExec struct {
	version string
	calls   int
}

func (v *versionExec) Run(context.Context, string, []string, []string) ([]byte, error) {
	v.calls++
	return []byte(`{"Version":"` + v.version + `","BackendState":"NeedsLogin","Self":{}}`), nil
}

// The custom Headscale name also reaches the runtime a later mesh join puts in place.
func TestMeshRuntimeKeepsTheHeadscaleName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("Api-Version", "1.47")
		case strings.HasSuffix(r.URL.Path, "/version"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ApiVersion": "1.47", "Version": "29.0.0"})
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode([]container.Summary{{ID: "c1", Names: []string{"/hs"}, Image: "headscale/headscale:0.29.7"}})
		case strings.HasSuffix(r.URL.Path, "/containers/c1/stats"):
			_, _ = w.Write([]byte(`{"memory_stats":{"usage":31457280}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ctx := context.Background()
	m, err := newMeshRuntime(ctx, docker.Options{
		Engine:    engine.Config{Kind: engine.Docker, Socket: "tcp://" + srv.Listener.Addr().String()},
		BackendIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	want := func(step string, has bool) {
		t.Helper()
		sys, err := m.SystemMemory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if sys.HasHeadscale != has || (has && sys.Headscale != 30<<20) {
			t.Fatalf("%s: %+v", step, sys)
		}
	}
	want("name not known", false)
	m.SetHeadscaleContainer("hs")
	want("named", true)
	if err := m.SetBackendIP(ctx, "100.64.0.7"); err != nil {
		t.Fatal(err)
	}
	want("after a mesh join", true)
}
