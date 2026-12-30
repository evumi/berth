package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/headscale"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// fakeDocker stands for Docker on one machine: its containers by name and its images by ID.
type fakeDocker struct {
	mu         sync.Mutex
	containers map[string]*fakeContainer
	images     map[string][]byte
	stopErr    error
	startErr   error
	// neverRuns: a started container does not stay up (a Headscale that cannot read its data).
	neverRuns bool
	// loadAs: Docker loads the image under another ID than the one it was saved from.
	loadAs  string
	log     []string
	onStart func(name string)
	tags    map[string]string // image names given by TagImage
}

type fakeContainer struct {
	spec        panelmove.HeadscaleSpec
	running     bool
	moveID      string
	unsupported []string
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{containers: map[string]*fakeContainer{}, images: map[string][]byte{}}
}

func (d *fakeDocker) Inspect(_ context.Context, name string) (*headscaleContainer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.containers[name]
	if c == nil {
		return nil, errNoHeadscale
	}
	return &headscaleContainer{Spec: c.spec, Running: c.running, MoveID: c.moveID, Unsupported: c.unsupported}, nil
}

func (d *fakeDocker) Stop(_ context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.log = append(d.log, "stop "+name)
	if d.stopErr != nil {
		return d.stopErr
	}
	c := d.containers[name]
	if c == nil {
		return errNoHeadscale
	}
	c.spec.Restart, c.running = "no", false
	return nil
}

func (d *fakeDocker) Start(_ context.Context, name, restart string, _ int) error {
	d.mu.Lock()
	d.log = append(d.log, "start "+name)
	if d.startErr != nil {
		d.mu.Unlock()
		return d.startErr
	}
	c := d.containers[name]
	if c == nil {
		d.mu.Unlock()
		return errNoHeadscale
	}
	if restart != "" {
		c.spec.Restart = restart
	}
	c.running = !d.neverRuns
	hook := d.onStart
	d.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	return nil
}

func (d *fakeDocker) SaveImage(_ context.Context, id string, w io.Writer) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.log = append(d.log, "save "+id)
	b, ok := d.images[id]
	if !ok {
		return errors.New("no such image")
	}
	_, err := w.Write(b)
	return err
}

func (d *fakeDocker) HasImage(_ context.Context, id string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.images[id]
	return ok, nil
}

func (d *fakeDocker) LoadImage(_ context.Context, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	id, ok := strings.CutPrefix(string(bytes.SplitN(b, []byte("\n"), 2)[0]), "image ")
	if !ok {
		return errors.New("not an image")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.log = append(d.log, "load "+id)
	if d.loadAs != "" {
		id = d.loadAs
	}
	d.images[id] = b
	return nil
}

func (d *fakeDocker) Create(_ context.Context, name string, spec panelmove.HeadscaleSpec, moveID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.log = append(d.log, "create "+name)
	if _, ok := d.containers[name]; ok {
		return errors.New("the name is in use")
	}
	if _, ok := d.images[spec.ImageID]; !ok {
		return errors.New("no such image") // a create never pulls
	}
	d.containers[name] = &fakeContainer{spec: spec, moveID: moveID}
	return nil
}

func (d *fakeDocker) TagImage(_ context.Context, id, ref string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.images[id]; !ok {
		return errors.New("no such image")
	}
	if d.tags == nil {
		d.tags = map[string]string{}
	}
	d.tags[ref] = id
	return nil
}

func (d *fakeDocker) Remove(_ context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.log = append(d.log, "remove "+name)
	delete(d.containers, name)
	return nil
}

func (d *fakeDocker) RemoveImageName(_ context.Context, ref string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.log = append(d.log, "untag "+ref)
	id, ok := d.tags[ref]
	if !ok {
		return nil
	}
	delete(d.tags, ref)
	// Like Docker: the image goes with its last name unless a container uses it.
	for _, other := range d.tags {
		if other == id {
			return nil
		}
	}
	for _, c := range d.containers {
		if c.spec.ImageID == id {
			return nil
		}
	}
	delete(d.images, id)
	return nil
}

func (d *fakeDocker) running(name string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.containers[name]
	return c != nil && c.running
}

func (d *fakeDocker) calls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.log)
}

