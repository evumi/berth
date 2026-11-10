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
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/certs"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// oneHeadscale is the invariant every interrupted or failed path must end in: the old
// Headscale runs, or the new one runs and the old one is stopped. Never both, never neither.
func oneHeadscale(t *testing.T, old, target *fakeDocker, when string) {
	t.Helper()
	o := old.running("berth-headscale")
	n := target != nil && target.running("berth-headscale")
	if o == n {
		t.Fatalf("%s: Headscale runs on the old machine: %v, on the target: %v", when, o, n)
	}
}

type fakeResolver map[string]func() (certs.DNSAnswer, error)

func (f fakeResolver) Resolve(_ context.Context, host, family string) (certs.DNSAnswer, error) {
	if fn, ok := f[host+"/"+family]; ok {
		return fn()
	}
	return certs.DNSAnswer{NXDomain: true}, nil
}

// The deployment guide maps the mesh's name to loopback in the hosts file of Headscale's
// machine, and a move-in adds the same line on the target. The panel's own resolver would
// answer 127.0.0.1 before and after the move. Where the nodes are sent is read from public
// DNS; an answer that is this machine's own, or none at all, is never taken for a record
// that was changed: the name counts as still pointing at the old machine.
func TestMeshNamesAreReadFromPublicDNSNotTheHostsFile(t *testing.T) {
	addr := func(ips ...string) func() (certs.DNSAnswer, error) {
		return func() (certs.DNSAnswer, error) {
			var a certs.DNSAnswer
			for _, ip := range ips {
				a.Addrs = append(a.Addrs, netip.MustParseAddr(ip))
			}
			return a, nil
		}
	}
	res := fakeResolver{
		"public.example.com/A":    addr("203.0.113.10"),
		"hosts.example.com/A":     addr("127.0.0.1"),
		"hosts6.example.com/AAAA": addr("::1"),
		"fallback.example.com/A": func() (certs.DNSAnswer, error) {
			return certs.DNSAnswer{Addrs: []netip.Addr{netip.MustParseAddr("203.0.113.10")}, Fallback: true}, nil
		},
		"down.example.com/A":    func() (certs.DNSAnswer, error) { return certs.DNSAnswer{}, errors.New("i/o timeout") },
		"down.example.com/AAAA": func() (certs.DNSAnswer, error) { return certs.DNSAnswer{}, errors.New("i/o timeout") },
		"half.example.com/A":    addr("203.0.113.10"),
		"half.example.com/AAAA": func() (certs.DNSAnswer, error) { return certs.DNSAnswer{}, errors.New("SERVFAIL") },
	}
	cache := &dnsCache{resolve: res}
	cache.prefetch(context.Background(), []string{"public.example.com", "hosts.example.com", "hosts6.example.com", "fallback.example.com", "down.example.com", "half.example.com", "absent.example.com"})
	for host, want := range map[string]struct {
		addrs   int
		unknown string
	}{
		"public.example.com":   {1, ""},
		"hosts.example.com":    {0, "loopback"},
		"hosts6.example.com":   {0, "loopback"},
		"fallback.example.com": {0, "own resolver"},
		"down.example.com":     {0, "lookup failed"},
		"half.example.com":     {1, ""},
		"absent.example.com":   {0, ""},
	} {
		got := cache.lookup(host)
		if len(got.Addrs) != want.addrs || (want.unknown == "") != (got.Unknown == "") || !strings.Contains(got.Unknown, want.unknown) {
			t.Errorf("%s: %+v, want %d addresses and unknown %q", host, got, want.addrs, want.unknown)
		}
	}
	if (&dnsCache{}).lookup("mesh.example.com").Unknown == "" {
		t.Error("a panel without a resolver took a name for resolved")
	}

	old := core.Node{ID: "n_old", Name: "tokyo-1", Ingress: true, PublicIP: "203.0.113.10", BackendIP: "100.64.0.1"}
	neu := core.Node{ID: "n_new", Name: "hk-1", Ingress: true, PublicIP: "203.0.113.20", BackendIP: "100.64.0.2"}
	movable := &panelmove.HeadscaleDescription{Container: "berth-headscale", Found: true, Running: true, LoopbackHosts: []string{"mesh.example.com"},
		Spec: &panelmove.HeadscaleSpec{ImageID: "sha256:headscale", Mounts: []panelmove.HeadscaleMount{{Source: "/etc/berth/headscale"}}}}
	guide := panelmove.MeshControl{URL: "https://mesh.example.com:8085", LoginServer: "https://mesh.example.com", Passthrough: true, TLSBackend: "127.0.0.1:8085"}
	// What the panel's own resolver would have said on either machine.
	hostsFile := func(string) meshAnswer {
		return publicAnswer(func(string) (certs.DNSAnswer, error) { return addr("127.0.0.1")() })
	}
	before := meshMove{mc: guide, container: "berth-headscale", publicHost: "mesh.example.com", desc: movable,
		control: &old, target: &neu, nodes: []core.Node{old, neu}, lookup: hostsFile, prepared: true, carried: true}
	if w := strings.Join(before.warnings(), "\n"); !strings.Contains(w, "could not be read from public DNS") || !strings.Contains(w, "do not shut that machine down") || strings.Contains(w, "127.0.0.1,") || strings.Contains(w, "resolves to 127.0.0.1") {
		t.Fatalf("before the move, with only a loopback answer:\n%s", w)
	}
	after := before
	after.control = &neu
	notes := after.afterMove()
	if len(notes) != 1 || !strings.Contains(notes[0], "Treat it as still pointing at the old panel's machine") || !strings.Contains(notes[0], "203.0.113.20") {
		t.Fatalf("after the move a name that cannot be read must stay listed, so the old machine is not shut down on it: %v", notes)
	}
	// A record that really does not exist is told apart from one that could not be read.
	absent := before
	absent.lookup = func(string) meshAnswer { return meshAnswer{} }
	if b := absent.blockers(); len(b) != 1 || !strings.Contains(b[0], "does not resolve") {
		t.Fatalf("blockers of a name without a record: %v", b)
	}
	if b := before.blockers(); len(b) != 0 {
		t.Fatalf("a name that could not be read is not one without a record: %v", b)
	}
	// And only a record that points at the new machine clears the list.
	after.lookup = func(string) meshAnswer { return meshAnswer{Addrs: []netip.Addr{netip.MustParseAddr("203.0.113.20")}} }
	if notes := after.afterMove(); len(notes) != 0 {
		t.Fatalf("after the record was changed: %v", notes)
	}
}

