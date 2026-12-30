package headscale

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
)

const (
	testDomain = "mesh.example.com"
	testKey    = "privkey:77076d0a7318a57d3c16c17251b26645baf9d0a1c5e3e2ba6e8a3b0f4c1c9e55"
)

func oldImage() string { return core.HeadscaleImageIDs("0.29.6")[0] }

var errPower = errors.New("power loss")

// world is a machine with Docker and one Headscale per running container. A started one works
// on the files its container mounts, as the real one does.
type world struct {
	t      *testing.T
	root   string
	h      *Helper
	now    time.Time
	list   []*container.InspectResponse
	images map[string]*Image
	seq    int
	served map[string]*x509.Certificate // by container id: read at the start
	calls  []string

	// Faults.
	dieAt     int // the call after which the machine is gone (0: never)
	dead      bool
	lastWords []byte // the journal when it went
	fileOps   []string
	onFileOp  func(n int) error // the n-th file operation of a restore
	awayAt    string            // Docker goes away with the first call that starts so, for awayFor
	awayFor   time.Duration
	awayUntil time.Time
	litter    bool   // the newest version leaves journals next to the database
	nodes     uint64 // registered
	failOn    func(call string) error
	broken    map[string]bool     // versions that exit at the start
	exit      int                 // the code broken versions exit with; default 1
	refusesDB map[string]bool     // versions that exit once a newer one wrote the database
	offline   map[string][]uint64 // nodes that stay away from a version
	pulls     int
	trialExit int
}

// die is the power loss: what is written from now on did not happen.
func (w *world) die() error {
	if !w.dead {
		w.dead = true
		w.lastWords, _ = os.ReadFile(filepath.Join(w.h.Dir, "op.json"))
	}
	return errPower
}

// down is why Docker does not answer. After an outage it comes back as after its own restart.
func (w *world) down() error {
	if w.dead || (w.dieAt > 0 && len(w.calls) >= w.dieAt) {
		return w.die()
	}
	if !w.awayUntil.IsZero() {
		if w.now.Before(w.awayUntil) {
			return errors.New("cannot connect to the Docker daemon")
		}
		w.awayUntil = time.Time{}
		w.restartAll()
	}
	return nil
}

func (w *world) call(format string, a ...any) error {
	c := fmt.Sprintf(format, a...)
	if w.awayAt != "" && strings.HasPrefix(c, w.awayAt) {
		w.awayAt, w.awayUntil = "", w.now.Add(w.awayFor)
	}
	if err := w.down(); err != nil {
		w.calls = append(w.calls, c)
		return err
	}
	w.calls = append(w.calls, c)
	if w.failOn != nil {
		return w.failOn(c)
	}
	return nil
}

func (w *world) find(ref string) *container.InspectResponse {
	for _, c := range w.list {
		if c.ID == ref || c.Name == "/"+ref {
			return c
		}
	}
	return nil
}

func (w *world) Inspect(_ context.Context, ref string) (*container.InspectResponse, error) {
	if err := w.down(); err != nil {
		return nil, err
	}
	c := w.find(ref)
	if c == nil {
		return nil, ErrNoContainer
	}
	cp := *c
	st, hc, cc := *c.State, *c.HostConfig, *c.Config
	cp.State, cp.HostConfig, cp.Config = &st, &hc, &cc
	return &cp, nil
}

func (w *world) Create(_ context.Context, o client.ContainerCreateOptions) (string, error) {
	if err := w.call("create %s", o.Name); err != nil {
		return "", err
	}
	if w.find(o.Name) != nil {
		return "", errors.New("name in use")
	}
	img := w.images[o.Config.Image]
	if img == nil {
		return "", errors.New("no such image " + o.Config.Image)
	}
	w.seq++
	cfg, host := *o.Config, *o.HostConfig
	if cfg.Entrypoint == nil {
		cfg.Entrypoint = img.Entrypoint
	}
	for _, e := range img.Env {
		if !slices.Contains(cfg.Env, e) {
			cfg.Env = append(slices.Clone(cfg.Env), e)
		}
	}
	c := &container.InspectResponse{ID: fmt.Sprintf("%064d", w.seq), Name: "/" + o.Name, Image: img.ID, Config: &cfg, HostConfig: &host,
		State: &container.State{FinishedAt: "0001-01-01T00:00:00Z"}}
	for _, b := range host.Binds {
		p := strings.Split(b, ":")
		c.Mounts = append(c.Mounts, container.MountPoint{Type: mount.TypeBind, Source: p[0], Destination: p[1], RW: len(p) < 3})
	}
	w.list = append(w.list, c)
	return c.ID, nil
}