func fakeImage(id string) []byte { return []byte("image " + id + "\n" + strings.Repeat("layer", 2000)) }

// oldHeadscale is the old panel's machine as the deployment guide sets it up: the container,
// its configuration and data directories, and the hosts entry the panel calls it by.
func oldHeadscale(t *testing.T, base, panelDir string) (*headscaleSource, *fakeDocker, []string) {
	t.Helper()
	conf, data := filepath.Join(base, "old-etc", "headscale"), filepath.Join(base, "old-var", "headscale")
	for path, body := range map[string]string{
		filepath.Join(conf, "config.yaml"):       "server_url: https://mesh.example.com\n",
		filepath.Join(conf, "tls.key"):           "tls-private-key",
		filepath.Join(data, "db.sqlite"):         "nodes: a, b",
		filepath.Join(data, "noise_private.key"): "noise-private-key",
	} {
		must(t, os.MkdirAll(filepath.Dir(path), 0o700))
		must(t, os.WriteFile(path, []byte(body), 0o600))
	}
	hosts := filepath.Join(base, "old-hosts")
	must(t, os.WriteFile(hosts, []byte("127.0.0.1 localhost\n127.0.0.1 mesh.example.com # the panel calls Headscale by its name\n203.0.113.9 other.example.com\n"), 0o644))
	docker := newFakeDocker()
	docker.images["sha256:headscale"] = fakeImage("sha256:headscale")
	docker.containers["berth-headscale"] = &fakeContainer{running: true, spec: panelmove.HeadscaleSpec{
		Image: "headscale/headscale:0.29.6", ImageID: "sha256:headscale", Cmd: []string{"serve"}, ReadOnly: true, Network: "bridge", Restart: "unless-stopped",
		Tmpfs:  map[string]string{"/var/run/headscale": ""},
		Mounts: []panelmove.HeadscaleMount{{Source: conf, Target: "/etc/headscale", ReadOnly: true}, {Source: data, Target: "/var/lib/headscale"}},
		Ports:  []panelmove.HeadscalePort{{HostIP: "127.0.0.1", HostPort: "8085", Container: "8085/tcp"}, {HostPort: "3478", Container: "3478/udp"}}}}
	return &headscaleSource{docker: docker, dataDir: panelDir, container: "berth-headscale", hostsFile: hosts}, docker, []string{conf, data}
}