type blockingDocker struct {
	*fakeDocker
	entered, release chan struct{}
}

func (b *blockingDocker) Stop(ctx context.Context, name string) error {
	close(b.entered)
	<-b.release
	return b.fakeDocker.Stop(ctx, name)
}

// The panel gives up waiting for a stop (the request went away) and asks for a start while
// the stop still runs inside Docker. The start waits for it and undoes all of it: Headscale
// is not left stopped with nobody knowing.
func TestStartWaitsForAStopThatStillRuns(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	panelDir := filepath.Join(base, "panel")
	must(t, os.MkdirAll(panelDir, 0o700))
	src, docker, _ := oldHeadscale(t, base, panelDir)
	_, err := src.image(ctx)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(panelDir, "panel-move.key"), panelmove.TokenKey("tok"), 0o600))
	bd := &blockingDocker{fakeDocker: docker, entered: make(chan struct{}), release: make(chan struct{})}
	stopper := *src
	stopper.docker = bd
	stopped := make(chan error, 1)
	go func() { stopped <- stopper.stop(ctx) }()
	<-bd.entered
	started := make(chan error, 1)
	go func() { started <- src.start(ctx) }() // another process: move-headscale --op start
	select {
	case err := <-started:
		t.Fatalf("the start did not wait for the running stop: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(bd.release)
	must(t, <-stopped)
	must(t, <-started)
	c := docker.containers["berth-headscale"]
	if !docker.running("berth-headscale") || c.spec.Restart != "unless-stopped" || src.exists("stopped") || src.exists("final") {
		t.Fatalf("after stop and start: running %v, restart %q, record %v, sealed copy %v", c.running, c.spec.Restart, src.exists("stopped"), src.exists("final"))
	}
	oneHeadscale(t, docker, nil, "a start that raced a stop")
}

// The record of a stop is gone (an older program started while the stop ran, a file was
// removed) but the container is stopped with its restart policy cleared and a sealed copy
// lies there: what the container does decides, and a start brings it back as it ran.
func TestStartGoesByWhatTheContainerDoesWhenTheRecordIsLost(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	panelDir := filepath.Join(base, "panel")
	must(t, os.MkdirAll(panelDir, 0o700))
	src, docker, _ := oldHeadscale(t, base, panelDir)
	_, err := src.image(ctx)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(panelDir, "panel-move.key"), panelmove.TokenKey("tok"), 0o600))
	must(t, src.stop(ctx))
	must(t, os.Remove(panelmove.HeadscaleFile(panelDir, "stopped")))
	if docker.running("berth-headscale") {
		t.Fatal("the stop did not stop it")
	}
	// "retire --undo" sees it too, and asks before it starts anything.
	if stopped, err := checkUndoHeadscale(ctx, panelDir, docker, false, func(context.Context, string, string) bool { return false }); !stopped || err == nil {
		t.Fatalf("undo without the record: %v %v", stopped, err)
	}
	must(t, src.start(ctx))
	c := docker.containers["berth-headscale"]
	if !docker.running("berth-headscale") || c.spec.Restart != "unless-stopped" || src.exists("final") {
		t.Fatalf("after the start: running %v, restart %q, sealed copy %v", c.running, c.spec.Restart, src.exists("final"))
	}
	// A Headscale that runs is never touched by a start.
	docker.log = nil
	must(t, src.start(ctx))
	if len(docker.calls()) != 0 {
		t.Fatalf("a start of a running Headscale: %v", docker.calls())
	}
	// Nor one the operator stopped by hand before any move stopped it (no sealed copy, its
	// restart policy as it was).
	must(t, os.Remove(filepath.Join(panelDir, "panel-move.key")))
	c.running = false
	must(t, src.start(ctx))
	if docker.running("berth-headscale") {
		t.Fatal("a Headscale the operator stopped was started")
	}
}