func (w *world) version(c *container.InspectResponse) string {
	v, _ := core.KnownHeadscale(c.Image)
	return v
}

func (w *world) src(c *container.InspectResponse, target string) string {
	for _, m := range c.Mounts {
		if m.Destination == target {
			return m.Source
		}
	}
	return ""
}

func (w *world) dbFile(c *container.InspectResponse) string {
	return filepath.Join(w.src(c, "/var/lib/headscale"), "db.sqlite")
}

func (w *world) Start(_ context.Context, ref string) error {
	if err := w.call("start %s", w.nameOf(ref)); err != nil {
		return err
	}
	c := w.find(ref)
	if c == nil {
		return ErrNoContainer
	}
	w.boot(c)
	return nil
}

func (w *world) nameOf(ref string) string {
	if c := w.find(ref); c != nil {
		return strings.TrimPrefix(c.Name, "/") + "(" + w.version(c) + ")"
	}
	return ref
}

func (w *world) boot(c *container.InspectResponse) {
	if c.State.Running {
		return
	}
	v := w.version(c)
	if slices.Contains(c.Config.Cmd, "configtest") {
		if _, err := os.Stat(w.dbFile(c)); err != nil {
			w.t.Errorf("the trial has no database: %v", err)
		}
		if c.HostConfig.NetworkMode != "none" || len(c.HostConfig.PortBindings) != 0 {
			w.t.Errorf("the trial has a network: %+v", c.HostConfig)
		}
		if w.src(c, "/var/lib/headscale") == filepath.Join(w.root, "lib") {
			w.t.Error("the trial works on the real data")
		}
		c.State.ExitCode = w.trialExit
		return
	}
	for _, o := range w.list {
		if o != c && o.State.Running {
			w.t.Errorf("two Headscales run on one database: %s and %s", o.Name, c.Name)
		}
	}
	data, _ := os.ReadFile(w.dbFile(c))
	if w.broken[v] || (w.refusesDB[v] && strings.Contains(string(data), "written by a newer one")) {
		c.State.ExitCode, c.State.FinishedAt = max(w.exit, 1), w.now.Format(time.RFC3339Nano)
		return
	}
	if v == core.HeadscaleVersion {
		db, err := sql.Open("sqlite", w.dbFile(c))
		must(w.t, err)
		_, err = db.Exec("CREATE TABLE IF NOT EXISTS n (v TEXT); INSERT INTO n VALUES ('written by a newer one')")
		must(w.t, err)
		must(w.t, db.Close())
		for _, suffix := range dbSuffixes[1:] {
			if w.litter {
				must(w.t, os.WriteFile(w.dbFile(c)+suffix, []byte("the newer version's"), 0o600))
			}
		}
	}
	for _, name := range []string{"noise_private.key", "derp_server_private.key"} {
		key := filepath.Join(w.src(c, "/var/lib/headscale"), name)
		if _, err := os.Stat(key); err != nil {
			must(w.t, os.WriteFile(key, []byte(testKey), 0o600))
		}
	}
	crt, err := os.ReadFile(filepath.Join(w.src(c, "/etc/headscale"), "tls.crt"))
	must(w.t, err)
	w.served[c.ID], err = parseLeaf(crt)
	must(w.t, err)
	c.State.Running = true
}

func (w *world) Stop(_ context.Context, ref string) error {
	if err := w.call("stop %s", w.nameOf(ref)); err != nil {
		return err
	}
	if c := w.find(ref); c != nil && c.State.Running {
		c.State.Running, c.State.FinishedAt = false, w.now.Format(time.RFC3339Nano)
	}
	return nil
}

func (w *world) SetRestart(_ context.Context, ref string, p container.RestartPolicy) error {
	if err := w.call("restart-policy %s %s", w.nameOf(ref), p.Name); err != nil {
		return err
	}
	w.find(ref).HostConfig.RestartPolicy = p
	return nil
}

func (w *world) Rename(_ context.Context, ref, name string) error {
	if err := w.call("rename %s %s", w.nameOf(ref), name); err != nil {
		return err
	}
	if w.find(name) != nil {
		return errors.New("name in use")
	}
	w.find(ref).Name = "/" + name
	return nil
}