// The old machine's part, as root: describe changes nothing, the image is saved where the
// panel serves it, the stop seals the data only after the container stopped, and start
// undoes the stop.
func TestMoveHeadscaleOnTheOldMachine(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	panelDir := filepath.Join(base, "panel")
	must(t, os.MkdirAll(panelDir, 0o700))
	src, docker, roots := oldHeadscale(t, base, panelDir)

	d, err := src.describe(ctx)
	if err != nil || !d.Movable() || !d.Running || d.DataBytes == 0 || !slices.Equal(d.LoopbackHosts, []string{"mesh.example.com"}) {
		t.Fatalf("describe: %+v %v", d, err)
	}
	if len(docker.calls()) != 0 {
		t.Fatalf("describe touched Docker: %v", docker.calls())
	}
	// No such container, and ways of running it a move cannot reproduce.
	none := *src
	none.container = "headscale"
	if d, err := none.describe(ctx); err != nil || d.Found || d.Movable() {
		t.Fatalf("describe without a container: %+v %v", d, err)
	}
	docker.containers["in-a-volume"] = &fakeContainer{running: true, unsupported: []string{"its data at /var/lib/headscale is in a Docker volume (hs), not a host directory"},
		spec: panelmove.HeadscaleSpec{ImageID: "sha256:headscale"}}
	vol := *src
	vol.container = "in-a-volume"
	if d, err := vol.describe(ctx); err != nil || !d.Found || d.Movable() || !strings.Contains(strings.Join(d.Unsupported, " "), "Docker volume") {
		t.Fatalf("describe a container with a volume: %+v %v", d, err)
	}
	if _, err := vol.image(ctx); err == nil {
		t.Fatal("saved the image of a Headscale that cannot move")
	}

	// A stop before the move has a key and an image is refused: nothing was stopped.
	if err := src.stop(ctx); err == nil || !docker.containers["berth-headscale"].running {
		t.Fatalf("stop without a prepared move: %v", err)
	}
	info, err := src.image(ctx)
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := os.ReadFile(panelmove.HeadscaleFile(panelDir, "image"))
	if !bytes.Equal(saved, fakeImage("sha256:headscale")) || info.ImageBytes != int64(len(saved)) || len(info.ImageSHA256) != 64 || info.Spec.ImageID != "sha256:headscale" {
		t.Fatalf("saved image: %d bytes, info %+v", len(saved), info)
	}
	if got := panelmove.ReadHeadscaleInfo(panelDir); got == nil || got.Container != "berth-headscale" || len(got.Spec.Mounts) != 2 || !slices.Equal(got.LoopbackHosts, []string{"mesh.example.com"}) {
		t.Fatalf("recorded info: %+v", got)
	}
	if err := src.stop(ctx); err == nil || !docker.containers["berth-headscale"].running {
		t.Fatalf("stop without the move's key: %v", err)
	}
	key := panelmove.TokenKey("a-move-token")
	must(t, os.WriteFile(filepath.Join(panelDir, "panel-move.key"), key, 0o600))

	// The data cannot be copied (a symbolic link appeared): Headscale runs again as it ran.
	link := filepath.Join(roots[1], "link")
	must(t, os.Symlink("/etc/passwd", link))
	if err := src.stop(ctx); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("stop with data that cannot be copied: %v", err)
	}
	c := docker.containers["berth-headscale"]
	if !c.running || c.spec.Restart != "unless-stopped" {
		t.Fatalf("after a failed stop: running %v, restart %q", c.running, c.spec.Restart)
	}
	for _, f := range []string{"final", "stopped"} {
		if _, err := os.Stat(panelmove.HeadscaleFile(panelDir, f)); !os.IsNotExist(err) {
			t.Fatalf("a failed stop left %s", f)
		}
	}
	must(t, os.Remove(link))

	// Docker cannot stop it: nothing was sealed.
	docker.stopErr = errors.New("permission denied")
	if err := src.stop(ctx); err == nil || !c.running {
		t.Fatalf("stop when Docker refuses: %v", err)
	}
	if _, err := os.Stat(panelmove.HeadscaleFile(panelDir, "final")); !os.IsNotExist(err) {
		t.Fatal("data was sealed although Headscale did not stop")
	}
	docker.stopErr = nil

	// What Headscale wrote until the switch is in the copy.
	must(t, os.WriteFile(filepath.Join(roots[1], "db.sqlite"), []byte("nodes: a, b, late"), 0o600))
	docker.log = nil
	must(t, src.stop(ctx))
	if c.running || c.spec.Restart != "no" || !slices.Equal(docker.calls(), []string{"stop berth-headscale"}) {
		t.Fatalf("after the stop: running %v, restart %q, %v", c.running, c.spec.Restart, docker.calls())
	}
	sealed, err := os.ReadFile(panelmove.HeadscaleFile(panelDir, "final"))
	must(t, err)
	if bytes.Contains(sealed, []byte("noise-private-key")) {
		t.Fatal("the noise key is in the copy in the clear")
	}
	plain, err := panelmove.OpenHeadscale(sealed, key)
	must(t, err)
	out := filepath.Join(base, "out")
	must(t, panelmove.ExtractHeadscale(bytes.NewReader(plain), out, roots, false))
	if got, _ := os.ReadFile(filepath.Join(out, roots[1], "db.sqlite")); string(got) != "nodes: a, b, late" {
		t.Fatalf("database in the copy: %q", got)
	}
	// Nothing of the old Headscale's own is changed or removed.
	if got, _ := os.ReadFile(filepath.Join(roots[1], "noise_private.key")); string(got) != "noise-private-key" {
		t.Fatal("the stop touched Headscale's data")
	}
	// A stop asked twice keeps the record of how it ran before the first.
	must(t, src.stop(ctx))

	// The move is given up ("retire --undo"). The target may run its copy already, so the
	// old one is not started on the operator's word alone when the target answers, and not
	// without that word when it cannot be told. Refused, nothing changes here.
	must(t, os.WriteFile(panelmove.HeadscaleFile(panelDir, "probe"), []byte(`{"names":["mesh.example.com"],"addrs":["203.0.113.20"]}`), 0o600))
	var asked []string
	answers := func(yes bool) headscaleAnswerer {
		return func(_ context.Context, name, addr string) bool {
			asked = append(asked, name+"@"+addr)
			return yes
		}
	}
	for name, tc := range map[string]struct {
		confirm bool
		answers bool
		want    string
	}{
		"the target's copy answers":                       {false, true, "the target's copy runs"},
		"the target's copy answers, the operator insists": {true, true, "the target's copy runs"},
		"it cannot be told":                               {false, false, "--start-headscale"},
	} {
		stopped, err := checkUndoHeadscale(ctx, panelDir, docker, tc.confirm, answers(tc.answers))
		if !stopped || err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was changed here") {
			t.Fatalf("%s: %v %v", name, stopped, err)
		}
		if c.running || !src.exists("stopped") || !src.exists("final") {
			t.Fatalf("%s: a refused undo changed something (running %v)", name, c.running)
		}
	}
	if !slices.Contains(asked, "mesh.example.com@203.0.113.20") {
		t.Fatalf("asked %v", asked)
	}
	// Nothing answers there and the operator says its copy does not run: started again as it
	// ran, and the sealed copy is gone (Headscale writes again: it is no longer its data).
	stopped, err := checkUndoHeadscale(ctx, panelDir, docker, true, answers(false))
	if !stopped || err != nil {
		t.Fatalf("a confirmed undo: %v %v", stopped, err)
	}
	var said bytes.Buffer
	must(t, restartStoppedHeadscale(ctx, panelDir, docker, &said))
	if !c.running || c.spec.Restart != "unless-stopped" || !strings.Contains(said.String(), "runs here again") {
		t.Fatalf("after the undo: running %v, restart %q, said %q", c.running, c.spec.Restart, said.String())
	}
	for _, f := range []string{"final", "stopped"} {
		if _, err := os.Stat(panelmove.HeadscaleFile(panelDir, f)); !os.IsNotExist(err) {
			t.Fatalf("%s is still there after the undo", f)
		}
	}
	// Without a stopped Headscale the undo has nothing to ask or do.
	docker.log = nil
	said.Reset()
	if stopped, err := checkUndoHeadscale(ctx, panelDir, docker, false, answers(true)); stopped || err != nil {
		t.Fatalf("an undo without a stop: %v %v", stopped, err)
	}
	must(t, restartStoppedHeadscale(ctx, panelDir, docker, &said))
	must(t, src.start(ctx))
	if len(docker.calls()) != 0 || said.Len() != 0 {
		t.Fatalf("an undo without a stop: %v %q", docker.calls(), said.String())
	}
}