// Mounts of which one lies inside another are named when the move is looked at.
func TestDescribeRefusesNestedMounts(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	panelDir := filepath.Join(base, "panel")
	must(t, os.MkdirAll(panelDir, 0o700))
	src, docker, roots := oldHeadscale(t, base, panelDir)
	inner := filepath.Join(roots[0], "data")
	must(t, os.MkdirAll(inner, 0o700))
	c := docker.containers["berth-headscale"]
	c.spec.Mounts = []panelmove.HeadscaleMount{{Source: roots[0], Target: "/etc/headscale"}, {Source: inner, Target: "/var/lib/headscale"}}
	d, err := src.describe(ctx)
	if err != nil || d.Movable() || !strings.Contains(strings.Join(d.Unsupported, " "), "lies inside") {
		t.Fatalf("describe with nested mounts: %+v %v", d, err)
	}
	if _, err := src.image(ctx); err == nil {
		t.Fatal("a move was prepared with nested mounts")
	}
	if b := (meshMove{mc: panelmove.MeshControl{URL: "http://127.0.0.1:8085"}, container: "berth-headscale", desc: d, lookup: func(string) meshAnswer { return meshAnswer{} }}).blockers(); len(b) != 1 || !strings.Contains(b[0], "lies inside") {
		t.Fatalf("blockers: %v", b)
	}
}