func (w *world) Remove(_ context.Context, ref string) error {
	if w.find(ref) == nil {
		return w.down()
	}
	if err := w.call("remove %s", w.nameOf(ref)); err != nil {
		return err
	}
	w.list = slices.DeleteFunc(w.list, func(c *container.InspectResponse) bool { return c.ID == ref || c.Name == "/"+ref })
	return nil
}

func (w *world) Wait(_ context.Context, ref string) (int, error) {
	return w.find(ref).State.ExitCode, nil
}

func (w *world) Logs(context.Context, string) string { return "the last log line" }

func (w *world) Exec(_ context.Context, ref string, argv []string) ([]byte, string, int, error) {
	if err := w.down(); err != nil {
		return nil, "", 0, err
	}
	c := w.find(ref)
	if c == nil || !c.State.Running {
		return nil, "", 0, errors.New("the container is not running")
	}
	if slices.Contains(argv, "apikeys") {
		return []byte("hskey-api-abc-secret\n"), "", 0, nil
	}
	type node struct {
		ID     uint64   `json:"id"`
		Name   string   `json:"name"`
		Given  string   `json:"given_name"`
		IPs    []string `json:"ip_addresses"`
		Online bool     `json:"online"`
	}
	var ns []node
	for i := uint64(1); i <= w.nodes; i++ {
		ns = append(ns, node{ID: i, Given: fmt.Sprintf("node-%d", i), IPs: []string{fmt.Sprintf("100.64.0.%d", i)}, Online: !slices.Contains(w.offline[w.version(c)], i)})
	}
	b, _ := json.Marshal(ns)
	return b, "", 0, nil
}

func (w *world) Image(_ context.Context, ref string) (*Image, error) { return w.images[ref], nil }

func (w *world) Pull(_ context.Context, ref string) error {
	if err := w.call("pull"); err != nil {
		return err
	}
	w.pulls++
	img := *w.images[oldImage()]
	img.ID = core.HeadscaleImageIDs(core.HeadscaleVersion)[0]
	w.images[ref], w.images[img.ID] = &img, &img
	return nil
}

func (w *world) RootDir(context.Context) (string, error) { return w.root, nil }

func (w *world) probe(_ context.Context, ep Endpoint) (Answer, error) {
	if err := w.down(); err != nil {
		return Answer{}, err
	}
	for _, c := range w.list {
		if !c.State.Running {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(w.src(c, "/var/lib/headscale"), "noise_private.key"))
		if err != nil {
			return Answer{}, err
		}
		pub, err := noisePublicKey(raw)
		must(w.t, err)
		return Answer{Healthy: true, Version: "v" + w.version(c) + "+dirty", PublicKey: pub, Leaf: w.served[c.ID]}, nil
	}
	return Answer{}, errors.New("connection refused")
}

// reboot is what Docker does when the machine comes back.
func (w *world) reboot() {
	w.dieAt, w.dead = 0, false
	if w.lastWords != nil {
		must(w.t, os.WriteFile(filepath.Join(w.h.Dir, "op.json"), w.lastWords, 0o600))
	}
	w.restartAll()
}

func (w *world) restartAll() {
	for _, c := range w.list {
		if c.State.Running {
			c.State.Running, c.State.ExitCode = false, 0
		}
	}
	for _, c := range w.list {
		if p := c.HostConfig.RestartPolicy.Name; p == "unless-stopped" || p == "always" {
			w.boot(c)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testCert(t *testing.T, host string, until time.Time) (certPEM, keyPEM string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<60))
	tpl := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: host}, DNSNames: []string{host}, NotBefore: until.Add(-90 * 24 * time.Hour), NotAfter: until}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	must(t, err)
	kd, err := x509.MarshalPKCS8PrivateKey(k)
	must(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))
}

func bareWorld(t *testing.T) *world {
	t.Helper()
	root := filepath.Join(t.TempDir(), "with a space")
	must(t, os.Mkdir(root, 0o755))
	w := &world{t: t, root: root, nodes: 4, now: time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC), images: map[string]*Image{}, served: map[string]*x509.Certificate{},
		broken: map[string]bool{}, refusesDB: map[string]bool{}, offline: map[string][]uint64{}}
	w.images[oldImage()] = &Image{ID: oldImage(), Entrypoint: []string{"/ko-app/headscale"}, WorkingDir: "/", User: "0", Env: []string{"PATH=/usr/bin", "KO_DATA_PATH=/var/run/ko"}}
	w.h = &Helper{Docker: w, Container: "berth-headscale", Dir: filepath.Join(root, "ops"), Backups: filepath.Join(root, "backups"),
		ConfigDir: filepath.Join(root, "etc"), DataDir: filepath.Join(root, "lib"), Probe: w.probe,
		LocalAddrs: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("100.64.0.1")}, nil },
		Now:        func() time.Time { return w.now },
		Sleep:      func(_ context.Context, d time.Duration) error { w.now = w.now.Add(d); return nil },
		FreeBytes:  func(string) (int64, error) { return 10 << 30, nil },
		fault: func(op string) error {
			w.fileOps = append(w.fileOps, op)
			if w.onFileOp != nil {
				return w.onFileOp(len(w.fileOps))
			}
			return nil
		}}
	return w
}

