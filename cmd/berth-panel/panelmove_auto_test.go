package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/agentsrv"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/panelmove"
	"github.com/evumi/berth/internal/panel/panelmove/registrytest"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// fakeHost is the target machine: it records what move-in asks of systemd and runs a standby
// (a panel that answers "standby") while the service is started with BERTH_STANDBY.
type fakeHost struct {
	t    *testing.T
	root string
	mu   sync.Mutex
	// calls are the systemctl invocations, users and chowns the names asked for.
	calls, users, chowns []string
	stopStandby          func()
}

func (h *fakeHost) EnsureUser(name, home string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.users = append(h.users, name+" "+home)
	return nil
}

func (h *fakeHost) Chown(path, name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.chowns = append(h.chowns, strings.TrimPrefix(path, h.root)+" "+name)
	return nil
}

func (h *fakeHost) Systemctl(args ...string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, strings.Join(args, " "))
	env, _ := os.ReadFile(filepath.Join(h.root, movePanelEnv))
	switch args[0] {
	case "restart", "start":
		if strings.Contains(string(env), "BERTH_STANDBY=1") {
			addr, stop := serveHTTP(h.t, "127.0.0.1:0", &healthz{standby: true})
			_, port, _ := net.SplitHostPort(addr)
			standbyPort.Store(port)
			h.stopStandby = stop
		}
	case "stop":
		if h.stopStandby != nil {
			h.stopStandby()
			h.stopStandby = nil
			standbyPort.Store("")
		}
	}
	return nil
}

// targetAgent stands for the target node's agent: PanelMoveIn starts "move-in --auto" (here in
// this process, against the fake host), PanelMoveStatus returns its progress file.
type targetAgent struct {
	t      *testing.T
	host   *fakeHost
	status string
	mu     sync.Mutex
	moves  []*agentpb.PanelMoveIn
	done   chan error
	// The image registry on the target: what runs it, and how the move-in reaches it.
	registry    *fakeRegistryHost
	registryDst panelmove.RegistryEndpoint
	// probed are the Headscale addresses the move-in checked from the target.
	probed []string
	// source is the old panel's machine as its agent's root sees it, headscale is Docker on
	// the target: a move that takes Headscale along (nil: this move does not).
	source    *headscaleSource
	headscale headscaleDocker
}

// fakeRegistryHost stands for Docker on the target: it records where the move-in asked for a
// registry, and with which credential.
type fakeRegistryHost struct {
	mu      sync.Mutex
	started []string
	removed int
}

func (h *fakeRegistryHost) Start(_ context.Context, addr string, info *panelmove.RegistryInfo, caDir, scratch string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, err := os.Stat(filepath.Join(caDir, "ca.key")); err != nil {
		return err // the certificate is issued from the restored panel CA
	}
	h.started = append(h.started, addr+" "+info.Username+":"+info.Password)
	return os.MkdirAll(scratch, 0o700)
}

func (h *fakeRegistryHost) Remove(_ context.Context, scratch string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removed++
	return os.RemoveAll(scratch)
}