// How a container runs is read from Docker and given back to Docker on the target: the same
// mounts, ports, command and restart policy; what cannot be reproduced is named.
func TestHeadscaleSpecRoundTrip(t *testing.T) {
	port := network.MustParsePort
	ins := container.InspectResponse{
		Image:  "sha256:headscale",
		State:  &container.State{Running: true},
		Config: &container.Config{Image: "headscale/headscale:0.29.6@sha256:cabe", Cmd: []string{"serve"}, Entrypoint: []string{"/ko-app/headscale"}, Env: []string{"TZ=UTC"}, User: "65532"},
		HostConfig: &container.HostConfig{
			ReadonlyRootfs: true, Tmpfs: map[string]string{"/var/run/headscale": ""}, NetworkMode: "bridge",
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
			PortBindings: network.PortMap{
				port("8085/tcp"): {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: "8085"}},
				port("3478/udp"): {{HostPort: "3478"}},
			}},
		Mounts: []container.MountPoint{
			{Type: mount.TypeBind, Source: "/var/lib/berth/headscale", Destination: "/var/lib/headscale", RW: true},
			{Type: mount.TypeBind, Source: "/etc/berth/headscale", Destination: "/etc/headscale"},
			{Type: mount.TypeTmpfs, Destination: "/var/run/headscale"},
		},
	}
	spec, no := headscale.SpecOf(ins)
	if len(no) != 0 {
		t.Fatalf("the guide's container is not supported: %v", no)
	}
	if !slices.Equal(spec.Roots(), []string{"/etc/berth/headscale", "/var/lib/berth/headscale"}) || spec.ImageID != "sha256:headscale" || spec.Restart != "unless-stopped" {
		t.Fatalf("spec: %+v", spec)
	}
	// Through JSON, as it travels in the sealed configuration.
	raw, _ := json.Marshal(spec)
	var back panelmove.HeadscaleSpec
	must(t, json.Unmarshal(raw, &back))
	opts, err := headscaleCreateOptions("berth-headscale", back, "pmv_1")
	must(t, err)
	cfg, host := opts.Config, opts.HostConfig
	if opts.Name != "berth-headscale" || cfg.Image != "sha256:headscale" || !slices.Equal(cfg.Cmd, []string{"serve"}) || !slices.Equal(cfg.Entrypoint, []string{"/ko-app/headscale"}) ||
		cfg.User != "65532" || cfg.Labels[headscaleMoveLabel] != "pmv_1" {
		t.Fatalf("container config: %+v", cfg)
	}
	if !slices.Equal(host.Binds, []string{"/etc/berth/headscale:/etc/headscale:ro", "/var/lib/berth/headscale:/var/lib/headscale"}) || !host.ReadonlyRootfs ||
		host.RestartPolicy.Name != container.RestartPolicyUnlessStopped || host.NetworkMode != "bridge" || len(host.Tmpfs) != 1 {
		t.Fatalf("host config: %+v", host)
	}
	tcp, udp := host.PortBindings[port("8085/tcp")], host.PortBindings[port("3478/udp")]
	if len(tcp) != 1 || tcp[0].HostIP.String() != "127.0.0.1" || tcp[0].HostPort != "8085" || len(udp) != 1 || udp[0].HostIP.IsValid() || udp[0].HostPort != "3478" {
		t.Fatalf("published ports: %+v", host.PortBindings)
	}
	if _, ok := cfg.ExposedPorts[port("3478/udp")]; !ok {
		t.Fatalf("exposed ports: %+v", cfg.ExposedPorts)
	}

	for name, change := range map[string]func(*container.InspectResponse){
		"a Docker volume": func(c *container.InspectResponse) {
			c.Mounts = append(c.Mounts, container.MountPoint{Type: mount.TypeVolume, Name: "hs", Destination: "/data"})
		},
		"a network of its own": func(c *container.InspectResponse) { c.HostConfig.NetworkMode = "mesh-net" },
		"privileged":           func(c *container.InspectResponse) { c.HostConfig.Privileged = true },
		"volumes from":         func(c *container.InspectResponse) { c.HostConfig.VolumesFrom = []string{"other"} },
		"no image":             func(c *container.InspectResponse) { c.Image = "" },
	} {
		c := ins
		hc := *ins.HostConfig
		c.HostConfig = &hc
		c.Mounts = slices.Clone(ins.Mounts)
		change(&c)
		if _, no := headscale.SpecOf(c); len(no) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
}

