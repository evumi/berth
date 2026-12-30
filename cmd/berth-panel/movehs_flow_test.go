package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/panelmove"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// The move as the owner asked for it, with the mesh set up as the deployment guide has it:
// choosing the node and switching are the only acts, and Headscale goes with the panel. Its
// image is on the target before the switch; its data is what it left when the switch stopped
// it; it runs on the target before the panel does, and never in both places. The old machine
// keeps its Headscale, stopped and untouched.
func TestPanelMoveTakesHeadscaleAlong(t *testing.T) {
	ctx := context.Background()
	standbyPort.Store("")
	base := t.TempDir()
	oldDir := filepath.Join(base, "old", "panel")
	must(t, mkdir(oldDir))
	old := startTestPanel(t, oldDir)
	oldDB, err := sqlite.Open(filepath.Join(oldDir, "berth.db"))
	must(t, err)
	exe, _ := os.Executable()
	rt := &panelmove.Runtime{Version: version, Arch: runtime.GOARCH, Exe: exe, User: "berth", DataDir: oldDir,
		// The guide: the panel calls Headscale by its public name on its own port (the hosts
		// file resolves it to loopback), the nodes log in at the name, Traefik passes it through.
		Args: []string{"--data-dir", oldDir, "--http", "127.0.0.1:7000", "--grpc", "0.0.0.0:7001", "--advertise-grpc", "198.51.100.1:7001",
			"--headscale-url", "https://mesh.example.com:8085", "--headscale-login-server", "https://mesh.example.com",
			"--headscale-public-host", "mesh.example.com", "--headscale-tls-backend", "127.0.0.1:8085"},
		Environ: []string{"PATH=/usr/bin", "BERTH_HEADSCALE_API_KEY=hs-api-key"}}
	oldHTTP, stopOldHTTP := serveHTTP(t, "127.0.0.1:0", &healthz{move: panelmove.Handler(oldDir, rt), next: http.NotFoundHandler()})

	source, oldDocker, roots := oldHeadscale(t, base, oldDir)
	newDocker := newFakeDocker()
	host := &fakeHost{t: t, root: filepath.Join(base, "target")}
	// When Headscale starts on the target, the panel there has not been started yet.
	var callsAtStart []string
	newDocker.onStart = func(string) {
		host.mu.Lock()
		callsAtStart = slices.Clone(host.calls)
		host.mu.Unlock()
	}
	agent := &targetAgent{t: t, host: host, status: filepath.Join(base, "status.json"), done: make(chan error, 1), source: source, headscale: newDocker}
	target, other := &liveNode{testNode: old.enroll()}, &liveNode{testNode: old.enroll()}
	control := core.Node{ID: "nod_control", Name: "tokyo-1", Ingress: true, BackendIP: "127.0.0.1"}
	mover := &headscaleMover{container: "berth-headscale", dataDir: oldDir, passthrough: true, agents: agent,
		nodes:     func(context.Context) ([]core.Node, error) { return []core.Node{control}, nil },
		isControl: func(n core.Node) bool { return n.ID == control.ID }, connected: func(string) bool { return true },
		sha: func() (string, error) { return fileSHA256(exe) }}
	backends := &fakeBackends{}
	mgr := panelmove.New(panelmove.Config{
		DataDir: oldDir, Version: version, Epoch: old.epoch, Settings: oldDB.System(), Nodes: oldDB.System().ListNodes,
		Connected: old.srv.Registry().Connected, IsControlNode: func(n core.Node) bool { return n.BackendIP == "127.0.0.1" },
		Endpoints: old.srv, Backends: backends, GRPCPort: 7001, HTTPPort: 7000, Arch: runtime.GOARCH,
		Agents: agent, MoveInSupported: func(string) bool { return true }, Headscale: mover,
		SourceURLs:   func() []string { return []string{"http://" + oldHTTP} },
		BinarySHA256: func() (string, error) { return fileSHA256(exe) },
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
	old.live(target)
	old.live(other)
	waitUntil(t, "nodes connected", func() bool {
		return old.srv.Registry().Connected(target.id) && old.srv.Registry().Connected(other.id)
	})

	// The mesh's names are passed to Headscale by the control node's ingress: a node without
	// one cannot take Headscale, and the move is not prepared at all.
	if _, _, err := mgr.Start(ctx, target.id, "usr_admin"); !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), "not an ingress node") {
		t.Fatalf("start to a node without an ingress: %v", err)
	}
	if st, _ := mgr.Status(ctx); st.Move != nil || len(oldDocker.calls()) != 0 {
		t.Fatalf("a refused start left a move or touched Docker: %+v %v", st.Move, oldDocker.calls())
	}
	n, err := oldDB.System().Node(ctx, target.id)
	must(t, err)
	n.Ingress = true
	must(t, oldDB.System().UpsertNode(ctx, n))
	// Nor can an ingress node without a public IP the panel knows: the other ingress nodes
	// pass the names on to that address, so "nothing breaks at the switch" would not hold.
	if _, _, err := mgr.Start(ctx, target.id, "usr_admin"); !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), "public IP") {
		t.Fatalf("start to an ingress node without a public IP: %v", err)
	}
	if st, _ := mgr.Status(ctx); st.Move != nil || len(oldDocker.calls()) != 0 {
		t.Fatalf("a refused start left a move or touched Docker: %+v %v", st.Move, oldDocker.calls())
	}
	n.PublicIP = "203.0.113.20"
	must(t, oldDB.System().UpsertNode(ctx, n))

	// One act: choose the node.
	s, _, err := mgr.Start(ctx, target.id, "usr_admin")
	must(t, err)
	if s.Headscale != "berth-headscale" {
		t.Fatalf("the move does not take Headscale along: %+v", s)
	}
	waitUntil(t, "the target's standby", func() bool {
		st, err := mgr.Status(ctx)
		return err == nil && st.TargetStep == stepWaiting && st.Standby == "standby" && len(st.Blockers) == 0
	})
	// Before the switch: the image is on the target (loaded from the old panel, never
	// pulled), nothing else of Headscale is, and the old one runs untouched.
	if st, _ := mgr.Status(ctx); st.Headscale == nil || st.Headscale.State != "ready" {
		t.Fatalf("the target's word on Headscale: %+v", st.Headscale)
	}
	if !slices.Equal(newDocker.calls(), []string{"load sha256:headscale"}) || !slices.Equal(oldDocker.calls(), []string{"save sha256:headscale"}) {
		t.Fatalf("Docker before the switch: target %v, old %v", newDocker.calls(), oldDocker.calls())
	}
	for _, root := range roots {
		if _, err := os.Stat(filepath.Join(host.root, root)); !os.IsNotExist(err) {
			t.Fatalf("%s is on the target before the switch", root)
		}
	}
	if !oldDocker.containers["berth-headscale"].running {
		t.Fatal("the old Headscale stopped before the switch")
	}
	// The panel on the target calls Headscale where the old one did: it comes along. Nothing
	// was probed: there is no Headscale to reach from the target yet.
	env, _ := os.ReadFile(filepath.Join(host.root, movePanelEnv))
	for _, want := range []string{"--headscale-url https://mesh.example.com:8085", "--headscale-login-server https://mesh.example.com", "--headscale-tls-backend 127.0.0.1:8085", `BERTH_HEADSCALE_API_KEY="hs-api-key"`} {
		if !strings.Contains(string(env), want) {
			t.Fatalf("standby environment lacks %q:\n%s", want, env)
		}
	}
	agent.mu.Lock()
	if len(agent.probed) != 0 {
		t.Fatalf("the target probed %v before Headscale moved", agent.probed)
	}
	agent.mu.Unlock()

	// A node joins the mesh between the preparation and the switch.
	must(t, os.WriteFile(filepath.Join(roots[1], "db.sqlite"), []byte("nodes: a, b, late"), 0o600))
	// The second and last act: the switch.
	if _, err := mgr.Switch(ctx, false); err != nil {
		t.Fatal(err)
	}
	if c := oldDocker.containers["berth-headscale"]; c.running || c.spec.Restart != "no" {
		t.Fatalf("the old Headscale after the switch: running %v, restart %q", c.running, c.spec.Restart)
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

	// On the target: the same container, from the loaded image, on the data the old one left
	// at the switch, at the same paths; created by this move and running.
	c := newDocker.containers["berth-headscale"]
	want := oldDocker.containers["berth-headscale"].spec
	want.Restart = "unless-stopped"
	if c == nil || !c.running || c.moveID != s.ID || c.spec.ImageID != "sha256:headscale" || c.spec.Restart != "unless-stopped" ||
		!slices.Equal(c.spec.Mounts, want.Mounts) || !slices.Equal(c.spec.Ports, want.Ports) || !slices.Equal(c.spec.Cmd, want.Cmd) || !c.spec.ReadOnly {
		t.Fatalf("the target's container: %+v", c)
	}
	if got, _ := os.ReadFile(filepath.Join(host.root, roots[1], "db.sqlite")); string(got) != "nodes: a, b, late" {
		t.Fatalf("Headscale's database on the target: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(host.root, roots[1], "noise_private.key")); string(got) != "noise-private-key" {
		t.Fatalf("the noise key on the target: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(host.root, roots[0], "tls.key")); string(got) != "tls-private-key" {
		t.Fatalf("the TLS key on the target: %q", got)
	}
	// The panel calls Headscale by its name, which this machine now resolves to itself too;
	// the move-in waited until it answered there.
	hosts, _ := os.ReadFile(filepath.Join(host.root, "etc", "hosts"))
	if !strings.Contains(string(hosts), "127.0.0.1 mesh.example.com") || strings.Contains(string(hosts), "other.example.com") {
		t.Fatalf("the target's hosts file:\n%s", hosts)
	}
	agent.mu.Lock()
	probed := slices.Clone(agent.probed)
	agent.mu.Unlock()
	if !slices.Equal(probed, []string{"https://mesh.example.com:8085"}) {
		t.Fatalf("the target probed %v", probed)
	}
	// Headscale started before the panel did: the standby was still the only thing running.
	if !slices.Equal(callsAtStart, []string{"daemon-reload", "enable berth-panel.service", "restart berth-panel.service"}) {
		t.Fatalf("systemctl calls when Headscale started: %v", callsAtStart)
	}
	host.mu.Lock()
	calls := slices.Clone(host.calls)
	host.mu.Unlock()
	if calls[len(calls)-1] != "start berth-panel.service" {
		t.Fatalf("systemctl calls %v", calls)
	}
	if !slices.Equal(newDocker.calls(), []string{"load sha256:headscale", "create berth-headscale", "start berth-headscale"}) {
		t.Fatalf("Docker on the target: %v", newDocker.calls())
	}
	// The loaded image has a name of the move's, which node cleanup keeps.
	if newDocker.tags[panelmove.HeadscaleImageRepo+":"+s.ID] != "sha256:headscale" {
		t.Fatalf("the loaded image's names: %v", newDocker.tags)
	}
	// Exactly one Headscale serves.
	if oldDocker.running("berth-headscale") == newDocker.running("berth-headscale") {
		t.Fatalf("Headscale runs on the old machine: %v, on the target: %v", oldDocker.running("berth-headscale"), newDocker.running("berth-headscale"))
	}
	// The retired old panel was told and keeps neither the sealed copy of Headscale's data
	// nor the key it was sealed with.
	for _, gone := range []string{panelmove.HeadscaleFile(oldDir, "final"), panelmove.HeadscaleFile(oldDir, "image"), filepath.Join(oldDir, "panel-move.key")} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s is still on the old machine after the move", gone)
		}
	}
	if b, _ := os.ReadFile(agent.status); !bytes.Contains(b, []byte(`"step":"active"`)) || !bytes.Contains(b, []byte(`"headscale":{"state":"running"}`)) {
		t.Fatalf("status %s", b)
	}
	// The old machine: its Headscale was only stopped. Container, data and keys are there,
	// and the record of how it ran, for a move that is given up.
	if !slices.Equal(oldDocker.calls(), []string{"save sha256:headscale", "stop berth-headscale"}) {
		t.Fatalf("Docker on the old machine: %v", oldDocker.calls())
	}
	if got, _ := os.ReadFile(filepath.Join(roots[1], "noise_private.key")); string(got) != "noise-private-key" {
		t.Fatal("the old machine's Headscale data was touched")
	}
	if _, err := os.Stat(panelmove.HeadscaleFile(oldDir, "stopped")); err != nil {
		t.Fatalf("no record of the stopped Headscale: %v", err)
	}
	for _, gone := range []string{headscaleMarker(agent.status), agent.status + ".config"} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s is still there after the panel moved", gone)
		}
	}
	// The new panel knows the move took Headscale along.
	finalDir := filepath.Join(host.root, oldDir)
	next := startTestPanel(t, finalDir)
	newDB, err := sqlite.Open(filepath.Join(finalDir, "berth.db"))
	must(t, err)
	defer newDB.Close()
	dest := panelmove.New(panelmove.Config{DataDir: finalDir, Version: version, Epoch: next.epoch, Settings: newDB.System(), Nodes: newDB.System().ListNodes,
		Connected: func(string) bool { return false }, Endpoints: next.srv, Backends: backends,
		AfterMove: func(_ context.Context, s *panelmove.State) []string { return []string{"carried: " + s.Headscale} }})
	if moved, err := dest.Promote(ctx); err != nil || !moved {
		t.Fatalf("promote: %v %v", moved, err)
	}
	if st, err := dest.Status(ctx); err != nil || st.Role != "destination" || !slices.Contains(st.Warnings, "carried: berth-headscale") {
		t.Fatalf("the new panel's view: %+v %v", st, err)
	}
}