func (a *targetAgent) Send(ctx context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if cmd.GetPanelMoveStatus() != nil {
		b, err := os.ReadFile(a.status)
		if err != nil {
			b = []byte("{}")
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PanelMoveJson{PanelMoveJson: b}}, nil
	}
	if hs := cmd.GetPanelMoveHeadscale(); hs != nil {
		// The old machine's agent: it runs the panel program's move-headscale as root.
		if a.source == nil || hs.GetDataDir() != a.source.dataDir || hs.GetContainer() != a.source.container {
			return &agentpb.CommandResult{Error: "unknown command"}, nil
		}
		var res any = struct{}{}
		var err error
		switch hs.GetOp() {
		case "describe":
			res, err = a.source.describe(ctx)
		case "image":
			res, err = a.source.image(ctx)
		case "stop":
			err = a.source.stop(ctx)
		case "start":
			err = a.source.start(ctx)
		}
		if err != nil {
			return &agentpb.CommandResult{Error: err.Error()}, nil
		}
		b, _ := json.Marshal(res)
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PanelMoveJson{PanelMoveJson: b}}, nil
	}
	in := cmd.GetPanelMoveIn()
	a.mu.Lock()
	a.moves = append(a.moves, in)
	a.mu.Unlock()
	if in.GetCancel() {
		return &agentpb.CommandResult{Ok: true}, nil
	}
	exe, _ := os.Executable()
	run := &autoMoveIn{from: in.GetFrom(), token: in.GetToken(), statusFile: a.status, wait: time.Minute, root: a.host.root, host: a.host, exe: exe, out: io.Discard,
		registry: a.registry, registryRetry: 50 * time.Millisecond, registryFinal: 20 * time.Second, headscale: a.headscale, headscaleUp: 5 * time.Second, portFree: func(string, string) error { return nil },
		registryDst: func(string, *panelmove.RegistryInfo, string) (panelmove.RegistryEndpoint, error) {
			return a.registryDst, nil
		},
		probeMesh: func(_ context.Context, base string) panelmove.MeshProbe {
			a.mu.Lock()
			defer a.mu.Unlock()
			a.probed = append(a.probed, base)
			return panelmove.MeshProbe{URL: base}
		}}
	go func() { a.done <- run.Run(context.Background()) }()
	return &agentpb.CommandResult{Ok: true}, nil
}