// The move's files are in a directory the panel's user can write, and the process that
// writes there for the move is root. It follows no symbolic link, and what it seals is what
// Docker says the container mounts, not what a file in that directory says.
func TestRootFollowsNoSymlinkInThePanelsDirectory(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	panelDir := filepath.Join(base, "panel")
	moveDir := filepath.Join(panelDir, "panel-move")
	must(t, os.MkdirAll(moveDir, 0o700))
	src, docker, roots := oldHeadscale(t, base, panelDir)
	victim := filepath.Join(base, "etc-shadow")
	must(t, os.WriteFile(victim, []byte("root's file"), 0o600))
	intact := func(when string) {
		t.Helper()
		if got, _ := os.ReadFile(victim); string(got) != "root's file" {
			t.Fatalf("%s: a file outside the move's directory was written through a symbolic link: %q", when, got)
		}
	}
	// Links where the image, its temporary file and the description are written.
	for _, name := range []string{"headscale-image.tar.tmp", "headscale-image.tar", "headscale.json.tmp", "headscale.json"} {
		must(t, os.Symlink(victim, filepath.Join(moveDir, name)))
	}
	info, err := src.image(ctx)
	must(t, err)
	intact("image")
	for _, name := range []string{"headscale-image.tar", "headscale.json"} {
		if st, err := os.Lstat(filepath.Join(moveDir, name)); err != nil || !st.Mode().IsRegular() {
			t.Fatalf("%s after the image was saved: %v %v", name, st, err)
		}
	}
	// The key is a link: not read.
	secret := filepath.Join(base, "another-key")
	must(t, os.WriteFile(secret, panelmove.TokenKey("not-the-moves"), 0o600))
	must(t, os.Symlink(secret, filepath.Join(panelDir, "panel-move.key")))
	if err := src.stop(ctx); err == nil || !docker.running("berth-headscale") {
		t.Fatalf("stop with a key that is a symbolic link: %v", err)
	}
	must(t, os.Remove(filepath.Join(panelDir, "panel-move.key")))
	key := panelmove.TokenKey("tok")
	must(t, os.WriteFile(filepath.Join(panelDir, "panel-move.key"), key, 0o600))

	// The panel's user rewrites the description to name another directory, and plants links
	// where the record of the stop and the sealed copy go.
	private := filepath.Join(base, "root-only")
	must(t, os.MkdirAll(private, 0o700))
	must(t, os.WriteFile(filepath.Join(private, "id_ed25519"), []byte("another secret"), 0o600))
	tampered := *info
	tampered.Spec.Mounts = []panelmove.HeadscaleMount{{Source: private, Target: "/x"}}
	raw, _ := json.Marshal(tampered)
	must(t, os.WriteFile(filepath.Join(moveDir, "headscale.json"), raw, 0o600))
	for _, name := range []string{"headscale-stopped.json", "headscale-final.sealed.tmp", "headscale-final.sealed"} {
		must(t, os.Symlink(victim, filepath.Join(moveDir, name)))
	}
	must(t, src.stop(ctx))
	intact("stop")
	sealed, err := os.ReadFile(filepath.Join(moveDir, "headscale-final.sealed"))
	must(t, err)
	plain, err := panelmove.OpenHeadscale(sealed, key)
	must(t, err)
	if bytes.Contains(plain, []byte("another secret")) || !bytes.Contains(plain, []byte("noise-private-key")) {
		t.Fatal("the sealed copy holds what the description named, not what the container mounts")
	}
	out := filepath.Join(base, "out")
	must(t, panelmove.ExtractHeadscale(bytes.NewReader(plain), out, roots, false))
	// The record of the stop is a link by the time of the start: not trusted, but the
	// container's own state still brings Headscale back.
	must(t, os.Remove(filepath.Join(moveDir, "headscale-stopped.json")))
	must(t, os.Symlink(victim, filepath.Join(moveDir, "headscale-stopped.json")))
	if err := src.start(ctx); err == nil {
		t.Fatal("a record that is a symbolic link was read")
	}
	must(t, os.Remove(filepath.Join(moveDir, "headscale-stopped.json")))
	must(t, os.WriteFile(filepath.Join(moveDir, "headscale.json"), mustJSON(t, info), 0o600))
	must(t, src.start(ctx))
	intact("start")
	oneHeadscale(t, docker, nil, "after the start")

	// The move's directory itself is a link to somewhere else: nothing is written there.
	elsewhere := filepath.Join(base, "elsewhere")
	must(t, os.MkdirAll(elsewhere, 0o700))
	must(t, os.RemoveAll(moveDir))
	must(t, os.Symlink(elsewhere, moveDir))
	if _, err := src.image(ctx); err == nil {
		t.Fatal("the image was saved through a move directory that is a symbolic link")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("files were written through the link: %v", entries)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	must(t, err)
	return b
}

func headscaleTarget(t *testing.T, base, token string, docker *fakeDocker) *autoMoveIn {
	t.Helper()
	dir := t.TempDir()
	return &autoMoveIn{from: []string{base}, token: token, statusFile: filepath.Join(dir, "status.json"), root: filepath.Join(dir, "root"), out: io.Discard,
		headscale: docker, headscaleUp: 300 * time.Millisecond, registryFinal: 2 * time.Second, portFree: func(string, string) error { return nil },
		probeMesh:  func(_ context.Context, url string) panelmove.MeshProbe { return panelmove.MeshProbe{URL: url} },
		probeLocal: func(context.Context, string) error { return nil }}
}

// The image is loaded when the move is prepared and used only after the switch, which may be
// days later. Loaded by its ID it has no name and no container, so node cleanup would remove
// it: it gets a name cleanup keeps, and if it is gone all the same it is fetched again from
// the retired old panel before anything of Headscale is written.
func TestMoveInLoadsHeadscalesImageAgainWhenItIsGone(t *testing.T) {
	ctx := context.Background()
	_, base, token, info, roots := headscaleMoveSource(t, panelmove.PhaseSwitching)
	b := &panelmove.Bundle{MoveID: "pmv_1", Headscale: info, Args: []string{"--headscale-url", "http://127.0.0.1:8085"}}
	bearer, key := panelmove.TokenBearer(token), panelmove.TokenKey(token)
	docker := newFakeDocker()
	a := headscaleTarget(t, base, token, docker)
	must(t, a.prepareHeadscale(ctx, b, bearer))
	if docker.tags[panelmove.HeadscaleImageRepo+":pmv_1"] != "sha256:headscale" {
		t.Fatalf("the loaded image's names: %v", docker.tags)
	}
	// Node cleanup ran overnight.
	docker.mu.Lock()
	delete(docker.images, "sha256:headscale")
	docker.log = nil
	docker.mu.Unlock()
	must(t, a.installHeadscale(ctx, b, bearer, key))
	if !slices.Equal(docker.calls(), []string{"load sha256:headscale", "create berth-headscale", "start berth-headscale"}) {
		t.Fatalf("Docker after the image was gone: %v", docker.calls())
	}
	if !docker.running("berth-headscale") {
		t.Fatal("Headscale does not run on the target")
	}
	// The old panel no longer has the image either: nothing is written, so the move can
	// still be given up with the old Headscale's data the only copy in use.
	docker2 := newFakeDocker()
	a2 := headscaleTarget(t, "http://127.0.0.1:1", token, docker2)
	if err := a2.installHeadscale(ctx, b, bearer, key); err == nil || !strings.Contains(err.Error(), "image") {
		t.Fatalf("install without the image anywhere: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a2.root, roots[1])); !os.IsNotExist(err) {
		t.Fatal("Headscale's directories were written although its image is missing")
	}
	if _, ok := docker2.containers["berth-headscale"]; ok {
		t.Fatal("a container was created without its image")
	}
}

// A Headscale whose container runs but which does not serve (it cannot open its database
// and restarts in a loop, or it listens somewhere else) must not get a panel started on it,
// whatever address the panel calls it by.
func TestMoveInWaitsForHeadscalesHealthWhateverThePanelCallsItBy(t *testing.T) {
	ctx := context.Background()
	_, base, token, info, _ := headscaleMoveSource(t, panelmove.PhaseSwitching)
	// The panel calls Headscale by a name that is not this machine's.
	b := &panelmove.Bundle{MoveID: "pmv_1", Headscale: info, Args: []string{"--headscale-url", "https://hs.example.com:8443", "--headscale-login-server", "https://mesh.example.com"}}
	bearer, key := panelmove.TokenBearer(token), panelmove.TokenKey(token)
	named, local := headscaleHealthURLs(b)
	if named != "" || !slices.Equal(local, []string{"https://127.0.0.1:8085", "http://127.0.0.1:8085"}) {
		t.Fatalf("where its health is asked: %q %v", named, local)
	}
	old := probePause
	probePause = 20 * time.Millisecond
	defer func() { probePause = old }()
	docker := newFakeDocker()
	a := headscaleTarget(t, base, token, docker)
	var asked []string
	healthy := false
	a.probeLocal = func(_ context.Context, base string) error {
		asked = append(asked, base)
		if healthy && strings.HasPrefix(base, "https://") {
			return nil
		}
		return errors.New("connection refused")
	}
	must(t, a.prepareHeadscale(ctx, b, bearer))
	err := a.installHeadscale(ctx, b, bearer, key)
	if err == nil || !strings.Contains(err.Error(), "did not come up") || !strings.Contains(err.Error(), "no healthy answer") {
		t.Fatalf("install of a Headscale that runs and does not serve: %v", err)
	}
	if !docker.running("berth-headscale") || len(asked) < 2 {
		t.Fatalf("running %v, asked %v", docker.running("berth-headscale"), asked)
	}
	healthy = true
	must(t, a.installHeadscale(ctx, b, bearer, key))

	// The guide's setup is asked as the panel will ask, by name; a loopback address too.
	for name, tc := range map[string]struct {
		args  []string
		named string
	}{
		"by a name the hosts file maps here": {[]string{"--headscale-url", "https://mesh.example.com:8085"}, "https://mesh.example.com:8085"},
		"by a loopback address":              {[]string{"--headscale-url", "http://127.0.0.1:8085"}, "http://127.0.0.1:8085"},
	} {
		if named, local := headscaleHealthURLs(&panelmove.Bundle{Headscale: info, Args: tc.args}); named != tc.named || len(local) != 0 {
			t.Errorf("%s: %q %v", name, named, local)
		}
	}
	// On the host network nothing is published: the ports the panel's configuration names.
	hostNet := *info
	hostNet.Spec.Ports, hostNet.Spec.Network = nil, "host"
	_, local = headscaleHealthURLs(&panelmove.Bundle{Headscale: &hostNet, Args: []string{"--headscale-url", "https://hs.example.com:8443", "--headscale-tls-backend", "127.0.0.1:9443"}})
	if !slices.Contains(local, "https://127.0.0.1:9443") || !slices.Contains(local, "https://127.0.0.1:8443") {
		t.Fatalf("health addresses on the host network: %v", local)
	}
}

// A move given up after the switch, before the panel started on the target: the target's
// agent removes what this move-in put there for Headscale, and only that. Then the old
// Headscale may run again.
func TestCancelledMoveRemovesItsHeadscaleFromTheTarget(t *testing.T) {
	ctx := context.Background()
	_, base, token, info, roots := headscaleMoveSource(t, panelmove.PhaseSwitching)
	b := &panelmove.Bundle{MoveID: "pmv_1", Headscale: info, Args: []string{"--headscale-url", "https://mesh.example.com:8085"}}
	bearer, key := panelmove.TokenBearer(token), panelmove.TokenKey(token)
	docker := newFakeDocker()
	a := headscaleTarget(t, base, token, docker)
	hosts := filepath.Join(a.root, "etc", "hosts")
	must(t, os.MkdirAll(filepath.Dir(hosts), 0o755))
	must(t, os.WriteFile(hosts, []byte("127.0.0.1 localhost\n10.0.0.5 db.internal\n"), 0o644))
	must(t, a.prepareHeadscale(ctx, b, bearer))
	must(t, a.installHeadscale(ctx, b, bearer, key))
	if got, _ := os.ReadFile(hosts); !strings.Contains(string(got), "127.0.0.1 mesh.example.com") {
		t.Fatalf("hosts file after the install:\n%s", got)
	}
	// Something else on the node that is not this move's.
	docker.containers["someone-elses"] = &fakeContainer{running: true}
	must(t, undoHeadscale(ctx, a.statusFile, a.root, docker))
	if _, ok := docker.containers["berth-headscale"]; ok || docker.containers["someone-elses"] == nil {
		t.Fatalf("containers after the undo: %v", docker.containers)
	}
	for _, root := range roots {
		if _, err := os.Stat(filepath.Join(a.root, root)); !os.IsNotExist(err) {
			t.Fatalf("%s is still on the target", root)
		}
	}
	if got, _ := os.ReadFile(hosts); string(got) != "127.0.0.1 localhost\n10.0.0.5 db.internal\n" {
		t.Fatalf("hosts file after the undo:\n%s", got)
	}
	if _, err := os.Stat(headscaleMarker(a.statusFile)); !os.IsNotExist(err) {
		t.Fatal("the record is still there")
	}
	// Again, or on a node this move put nothing on: nothing to do.
	docker.log = nil
	must(t, undoHeadscale(ctx, a.statusFile, a.root, docker))
	if len(docker.calls()) != 0 {
		t.Fatalf("a second undo: %v", docker.calls())
	}

	// A container of that name that is not this move's (the record says pmv_1, the container
	// another move): left alone, with its data, and the undo says so, which refuses the cancel.
	docker = newFakeDocker()
	a = headscaleTarget(t, base, token, docker)
	must(t, a.prepareHeadscale(ctx, b, bearer))
	must(t, a.installHeadscale(ctx, b, bearer, key))
	docker.containers["berth-headscale"].moveID = "pmv_other"
	if err := undoHeadscale(ctx, a.statusFile, a.root, docker); err == nil || !docker.running("berth-headscale") {
		t.Fatalf("undo of a container that is not this move's: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.root, roots[1], "db.sqlite")); err != nil {
		t.Fatal("the data of a container that was left alone was removed")
	}
}

// "Nothing breaks at the switch" holds only when the other ingress nodes can pass the mesh's
// names on to the destination, which needs its public IP: without one the move is not
// prepared, and nothing says a name is passed on when it would not be.
func TestTargetWithoutAPublicIPCannotTakeHeadscaleBehindAnIngress(t *testing.T) {
	ctx := context.Background()
	h := &headscaleMover{passthrough: true}
	for name, tc := range map[string]struct {
		n  core.Node
		ok bool
	}{
		"an ingress node with a detected IP": {core.Node{Ingress: true, PublicIP: "203.0.113.20"}, true},
		"with the admin's IP":                {core.Node{Ingress: true, PublicAddress: "2001:db8::20"}, true},
		"with only a DNS name":               {core.Node{Ingress: true, PublicAddress: "hk.example.com"}, false},
		"without any":                        {core.Node{Ingress: true}, false},
		"not an ingress node":                {core.Node{PublicIP: "203.0.113.20"}, false},
	} {
		if err := h.CheckTarget(ctx, tc.n); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Headscale on a port of its own needs neither.
	if err := (&headscaleMover{}).CheckTarget(ctx, core.Node{}); err != nil {
		t.Fatalf("without names behind an ingress: %v", err)
	}
	// The note after the move, on a new control node that has no public IP (set aside later).
	old := core.Node{ID: "n_old", Name: "tokyo-1", Ingress: true, PublicIP: "203.0.113.10"}
	neu := core.Node{ID: "n_new", Name: "hk-1", Ingress: true}
	m := meshMove{mc: panelmove.MeshControl{URL: "https://mesh.example.com:8085", LoginServer: "https://mesh.example.com", Passthrough: true}, publicHost: "mesh.example.com",
		prepared: true, carried: true, control: &neu, nodes: []core.Node{old, neu},
		lookup: func(string) meshAnswer { return meshAnswer{Addrs: []netip.Addr{netip.MustParseAddr("203.0.113.10")}} }}
	notes := strings.Join(m.afterMove(), "\n")
	if strings.Contains(notes, "passes the name on") || !strings.Contains(notes, "nothing there passes it on") {
		t.Fatalf("notes for a control node the names cannot be passed on to:\n%s", notes)
	}
}

// "retire --undo" on a machine whose Headscale a move stopped: refused before anything is
// changed while it cannot be told whether the target runs its copy. The directory stays
// retired, so no panel serves from it next to one that may have taken over.
func TestRetireUndoChangesNothingWhileTheTargetsHeadscaleIsUnknown(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "berth.db"), nil, 0o600))
	must(t, os.MkdirAll(filepath.Join(dir, "panel-move"), 0o700))
	must(t, os.WriteFile(panelmove.HeadscaleFile(dir, "stopped"), []byte(`{"container":"berth-headscale","running":true,"restart":"unless-stopped"}`), 0o600))
	must(t, retireCommand([]string{"--data-dir", dir}, io.Discard))
	err := retireCommand([]string{"--undo", "--data-dir", dir}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--start-headscale") || !strings.Contains(err.Error(), "nothing was changed here") {
		t.Fatalf("undo without the operator's word: %v", err)
	}
	if r, _ := disaster.Retired(dir); r == nil {
		t.Fatal("a refused undo removed the retirement")
	}
	if _, err := os.Stat(panelmove.HeadscaleFile(dir, "stopped")); err != nil {
		t.Fatal("a refused undo removed the record of the stopped Headscale")
	}
}

// The move failed, and the operator started the old Headscale by hand before running
// "retire --undo". Nothing is to be started, so there is nothing to ask the target: asking
// would even mislead (the target's ingress may still pass the mesh's names on to this
// machine, and what answers there is this Headscale). The undo goes ahead and gives the
// container back the restart policy the stop cleared.
func TestRetireUndoGoesAheadWhenTheOldHeadscaleAlreadyRuns(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	panelDir := filepath.Join(base, "panel")
	must(t, os.MkdirAll(panelDir, 0o700))
	src, docker, _ := oldHeadscale(t, base, panelDir)
	_, err := src.image(ctx)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(panelDir, "panel-move.key"), panelmove.TokenKey("tok"), 0o600))
	must(t, os.WriteFile(panelmove.HeadscaleFile(panelDir, "probe"), []byte(`{"names":["mesh.example.com"],"addrs":["203.0.113.20"]}`), 0o600))
	must(t, src.stop(ctx))
	c := docker.containers["berth-headscale"]
	docker.mu.Lock()
	c.running = true // docker start berth-headscale, by hand: its restart policy is still "no"
	docker.mu.Unlock()
	asked := 0
	answers := func(context.Context, string, string) bool { asked++; return true } // what the target's ingress passes back here
	stopped, err := checkUndoHeadscale(ctx, panelDir, docker, false, answers)
	if !stopped || err != nil || asked != 0 {
		t.Fatalf("undo with the old Headscale running: stopped %v, %v, target asked %d times", stopped, err, asked)
	}
	must(t, restartStoppedHeadscale(ctx, panelDir, docker, io.Discard))
	if !docker.running("berth-headscale") || c.spec.Restart != "unless-stopped" || src.exists("stopped") || src.exists("final") {
		t.Fatalf("after the undo: running %v, restart %q, record %v, sealed copy %v", c.running, c.spec.Restart, src.exists("stopped"), src.exists("final"))
	}
	// The record of the stop was lost as well: the cleared policy alone says a move stopped
	// it, and it is put back as the move recorded it when it was prepared.
	must(t, src.stop(ctx))
	must(t, os.Remove(panelmove.HeadscaleFile(panelDir, "stopped")))
	docker.mu.Lock()
	c.running = true
	docker.mu.Unlock()
	if d, err := src.describe(ctx); err != nil || !d.Running || !d.StoppedByMove {
		t.Fatalf("describe a hand-started Headscale: %+v %v", d, err)
	}
	must(t, src.start(ctx))
	if !docker.running("berth-headscale") || c.spec.Restart != "unless-stopped" {
		t.Fatalf("after a start without the record: running %v, restart %q", c.running, c.spec.Restart)
	}
	if d, _ := src.describe(ctx); d.StoppedByMove {
		t.Fatal("still marked as stopped by a move")
	}
}