// newWorld has a Headscale 0.29.6 set up as the deployment guide says, long before Berth
// managed any.
func newWorld(t *testing.T) *world {
	t.Helper()
	w := bareWorld(t)
	for _, d := range []string{w.h.ConfigDir, w.h.DataDir} {
		must(t, os.Mkdir(d, 0o700))
	}
	crt, key := testCert(t, testDomain, w.now.Add(60*24*time.Hour))
	for p, data := range map[string]string{"etc/config.yaml": fmt.Sprintf(configYAML, testDomain), "etc/tls.crt": crt, "etc/tls.key": key, "lib/noise_private.key": testKey, "lib/derp_server_private.key": testKey} {
		must(t, os.WriteFile(filepath.Join(w.root, p), []byte(data), 0o600))
	}
	db, err := sql.Open("sqlite", filepath.Join(w.root, "lib/db.sqlite"))
	must(t, err)
	_, err = db.Exec("CREATE TABLE nodes (id INTEGER); INSERT INTO nodes VALUES (1),(2),(3),(4)")
	must(t, err)
	must(t, db.Close())
	port := network.MustParsePort
	id, err := w.Create(context.Background(), client.ContainerCreateOptions{Name: "berth-headscale",
		Config: &container.Config{Image: oldImage(), Cmd: []string{"serve"}, Env: []string{"TZ=UTC"}, User: "0", WorkingDir: "/"},
		HostConfig: &container.HostConfig{ReadonlyRootfs: true, Tmpfs: map[string]string{"/var/run/headscale": ""}, NetworkMode: "bridge",
			RestartPolicy: container.RestartPolicy{Name: "unless-stopped"},
			Binds:         []string{w.h.ConfigDir + ":/etc/headscale:ro", w.h.DataDir + ":/var/lib/headscale"},
			PortBindings:  network.PortMap{port("8085/tcp"): {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: "8085"}}, port("3478/udp"): {{HostPort: "3478"}}}}})
	must(t, err)
	must(t, w.Start(context.Background(), id))
	w.calls = nil
	return w
}

func (w *world) fingerprint() string {
	w.t.Helper()
	d, err := w.h.Describe(context.Background())
	must(w.t, err)
	if !d.Found || len(d.Problems) != 0 {
		w.t.Fatalf("describe: %+v", d)
	}
	return d.Fingerprint
}

// expect is the state every operation must end in: one Headscale under its name, running,
// with its restart policy, its key and its nodes.
func (w *world) expect(version string) {
	w.t.Helper()
	c := w.find("berth-headscale")
	if c == nil {
		w.t.Fatalf("no Headscale; calls %q", w.calls)
	}
	if !c.State.Running || w.version(c) != version || c.HostConfig.RestartPolicy.Name != "unless-stopped" {
		w.t.Fatalf("Headscale %s, running %v, restart %q; want %s; calls %q", w.version(c), c.State.Running, c.HostConfig.RestartPolicy.Name, version, w.calls)
	}
	key, err := os.ReadFile(filepath.Join(w.root, "lib/noise_private.key"))
	if err != nil || string(key) != testKey {
		w.t.Fatalf("the noise key changed: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(w.root, "lib/db.sqlite"))
	must(w.t, err)
	defer db.Close()
	var n int
	must(w.t, db.QueryRow("SELECT count(*) FROM nodes").Scan(&n))
	if n != 4 {
		w.t.Fatalf("%d nodes in the database", n)
	}
	for _, c := range w.list {
		if c.Name != "/berth-headscale" && (c.State.Running || c.HostConfig.RestartPolicy.Name == "unless-stopped") {
			w.t.Fatalf("%s runs or would after a reboot", c.Name)
		}
		if strings.HasSuffix(c.Name, "-trial") || strings.HasSuffix(c.Name, "-swap") {
			w.t.Fatalf("%s was left behind", c.Name)
		}
	}
}