// The move as the owner asked for it: choose the node, the panel and the node's agent do the
// rest. Nothing is typed on the target. The admin's only other act is the switch.
func TestPanelMoveAutomated(t *testing.T) {
	ctx := context.Background()
	standbyPort.Store("")
	base := t.TempDir()
	oldDir := filepath.Join(base, "old", "panel")
	must(t, mkdir(oldDir))
	keyFile := filepath.Join(base, "etc", "github.pem")
	must(t, mkdir(filepath.Dir(keyFile)))
	must(t, os.WriteFile(keyFile, []byte("github-app-key"), 0o600))

	old := startTestPanel(t, oldDir)
	oldDB, err := sqlite.Open(filepath.Join(oldDir, "berth.db"))
	must(t, err)
	exe, _ := os.Executable()
	rt := &panelmove.Runtime{Version: version, Arch: runtime.GOARCH, Exe: exe, User: "berth", DataDir: oldDir,
		Args: []string{"--data-dir", oldDir, "--http", "127.0.0.1:7000", "--grpc", "0.0.0.0:7001", "--advertise-grpc", "198.51.100.1:7001", "--github-app-key", keyFile,
			// Headscale runs next to the old panel, which calls it on loopback; the nodes log in
			// at its public name.
			"--headscale-url", "http://127.0.0.1:8085", "--headscale-login-server", "https://mesh.example.com"},
		Environ: []string{"PATH=/usr/bin", "BERTH_DR_S3_SECRET_ACCESS_KEY=s3-secret", "BERTH_HEADSCALE_API_KEY=hs-api-key"}}
	oldHTTP, stopOldHTTP := serveHTTP(t, "127.0.0.1:0", &healthz{move: panelmove.Handler(oldDir, rt), next: http.NotFoundHandler()})

	// The old panel's image registry: on its machine, outside the data directory, with a
	// certificate from the panel CA and one credential. Two services were built before the move.
	oldCA, err := agentsrv.LoadOrCreateCA(filepath.Join(oldDir, "ca"))
	must(t, err)
	regCert, err := oldCA.IssueServerCert("berth-registry", []string{"127.0.0.1"}, time.Hour)
	must(t, err)
	oldReg := registrytest.New()
	oldReg.User, oldReg.Password = "berth", "registry-password"
	oldRegSrv := httptest.NewUnstartedServer(oldReg)
	oldRegSrv.TLS = &tls.Config{Certificates: []tls.Certificate{regCert}}
	oldRegSrv.StartTLS()
	defer oldRegSrv.Close()
	oldRegAddr := strings.TrimPrefix(oldRegSrv.URL, "https://")
	_, regPort, _ := net.SplitHostPort(oldRegAddr)
	layer := bytes.Repeat([]byte("layer"), 50_000)
	oldReg.AddImage("org_a/svc_web", "dep_before", []byte(`{"n":1}`), layer)
	newReg := registrytest.New()
	newRegSrv := httptest.NewServer(newReg)
	defer newRegSrv.Close()
	// A deployment of the old panel names its image by the old registry's address.
	raw, err := sql.Open("sqlite", filepath.Join(oldDir, "berth.db"))
	must(t, err)
	_, err = raw.Exec(`INSERT INTO deployments (id, org_id, project_id, service_id, environment_id, status, image, created_at) VALUES ('dep_before', 'org_a', 'prj', 'svc_web', 'env', 'live', ?, 1)`,
		oldRegAddr+"/org_a/svc_web:dep_before")
	must(t, err)
	must(t, raw.Close())

	host := &fakeHost{t: t, root: filepath.Join(base, "target")}
	agent := &targetAgent{t: t, host: host, status: filepath.Join(base, "status.json"), done: make(chan error, 1),
		registry: &fakeRegistryHost{}, registryDst: panelmove.RegistryEndpoint{Base: newRegSrv.URL, Client: newRegSrv.Client()}}
	backends := &fakeBackends{}
	mgr := panelmove.New(panelmove.Config{
		DataDir: oldDir, Version: version, Epoch: old.epoch, Settings: oldDB.System(), Nodes: oldDB.System().ListNodes,
		Connected: old.srv.Registry().Connected, IsControlNode: func(n core.Node) bool { return n.BackendIP == "127.0.0.1" },
		Endpoints: old.srv, Backends: backends, GRPCPort: 7001, HTTPPort: 7000, Arch: runtime.GOARCH,
		Agents: agent, MoveInSupported: func(string) bool { return true },
		SourceURLs:   func() []string { return []string{"http://" + oldHTTP} },
		BinarySHA256: func() (string, error) { return fileSHA256(exe) },
		Registry: func() *panelmove.RegistryInfo {
			return &panelmove.RegistryInfo{Addr: oldRegAddr, Username: oldReg.User, Password: oldReg.Password}
		},
		Probe: func(ctx context.Context, _ string) string {
			port, _ := standbyPort.Load().(string)
			if port == "" {
				return "unreachable"
			}
			body, err := http_get(ctx, "http://127.0.0.1:"+port+healthzPath)
			if err != nil {
				return "unreachable"
			}
			return strings.TrimSpace(body)
		},
	})
	target, other := &liveNode{testNode: old.enroll()}, &liveNode{testNode: old.enroll()}
	old.live(target)
	old.live(other)
	waitUntil(t, "nodes connected", func() bool {
		return old.srv.Registry().Connected(target.id) && old.srv.Registry().Connected(other.id)
	})

	// One act: choose the node.
	if _, _, err := mgr.Start(ctx, target.id, "usr_admin"); err != nil {
		t.Fatal(err)
	}
	agent.mu.Lock()
	sent := agent.moves[0]
	agent.mu.Unlock()
	if want, _ := fileSHA256(exe); sent.GetBinarySha256() != want || len(sent.GetToken()) < 32 || !slices.Equal(sent.GetFrom(), []string{"http://" + oldHTTP}) {
		t.Fatalf("command to the target's agent: %+v", sent)
	}
	// The target sets itself up and runs a standby; the panel sees it and is ready to switch.
	waitUntil(t, "the target's standby", func() bool {
		st, err := mgr.Status(ctx)
		return err == nil && st.TargetStep == stepWaiting && st.Standby == "standby" && len(st.Blockers) == 0
	})
	standbyDir := filepath.Join(host.root, oldDir+"-standby")
	must(t, disaster.Validate(ctx, standbyDir))
	// Ready to switch means the images are there too: the registry runs on the target's mesh
	// address with the old registry's credential, and holds what was built so far.
	if st, _ := mgr.Status(ctx); st.Registry == nil || st.Registry.State != "done" || st.Registry.Stage != "prep" || st.Registry.Tags != 1 {
		t.Fatalf("registry copy before the switch: %+v", st.Registry)
	}
	agent.registry.mu.Lock()
	started := slices.Clone(agent.registry.started)
	agent.registry.mu.Unlock()
	if len(started) == 0 || started[0] != "100.64.0.9:"+regPort+" berth:registry-password" {
		t.Fatalf("the target's registry was started as %v", started)
	}
	if newReg.Manifest("org_a/svc_web", "dep_before") != oldReg.Manifest("org_a/svc_web", "dep_before") || !newReg.HasBlob(registrytest.Digest(layer)) {
		t.Fatal("the image built before the move is not in the target's registry")
	}
	env, _ := os.ReadFile(filepath.Join(host.root, movePanelEnv))
	for _, want := range []string{"BERTH_STANDBY=1", "--data-dir " + oldDir + "-standby", "--http 100.64.0.9:7000", "--advertise-grpc 100.64.0.9:7001", `BERTH_DR_S3_SECRET_ACCESS_KEY="s3-secret"`, "--registry-addr 100.64.0.9:" + regPort,
		// Headscale did not move: the panel on the target calls it where the nodes log in,
		// with the same API key, and the target checked that it answers from there.
		"--headscale-url https://mesh.example.com", "--headscale-login-server https://mesh.example.com", `BERTH_HEADSCALE_API_KEY="hs-api-key"`} {
		if !strings.Contains(string(env), want) {
			t.Fatalf("standby environment lacks %q:\n%s", want, env)
		}
	}
	agent.mu.Lock()
	probed := slices.Clone(agent.probed)
	agent.mu.Unlock()
	if !slices.Equal(probed, []string{"https://mesh.example.com"}) || strings.Contains(string(env), "127.0.0.1:8085") {
		t.Fatalf("the target probed %v; environment:\n%s", probed, env)
	}
	if strings.Contains(string(env), "PATH=") || strings.Contains(string(env), sent.GetToken()) || strings.Contains(string(env), oldReg.Password) {
		t.Fatalf("environment file holds what it must not:\n%s", env)
	}
	if st, _ := os.Stat(filepath.Join(host.root, movePanelEnv)); st.Mode().Perm() != 0o600 {
		t.Fatalf("environment file mode %v", st.Mode())
	}
	if got, _ := os.ReadFile(filepath.Join(host.root, keyFile)); string(got) != "github-app-key" {
		t.Fatalf("key file on the target: %q", got)
	}
	unit, _ := os.ReadFile(filepath.Join(host.root, moveUnit))
	if !strings.Contains(string(unit), "User=berth") || !strings.Contains(string(unit), "ExecStart="+exe+" $BERTH_PANEL_ARGS") {
		t.Fatalf("unit:\n%s", unit)
	}

	must(t, oldDB.System().PutSystemSetting(ctx, "written_after_prep", []byte(`"kept"`)))
	// A build that finishes between the preparation and the switch.
	late := bytes.Repeat([]byte("late"), 10_000)
	oldReg.AddImage("org_a/svc_web", "dep_late", []byte(`{"n":2}`), layer, late)
	uploadsBefore := newReg.Count("PUT upload")
	// The second and last act: the switch.
	if _, err := mgr.Switch(ctx, false); err != nil {
		t.Fatal(err)
	}
	<-old.stopped
	must(t, oldDB.Close())
	stopOldHTTP()
	serveHTTP(t, oldHTTP, &healthz{retired: true, move: panelmove.Handler(oldDir, nil)})
	if _, err := panelmove.FinalizeRetired(ctx, oldDir, version); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-agent.done:
		must(t, err)
	case <-time.After(60 * time.Second):
		t.Fatal("the target never finished")
	}

	// The standby stopped before the panel started on the final data, in that order.
	host.mu.Lock()
	calls := slices.Clone(host.calls)
	host.mu.Unlock()
	want := []string{"daemon-reload", "enable berth-panel.service", "restart berth-panel.service",
		"stop berth-panel.service", "daemon-reload", "enable berth-panel.service", "start berth-panel.service"}
	if !slices.Equal(calls, want) {
		t.Fatalf("systemctl calls %v", calls)
	}
	env, _ = os.ReadFile(filepath.Join(host.root, movePanelEnv))
	if strings.Contains(string(env), "BERTH_STANDBY") || !strings.Contains(string(env), "--data-dir "+oldDir+" ") {
		t.Fatalf("final environment:\n%s", env)
	}
	if b, _ := os.ReadFile(agent.status); !bytes.Contains(b, []byte(`"step":"active"`)) {
		t.Fatalf("status %s", b)
	}
	// The late build came from the retired panel's registry, and only what was new of it: its
	// config and one layer. The target's registry was not started a second time (the panel
	// that runs here now keeps it).
	if newReg.Manifest("org_a/svc_web", "dep_late") != oldReg.Manifest("org_a/svc_web", "dep_late") || !newReg.HasBlob(registrytest.Digest(late)) {
		t.Fatal("the image built just before the switch is not in the target's registry")
	}
	if n := newReg.Count("PUT upload") - uploadsBefore; n != 2 {
		t.Fatalf("the copy after the switch uploaded %d blobs", n)
	}
	if b, _ := os.ReadFile(agent.status); !bytes.Contains(b, []byte(`"state":"done"`)) || !bytes.Contains(b, []byte(`"stage":"final"`)) {
		t.Fatalf("status %s", b)
	}
	agent.registry.mu.Lock()
	if agent.registry.removed != 0 || !slices.Equal(agent.registry.started, started[:1]) {
		t.Fatalf("registry host: started %v, removed %d", agent.registry.started, agent.registry.removed)
	}
	agent.registry.mu.Unlock()
	// Nothing of the preparation stays on the node: the standby's copy of the database, the
	// sealed configuration, the record of what a cancel would remove.
	for _, gone := range []string{standbyDir, agent.status + ".config", agent.status + ".files", agent.status + ".registry"} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s is still there after the panel moved", gone)
		}
	}
	// What the service now runs: the final data, a new epoch, with the late write.
	finalDir := filepath.Join(host.root, oldDir)
	next := startTestPanel(t, finalDir)
	newDB, err := sqlite.Open(filepath.Join(finalDir, "berth.db"))
	must(t, err)
	defer newDB.Close()
	if v, err := newDB.System().SystemSetting(ctx, "written_after_prep"); next.epoch != 2 || err != nil || string(v) != `"kept"` {
		t.Fatalf("epoch %d, late write %q %v", next.epoch, v, err)
	}
	// The deployment names the registry that now holds its image.
	raw, err = sql.Open("sqlite", filepath.Join(finalDir, "berth.db"))
	must(t, err)
	var image string
	must(t, raw.QueryRow(`SELECT image FROM deployments WHERE id = 'dep_before'`).Scan(&image))
	must(t, raw.Close())
	if image != "100.64.0.9:"+regPort+"/org_a/svc_web:dep_before" {
		t.Fatalf("the deployment's image is %q", image)
	}
	for _, n := range []*liveNode{target, other} {
		<-n.done
		next.live(n)
	}
	waitUntil(t, "nodes on the new panel", func() bool {
		target.mu.Lock()
		other.mu.Lock()
		defer target.mu.Unlock()
		defer other.mu.Unlock()
		return target.seen.GetEpoch() == 2 && other.seen.GetEpoch() == 2
	})
	// Running the target's part again changes nothing but restarting the service.
	again := &autoMoveIn{from: []string{"http://" + oldHTTP}, token: sent.GetToken(), statusFile: agent.status, wait: time.Second, root: host.root, host: host, exe: exe, out: io.Discard}
	if err := again.Run(ctx); err == nil {
		t.Fatal("the retired panel still handed out its configuration")
	}
}