// slowResolver answers nothing until its context ends: port 53 is blocked.
type slowResolver struct {
	mu    sync.Mutex
	calls int
}

func (s *slowResolver) Resolve(ctx context.Context, _ string, _ string) (certs.DNSAnswer, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	<-ctx.Done()
	return certs.DNSAnswer{}, ctx.Err()
}

// With DNS unreachable the node page costs one budget for all names together, not one per
// name, and reading an answer never waits for the network at all: the switch reads answers
// while it holds the manager's lock.
func TestMeshNameLookupsShareOneBudgetAndNeverBlockAReader(t *testing.T) {
	res := &slowResolver{}
	cache := &dnsCache{resolve: res, budget: 300 * time.Millisecond, fresh: time.Hour}
	names := []string{"mesh.example.com", "derp.example.com", "login.example.com", "node.example.com"}
	// A reader before anything was looked up: an answer at once, which says so.
	start := time.Now()
	if got := cache.lookup("mesh.example.com"); got.Unknown == "" || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("a first read took %s and said %+v", time.Since(start), got)
	}
	start = time.Now()
	cache.prefetch(context.Background(), names)
	if took := time.Since(start); took > 900*time.Millisecond {
		t.Fatalf("looking up %d names took %s: one budget each, not one together", len(names), took)
	}
	time.Sleep(400 * time.Millisecond) // the lookups ended at their budget
	for _, n := range names {
		start = time.Now()
		got := cache.lookup(n)
		if time.Since(start) > 50*time.Millisecond || !strings.Contains(got.Unknown, "lookup failed") {
			t.Fatalf("%s: read took %s and said %+v", n, time.Since(start), got)
		}
	}
	// An answer that is due again is given as it is, and asked again behind the reader.
	cache.fresh = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	res.mu.Lock()
	before := res.calls
	res.mu.Unlock()
	start = time.Now()
	if got := cache.lookup("mesh.example.com"); time.Since(start) > 50*time.Millisecond || got.Unknown == "" {
		t.Fatalf("a read of an old answer took %s: %+v", time.Since(start), got)
	}
	time.Sleep(50 * time.Millisecond)
	res.mu.Lock()
	after := res.calls
	res.mu.Unlock()
	if after == before {
		t.Fatal("an old answer was never asked again")
	}
	// The names a move looks up: the mesh's and the nodes' public addresses that are names.
	var c config
	c.multi.headscaleURL, c.multi.loginServer, c.edge.headscaleHost, c.edge.derpHost = "https://mesh.example.com:8085", "https://login.example.com", "mesh.example.com", "derp.example.com"
	hosts := meshLookupHosts(c, []core.Node{{PublicAddress: "node.example.com"}, {PublicAddress: "203.0.113.9"}})
	slices.Sort(hosts)
	if !slices.Equal(hosts, []string{"derp.example.com", "login.example.com", "mesh.example.com", "node.example.com"}) {
		t.Fatalf("names looked up: %v", hosts)
	}
}