// moveSource serves a prepared move's files for a target under test: the sealed
// configuration is not needed, only Headscale's image and data.
func headscaleMoveSource(t *testing.T, phase string) (dir, base, token string, info *panelmove.HeadscaleInfo, roots []string) {
	t.Helper()
	root := t.TempDir()
	dir = filepath.Join(root, "panel")
	must(t, os.MkdirAll(dir, 0o700))
	src, _, roots := oldHeadscale(t, root, dir)
	token = strings.Repeat("k", 43)
	must(t, os.WriteFile(filepath.Join(dir, "panel-move.key"), panelmove.TokenKey(token), 0o600))
	info, err := src.image(context.Background())
	must(t, err)
	if phase == panelmove.PhaseSwitching {
		must(t, src.stop(context.Background()))
	}
	must(t, panelmove.WriteSidecarForTest(dir, "pmv_1", token, phase))
	addr, _ := serveHTTP(t, "127.0.0.1:0", &healthz{retired: true, move: panelmove.Handler(dir, nil)})
	return dir, "http://" + addr, token, info, roots
}

// What is already on the target is never written over: a container of that name, or
// directories at Headscale's paths (the machine ran a Headscale before, or the panel moves
// back to it). The move-in fails while the move can still be cancelled.
func TestMoveInRefusesANodeThatAlreadyHasAHeadscale(t *testing.T) {
	ctx := context.Background()
	_, base, token, info, roots := headscaleMoveSource(t, panelmove.PhasePrepared)
	b := &panelmove.Bundle{MoveID: "pmv_1", Headscale: info, Args: []string{"--headscale-url", "http://127.0.0.1:8085"}}
	bearer := panelmove.TokenBearer(token)
	newTarget := func() (*autoMoveIn, *fakeDocker) {
		docker := newFakeDocker()
		dir := t.TempDir()
		return &autoMoveIn{from: []string{base}, token: token, statusFile: filepath.Join(dir, "status.json"), root: filepath.Join(dir, "root"), out: io.Discard,
			headscale: docker, headscaleUp: 200 * time.Millisecond, registryFinal: 2 * time.Second, portFree: func(string, string) error { return nil }}, docker
	}
	status := func(a *autoMoveIn) string { b, _ := os.ReadFile(a.statusFile); return string(b) }

	// An earlier Headscale's container (the old panel's machine, when the panel moves back).
	a, docker := newTarget()
	docker.containers["berth-headscale"] = &fakeContainer{spec: info.Spec}
	if err := a.prepareHeadscale(ctx, b, bearer); err == nil || !strings.Contains(err.Error(), "already exists on this node") {
		t.Fatalf("prepare on a node with the container: %v", err)
	}
	if !strings.Contains(status(a), `"state":"failed"`) || len(docker.calls()) != 0 {
		t.Fatalf("status %s, Docker %v", status(a), docker.calls())
	}
	// Its directories.
	a, docker = newTarget()
	keep := filepath.Join(a.root, roots[1], "db.sqlite")
	must(t, os.MkdirAll(filepath.Dir(keep), 0o700))
	must(t, os.WriteFile(keep, []byte("an earlier mesh"), 0o600))
	if err := a.prepareHeadscale(ctx, b, bearer); err == nil || !strings.Contains(err.Error(), "move it away") {
		t.Fatalf("prepare on a node with Headscale's directory: %v", err)
	}
	if got, _ := os.ReadFile(keep); string(got) != "an earlier mesh" || len(docker.calls()) != 0 {
		t.Fatalf("the earlier data: %q, Docker %v", got, docker.calls())
	}
	// Docker loads the image under another ID than the container was created from: said
	// before the switch, not found out after it.
	a, docker = newTarget()
	docker.loadAs = "sha256:something-else"
	if err := a.prepareHeadscale(ctx, b, bearer); err == nil || !strings.Contains(err.Error(), "but not as sha256:headscale") {
		t.Fatalf("prepare when the image loads under another ID: %v", err)
	}
	// A port Headscale publishes is taken on this node (another service, an earlier STUN).
	a, docker = newTarget()
	a.portFree = func(network, addr string) error {
		if network == "udp" && addr == ":3478" {
			return errors.New("address already in use")
		}
		return nil
	}
	if err := a.prepareHeadscale(ctx, b, bearer); err == nil || !strings.Contains(err.Error(), "udp port :3478") || len(docker.calls()) != 0 {
		t.Fatalf("prepare on a node where the STUN port is taken: %v %v", err, docker.calls())
	}
	// The real check: a port that is bound is not free, one that is not bound is.
	l, lerr := net.Listen("tcp", "127.0.0.1:0")
	must(t, lerr)
	if err := hostPortFree("tcp", l.Addr().String()); err == nil {
		t.Fatal("a bound port passed for free")
	}
	taken := l.Addr().String()
	must(t, l.Close())
	if err := hostPortFree("tcp", taken); err != nil {
		t.Fatalf("a free port: %v", err)
	}
	if err := hostPortFree("tcp", "192.0.2.1:8085"); err == nil || !strings.Contains(err.Error(), "not an address of this node") {
		t.Fatalf("another host's address: %v", err)
	}
	// An image that is not the one the old panel saved is not loaded.
	a, docker = newTarget()
	wrong := *info
	wrong.ImageSHA256 = strings.Repeat("0", 64)
	if err := a.prepareHeadscale(ctx, &panelmove.Bundle{MoveID: "pmv_1", Headscale: &wrong}, bearer); err == nil || !strings.Contains(err.Error(), "digest mismatch") || len(docker.calls()) != 0 {
		t.Fatalf("prepare with a tampered image: %v %v", err, docker.calls())
	}
	// Headscale's data is not handed out before the switch.
	a, docker = newTarget()
	must(t, a.prepareHeadscale(ctx, b, bearer))
	if !strings.Contains(status(a), `"headscale":{"state":"ready"}`) {
		t.Fatalf("status %s", status(a))
	}
	if err := a.installHeadscale(ctx, b, bearer, panelmove.TokenKey(token)); err == nil {
		t.Fatal("Headscale was installed before the old one stopped")
	}
	if _, ok := docker.containers["berth-headscale"]; ok {
		t.Fatal("a container was created before the switch")
	}
	// A move without Headscale does nothing here.
	a, docker = newTarget()
	must(t, a.prepareHeadscale(ctx, &panelmove.Bundle{MoveID: "pmv_1"}, bearer))
	must(t, a.installHeadscale(ctx, &panelmove.Bundle{MoveID: "pmv_1"}, bearer, nil))
	if len(docker.calls()) != 0 || status(a) != "" {
		t.Fatalf("a move without Headscale: %v %q", docker.calls(), status(a))
	}
}

