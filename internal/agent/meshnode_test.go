package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