// A move that is cancelled, before or after the switch, leaves no image behind on the
// target: the name the move-in gave it goes, and the image with it unless something else on
// the node uses it.
func TestCancelledMoveTakesItsImageNameAway(t *testing.T) {
	ctx := context.Background()
	_, base, token, info, roots := headscaleMoveSource(t, panelmove.PhasePrepared)
	b := &panelmove.Bundle{MoveID: "pmv_1", Headscale: info, Args: []string{"--headscale-url", "http://127.0.0.1:8085"}}
	bearer := panelmove.TokenBearer(token)
	name := panelmove.HeadscaleImageRepo + ":pmv_1"
	// Cancelled before the switch: only the image was loaded.
	docker := newFakeDocker()
	a := headscaleTarget(t, base, token, docker)
	must(t, a.prepareHeadscale(ctx, b, bearer))
	if docker.tags[name] != "sha256:headscale" {
		t.Fatalf("names after the preparation: %v", docker.tags)
	}
	if rec := readHeadscaleRecord(a.statusFile); rec == nil || rec.ImageName != name || rec.Wrote {
		t.Fatalf("record after the preparation: %+v", rec)
	}
	// A directory at one of Headscale's paths that appeared since is not this move's.
	foreign := filepath.Join(a.root, roots[1], "db.sqlite")
	must(t, os.MkdirAll(filepath.Dir(foreign), 0o700))
	must(t, os.WriteFile(foreign, []byte("someone else's"), 0o600))
	must(t, undoHeadscale(ctx, a.statusFile, a.root, docker))
	if _, ok := docker.tags[name]; ok {
		t.Fatalf("the image's name is still there: %v", docker.tags)
	}
	if ok, _ := docker.HasImage(ctx, "sha256:headscale"); ok {
		t.Fatal("the image this move loaded is still on the node")
	}
	if got, _ := os.ReadFile(foreign); string(got) != "someone else's" {
		t.Fatal("a directory the move-in never wrote was removed")
	}
	if readHeadscaleRecord(a.statusFile) != nil {
		t.Fatal("the record is still there")
	}
	// Something else on the node runs from the same image: only the name goes.
	docker = newFakeDocker()
	a = headscaleTarget(t, base, token, docker)
	must(t, a.prepareHeadscale(ctx, b, bearer))
	docker.containers["another-headscale"] = &fakeContainer{running: true, spec: panelmove.HeadscaleSpec{ImageID: "sha256:headscale"}}
	must(t, undoHeadscale(ctx, a.statusFile, a.root, docker))
	if ok, _ := docker.HasImage(ctx, "sha256:headscale"); !ok || len(docker.tags) != 0 {
		t.Fatalf("an image another container uses: there %v, names %v", ok, docker.tags)
	}
}