// After the switch: a Headscale that does not come up fails the move-in before the panel is
// started (the move can still be given up on the old machine), and running the move-in again
// (the node restarted, the cause was fixed) continues without writing over a running one.
func TestMoveInHeadscaleAfterTheSwitchCanBeRunAgain(t *testing.T) {
	ctx := context.Background()
	_, base, token, info, roots := headscaleMoveSource(t, panelmove.PhaseSwitching)
	b := &panelmove.Bundle{MoveID: "pmv_1", Headscale: info, Args: []string{"--headscale-url", "http://127.0.0.1:8085"}}
	bearer, key := panelmove.TokenBearer(token), panelmove.TokenKey(token)
	docker := newFakeDocker()
	dir := t.TempDir()
	answers := false
	var probed []string
	on := func(d *fakeDocker) *autoMoveIn {
		return &autoMoveIn{from: []string{base}, token: token, statusFile: filepath.Join(dir, "status.json"), root: filepath.Join(dir, "root"), out: io.Discard,
			headscale: d, headscaleUp: 300 * time.Millisecond, registryFinal: 2 * time.Second, portFree: func(string, string) error { return nil },
			probeMesh: func(_ context.Context, url string) panelmove.MeshProbe {
				probed = append(probed, url)
				if answers {
					return panelmove.MeshProbe{URL: url}
				}
				return panelmove.MeshProbe{URL: url, Error: "connection refused"}
			}}
	}
	a := on(docker)
	old := probePause
	probePause = 20 * time.Millisecond
	defer func() { probePause = old }()
	must(t, a.prepareHeadscale(ctx, b, bearer))

	// With another move's key the data does not open, and nothing is written.
	if err := a.installHeadscale(ctx, b, bearer, panelmove.TokenKey("another-token")); err == nil || !strings.Contains(err.Error(), "does not decrypt") {
		t.Fatalf("install with another key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.root, roots[1])); !os.IsNotExist(err) {
		t.Fatal("data was written from an archive that did not open")
	}

	// The container exits at once (it cannot read its configuration, say).
	docker.neverRuns = true
	err := a.installHeadscale(ctx, b, bearer, key)
	if err == nil || !strings.Contains(err.Error(), "did not come up") || !strings.Contains(err.Error(), "docker logs berth-headscale") {
		t.Fatalf("install of a Headscale that exits: %v", err)
	}
	if st, _ := os.ReadFile(a.statusFile); !bytes.Contains(st, []byte(`"state":"failed"`)) {
		t.Fatalf("status %s", st)
	}
	// It runs but does not answer where the panel calls it.
	docker.neverRuns = false
	if err := a.installHeadscale(ctx, b, bearer, key); err == nil || !strings.Contains(err.Error(), "no answer at http://127.0.0.1:8085") {
		t.Fatalf("install of a Headscale that does not answer: %v", err)
	}
	// Again, and now it answers. The container of the first attempt is used, not made again,
	// and the data it runs on is not written a second time.
	stamp := filepath.Join(a.root, roots[1], "written-by-headscale")
	must(t, os.WriteFile(stamp, []byte("since it started"), 0o600))
	answers = true
	docker.log = nil
	must(t, a.installHeadscale(ctx, b, bearer, key))
	if slices.Contains(docker.calls(), "create berth-headscale") {
		t.Fatalf("the container was created again: %v", docker.calls())
	}
	if got, _ := os.ReadFile(stamp); string(got) != "since it started" {
		t.Fatal("a rerun wrote over the data of a Headscale that already ran here")
	}
	if st, _ := os.ReadFile(a.statusFile); !bytes.Contains(st, []byte(`"headscale":{"state":"running"}`)) || len(probed) == 0 {
		t.Fatalf("status %s, probed %v", st, probed)
	}

	// The move-in died after it wrote the directories and before it created the container:
	// the next run knows they are its own and writes them again from the old machine's copy.
	docker2 := newFakeDocker()
	a2 := on(docker2)
	docker2.images["sha256:headscale"] = fakeImage("sha256:headscale")
	half := filepath.Join(a.root, roots[1], "db.sqlite")
	must(t, os.WriteFile(half, []byte("half written"), 0o600))
	must(t, a2.installHeadscale(ctx, b, bearer, key))
	if got, _ := os.ReadFile(half); string(got) != "nodes: a, b" {
		t.Fatalf("the database after the rerun: %q", got)
	}
	if _, err := os.Stat(stamp); !os.IsNotExist(err) {
		t.Fatal("the rerun kept files of the interrupted attempt")
	}
	// A container of that name that this move did not create is never taken over.
	docker3 := newFakeDocker()
	docker3.containers["berth-headscale"] = &fakeContainer{spec: info.Spec, running: true}
	a3 := on(docker3)
	if err := a3.installHeadscale(ctx, b, bearer, key); err == nil || !strings.Contains(err.Error(), "not this move's") {
		t.Fatalf("install over a foreign container: %v", err)
	}
}