// What the admin is told before and after a move, for the ways the mesh can be set up.
func TestMeshMoveChecksAndNotes(t *testing.T) {
	old := core.Node{ID: "n_old", Name: "tokyo-1", Ingress: true, PublicIP: "203.0.113.10", BackendIP: "100.64.0.1"}
	neu := core.Node{ID: "n_new", Name: "hk-1", Ingress: true, PublicIP: "203.0.113.20", BackendIP: "100.64.0.2"}
	dns := map[string]string{"mesh.example.com": "203.0.113.10", "derp.example.com": "203.0.113.10"}
	lookup := func(host string) meshAnswer {
		if a, ok := dns[host]; ok && a != "" {
			return meshAnswer{Addrs: []netip.Addr{netip.MustParseAddr(a)}}
		}
		return meshAnswer{}
	}
	movable := &panelmove.HeadscaleDescription{Container: "berth-headscale", Found: true, Running: true, LoopbackHosts: []string{"mesh.example.com"},
		Spec: &panelmove.HeadscaleSpec{ImageID: "sha256:headscale", Mounts: []panelmove.HeadscaleMount{{Source: "/etc/berth/headscale"}, {Source: "/var/lib/berth/headscale"}},
			Ports: []panelmove.HeadscalePort{{HostPort: "3478", Container: "3478/udp"}}}}
	guide := panelmove.MeshControl{URL: "https://mesh.example.com:8085", LoginServer: "https://mesh.example.com", Passthrough: true, TLSBackend: "127.0.0.1:8085"}
	base := meshMove{mc: guide, container: "berth-headscale", publicHost: "mesh.example.com", derpHost: "derp.example.com", desc: movable,
		control: &old, nodes: []core.Node{old, neu}, lookup: lookup}
	has := func(list []string, wants ...string) bool {
		all := strings.Join(list, "\n")
		for _, w := range wants {
			if !strings.Contains(all, w) {
				return false
			}
		}
		return true
	}

	// The deployment guide's setup: Headscale moves, nothing blocks, and the notes say what
	// happens at the switch, where the names point, and what does not move.
	if b := base.blockers(); len(b) != 0 {
		t.Fatalf("blockers of the guide's setup: %v", b)
	}
	w := base.warnings()
	if !has(w, "Headscale moves with the panel", "/var/lib/berth/headscale", "never runs in both places", "retire --undo",
		"mesh.example.com points at this machine (203.0.113.10)", "derp.example.com points at this machine", "passes the name on", "STUN",
		"renews the TLS certificate", "UDP ports", "private keys") {
		t.Fatalf("warnings:\n%s", strings.Join(w, "\n"))
	}
	// With a destination chosen the notes name its address.
	prepared := base
	prepared.prepared, prepared.carried, prepared.target = true, true, &neu
	if w := prepared.warnings(); !has(w, "Point the record at 203.0.113.20") {
		t.Fatalf("warnings with a destination:\n%s", strings.Join(w, "\n"))
	}
	// A name that does not resolve, and a login server that is an address, block the switch.
	dns["derp.example.com"] = ""
	if b := base.blockers(); len(b) != 1 || !strings.Contains(b[0], "derp.example.com does not resolve") {
		t.Fatalf("blockers with a name that does not resolve: %v", b)
	}
	dns["derp.example.com"] = "203.0.113.10"
	byIP := base
	byIP.mc.LoginServer, byIP.publicHost, byIP.derpHost = "https://203.0.113.10:8443", "", ""
	byIP.mc.Passthrough = false
	if b := byIP.blockers(); len(b) != 1 || !has(b, "203.0.113.10", "DNS name", "every node would have to be told") {
		t.Fatalf("blockers with a login server that is an address: %v", b)
	}
	// Served by Headscale's own port, not through an ingress: nothing passes the name on.
	direct := base
	direct.mc = panelmove.MeshControl{URL: "http://127.0.0.1:8085", LoginServer: "https://mesh.example.com:8443"}
	direct.publicHost, direct.derpHost = "", ""
	if w := direct.warnings(); !has(w, "nothing there passes it on", "Change the record right after the switch") || has(w, "passes the name on to the control node") {
		t.Fatalf("warnings of a name served by Headscale's own port:\n%s", strings.Join(w, "\n"))
	}
	// A name that points nowhere this platform knows.
	dns["mesh.example.com"] = "198.51.100.77"
	if w := base.warnings(); !has(w, "mesh.example.com resolves to 198.51.100.77, which is no address of this platform's nodes") {
		t.Fatalf("warnings with an unknown address:\n%s", strings.Join(w, "\n"))
	}
	dns["mesh.example.com"] = "203.0.113.10"

	// A Headscale that runs here in a way a move cannot reproduce, or cannot be looked at, or
	// is not the guide's container: the switch is blocked, and the reason says what forcing
	// it does.
	stuck := base
	stuck.desc = &panelmove.HeadscaleDescription{Container: "berth-headscale", Found: true, Unsupported: []string{"its data at /var/lib/headscale is in a Docker volume (hs), not a host directory"}}
	if b := stuck.blockers(); len(b) != 1 || !has(b, "Docker volume", "Move Headscale by hand", "Switching anyway leaves Headscale on this machine", "lose the mesh's control plane") {
		t.Fatalf("blockers of a Headscale that cannot move: %v", b)
	}
	if w := stuck.warnings(); w != nil {
		t.Fatalf("a Headscale that stays has the notes of one that stays: %v", w)
	}
	blind := base
	blind.desc, blind.descErr = nil, errors.New("the agent on node tokyo-1 is too old to move Headscale; upgrade it")
	if b := blind.blockers(); len(b) != 1 || !has(b, "could not be looked at", "too old") {
		t.Fatalf("blockers when the machine cannot be asked: %v", b)
	}
	systemd := base
	systemd.desc = &panelmove.HeadscaleDescription{Container: "berth-headscale"}
	systemd.mc = panelmove.MeshControl{URL: "http://127.0.0.1:8085", LoginServer: "https://mesh.example.com"}
	if b := systemd.blockers(); len(b) != 1 || !has(b, "not as a container named berth-headscale", "--headscale-container", "the new panel manages it at https://mesh.example.com") {
		t.Fatalf("blockers of a Headscale that is not a container: %v", b)
	}
	// The hosts entry gives it away even when the panel calls it by name.
	named := systemd
	named.desc = &panelmove.HeadscaleDescription{Container: "berth-headscale", LoopbackHosts: []string{"mesh.example.com"}}
	named.mc = panelmove.MeshControl{URL: "https://mesh.example.com:8085", LoginServer: "https://mesh.example.com"}
	if b := named.blockers(); len(b) != 1 {
		t.Fatalf("blockers of a Headscale called by a name that is loopback here: %v", b)
	}
	// Headscale on another machine: nothing of it moves, nothing blocks.
	away := base
	away.desc = &panelmove.HeadscaleDescription{Container: "berth-headscale"}
	away.mc = panelmove.MeshControl{URL: "https://hs.internal.example.com", LoginServer: "https://mesh.example.com"}
	away.publicHost, away.derpHost = "", ""
	if b, w := away.blockers(), away.warnings(); len(b) != 0 || w != nil {
		t.Fatalf("a Headscale elsewhere: %v %v", b, w)
	}
	// A move prepared before Headscale could be looked at does not silently leave it behind.
	late := base
	late.prepared, late.carried = true, false
	if b := late.blockers(); len(b) != 1 || !has(b, "prepared without Headscale", "Cancel the move") {
		t.Fatalf("blockers of a move prepared without Headscale: %v", b)
	}
	// No mesh at all.
	if b, w := (meshMove{lookup: lookup}).blockers(), (meshMove{lookup: lookup}).warnings(); len(b) != 0 || w != nil {
		t.Fatalf("without a mesh: %v %v", b, w)
	}

	// After the move, on the new panel (n_new is the control node now): a name that still
	// points at the old machine is said, with what must hold until the record is changed;
	// once it points here there is nothing left to say.
	after := meshMove{mc: guide, container: "berth-headscale", publicHost: "mesh.example.com", derpHost: "derp.example.com",
		prepared: true, carried: true, control: &neu, nodes: []core.Node{old, neu}, lookup: lookup}
	if w := after.afterMove(); len(w) != 2 || !has(w, "mesh.example.com points at node tokyo-1 (203.0.113.10)", "while that machine is online and an ingress node", "Point the record at 203.0.113.20", "before that machine is shut down") {
		t.Fatalf("after the move:\n%s", strings.Join(w, "\n"))
	}
	dns["mesh.example.com"], dns["derp.example.com"] = "203.0.113.20", "203.0.113.20"
	if w := after.afterMove(); len(w) != 0 {
		t.Fatalf("after DNS was changed: %v", w)
	}
	notCarried := after
	notCarried.carried = false
	dns["mesh.example.com"] = "203.0.113.10"
	if w := notCarried.afterMove(); len(w) != 0 {
		t.Fatalf("a move that left Headscale where it was: %v", w)
	}
	// The old machine is no longer an ingress node: nothing passes the name on any more.
	gone := after
	plain := old
	plain.Ingress = false
	gone.nodes = []core.Node{plain, neu}
	if w := gone.afterMove(); !has(w, "nothing there passes it on") {
		t.Fatalf("after the old machine stopped being an ingress node:\n%s", strings.Join(w, "\n"))
	}
}