// One resolver still has the old machine, the others the new one (joined by ResolveEvery).
func TestMeshNameStaysWithTheOldMachineWhileOneResolverStillSaysSo(t *testing.T) {
	old := core.Node{ID: "n_old", Name: "tokyo-1", Ingress: true, PublicIP: "203.0.113.10"}
	neu := core.Node{ID: "n_new", Name: "osaka-1", Ingress: true, PublicIP: "203.0.113.20"}
	guide := panelmove.MeshControl{URL: "https://mesh.example.com", LoginServer: "https://mesh.example.com", Passthrough: true, TLSBackend: "127.0.0.1:8443"}
	lookup := func(string) meshAnswer {
		return meshAnswer{Addrs: []netip.Addr{netip.MustParseAddr("203.0.113.20"), netip.MustParseAddr("203.0.113.10")}}
	}
	after := meshMove{mc: guide, container: "berth-headscale", publicHost: "mesh.example.com",
		prepared: true, carried: true, control: &neu, nodes: []core.Node{old, neu}, lookup: lookup}
	w := after.afterMove()
	t.Logf("afterMove notes: %q", w)
	if !strings.Contains(strings.Join(w, "\n"), "tokyo-1") {
		t.Fatalf("old machine not listed although one resolver still answers with it: %q", w)
	}
}
