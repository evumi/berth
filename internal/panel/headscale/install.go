package headscale

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/panelmove"
)

const (
	// Port and STUNPort are the host ports of a new Headscale, as in the deployment guide.
	Port     = "8085"
	STUNPort = "3478"

	keyValidity = 90 * 24 * time.Hour
)

var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidDomain reports whether d can be the mesh's public name.
func ValidDomain(d string) bool { return len(d) <= 253 && domainRe.MatchString(d) }

// configYAML is the deployment guide's configuration (docs/DEPLOYMENT.md 8.3; a test keeps
// them the same). The domain is validated, so it needs no quoting.
const configYAML = `server_url: https://%s
listen_addr: 0.0.0.0:8085
metrics_listen_addr: 127.0.0.1:9090
grpc_listen_addr: 127.0.0.1:50443
noise:
  private_key_path: /var/lib/headscale/noise_private.key
prefixes:
  v4: 100.64.0.0/10
  v6: fd7a:115c:a1e0::/48
  allocation: sequential
derp:
  server:
    enabled: true
    region_id: 999
    region_code: berth
    region_name: Berth
    stun_listen_addr: 0.0.0.0:3478
    private_key_path: /var/lib/headscale/derp_server_private.key
    automatically_add_embedded_derp_region: true
  urls: []
  paths: []
  auto_update_enabled: false
disable_check_updates: true
database:
  type: sqlite
  sqlite:
    path: /var/lib/headscale/db.sqlite
tls_cert_path: /etc/headscale/tls.crt
tls_key_path: /etc/headscale/tls.key
policy:
  mode: database
dns:
  magic_dns: false
  override_local_dns: false
  nameservers:
    global: []
unix_socket: /var/run/headscale/headscale.sock
unix_socket_permission: "0770"
log:
  level: info
logtail:
  enabled: false
`

func (h *Helper) newSpec(image string) panelmove.HeadscaleSpec {
	return panelmove.HeadscaleSpec{Image: image, Cmd: []string{"serve"}, ReadOnly: true, Network: "bridge", Restart: "unless-stopped", Managed: true,
		Tmpfs: map[string]string{"/var/run/headscale": ""},
		Mounts: []panelmove.HeadscaleMount{{Source: h.ConfigDir, Target: "/etc/headscale", ReadOnly: true},
			{Source: h.DataDir, Target: "/var/lib/headscale"}},
		Ports: []panelmove.HeadscalePort{{HostIP: "127.0.0.1", HostPort: Port, Container: "8085/tcp"}, {HostPort: STUNPort, Container: "3478/udp"}}}
}

// setupRecord is what an installation put on the machine, written before any of it: undoing
// removes exactly that.
type setupRecord struct {
	Container string   `json:"container"`
	Dirs      []string `json:"dirs"`
	// Making is about to be created: if it exists, it is ours only while it is empty.
	Making string `json:"making,omitempty"`
}

func (h *Helper) saveSetup(rec setupRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeFile(h.setupPath(), b, 0o600, -1, -1)
}

func (h *Helper) setupPath() string { return filepath.Join(h.Dir, "setup.json") }

// Install sets a new Headscale up the way the deployment guide does. It never touches one that
// is there.
func (h *Helper) Install(ctx context.Context, in Input) error {
	return h.run(ctx, KindInstall, in, func(o *op) error {
		o.j.To = core.HeadscaleVersion
		if err := o.step("prepare"); err != nil {
			return err
		}
		if !ValidDomain(in.Domain) {
			return errors.New("the mesh's domain is not a valid host name")
		}
		if _, err := checkPair([]byte(in.CertPEM), []byte(in.KeyPEM), in.Domain, o.Now()); err != nil {
			return err
		}
		if why := o.inTheWay(ctx); len(why) > 0 {
			return errors.New(why[0].Message)
		}
		if err := o.step("pull"); err != nil {
			return err
		}
		ref, err := o.target(ctx)
		if err != nil {
			return err
		}
		if err := o.step("install"); err != nil {
			return err
		}
		// Again: the download can take minutes.
		if why := o.inTheWay(ctx); len(why) > 0 {
			return errors.New(why[0].Message)
		}
		rec := setupRecord{Container: o.Container}
		if err := o.saveSetup(rec); err != nil {
			return err
		}
		if err := o.phase(phaseStopped); err != nil {
			return err
		}
		for _, dir := range []string{o.ConfigDir, o.DataDir} {
			if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
				return err
			}
			rec.Making = dir
			if err := o.saveSetup(rec); err != nil {
				return err
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				rec.Making = "" // someone else's
				return errors.Join(err, o.saveSetup(rec))
			}
			rec.Making, rec.Dirs = "", append(rec.Dirs, dir)
			if err := o.saveSetup(rec); err != nil {
				return err
			}
		}
		for name, f := range map[string]struct {
			data string
			mode os.FileMode
		}{"config.yaml": {fmt.Sprintf(configYAML, in.Domain), 0o644}, "tls.crt": {in.CertPEM, 0o644}, "tls.key": {in.KeyPEM, 0o600}} {
			if err := writeFile(filepath.Join(o.ConfigDir, name), []byte(f.data), f.mode, -1, -1); err != nil {
				return err
			}
		}
		opts, err := CreateOptions(o.Container, o.newSpec(ref), nil)
		if err != nil {
			return err
		}
		id, err := o.Docker.Create(ctx, opts)
		if err != nil {
			return fmt.Errorf("create container %s: %w", o.Container, err)
		}
		o.j.NewID = id
		if err := o.phase(phaseVerifying); err != nil {
			return err
		}
		if err := o.Docker.Start(ctx, id); err != nil {
			return fmt.Errorf("start Headscale: %w", err)
		}
		if err := o.step("verify"); err != nil {
			return err
		}
		o.j.Endpoint = Endpoint{Scheme: "https", Addr: net.JoinHostPort("127.0.0.1", Port), ServerName: in.Domain}
		o.j.CertFile = filepath.Join(o.ConfigDir, "tls.crt")
		if err := o.healthy(ctx, id, core.HeadscaleVersion, o.j.Endpoint); err != nil {
			return err
		}
		l, err := o.look(ctx, id)
		if err != nil {
			return err
		}
		if len(l.problems) > 0 {
			return errors.New(l.problems[0].Message)
		}
		o.j.After, o.j.PublicKey = l.fingerprint(), l.pubKey
		return o.phase(phaseCommitted)
	})
}

func (o *op) undoInstall(ctx context.Context) error { return o.Helper.removeSetup(ctx) }

// undoSetup gives up a set-up that ended before the panel used it.
func (h *Helper) undoSetup(ctx context.Context) error {
	if _, err := os.Lstat(h.setupPath()); os.IsNotExist(err) {
		return nil
	}
	others, on, err := (&op{Helper: h, j: &Journal{}}).registered(ctx)
	if err != nil {
		return fmt.Errorf("it cannot be told whether nodes already joined: %w", err)
	}
	if others > 0 || on > 0 {
		return errors.New("nodes already joined this Headscale; it is not removed")
	}
	return h.removeSetup(ctx)
}

// registered counts the nodes other than this machine, connected or not: right after a start
// none is connected yet, and all of them are lost with the database. on counts every connected
// one. A Headscale that does not run is asked through a copy of its database.
func (o *op) registered(ctx context.Context) (others, on int, err error) {
	c, err := o.Docker.Inspect(ctx, o.Container)
	if err != nil && !errors.Is(err, ErrNoContainer) {
		return 0, 0, err
	}
	var nodes []listedNode
	if err == nil && c.State != nil && c.State.Running && !c.State.Restarting {
		var l *look
		if l, err = o.look(ctx, o.Container); err == nil {
			nodes, err = o.list(ctx, c.ID, l)
		}
	} else {
		nodes, err = o.listStopped(ctx, filepath.Join(o.DataDir, "db.sqlite"))
	}
	if err != nil {
		return 0, 0, err
	}
	self := o.self()
	for _, n := range nodes {
		if n.Online {
			on++
		}
		if !slices.ContainsFunc(n.IPs, func(ip string) bool { return self[ip] }) {
			others++
		}
	}
	// This machine registers first; when its join failed it has no mesh address to know it by.
	if len(self) == 0 && others > 0 {
		others--
	}
	return others, on, nil
}

func (h *Helper) listStopped(ctx context.Context, database string) ([]listedNode, error) {
	if _, err := os.Lstat(database); os.IsNotExist(err) {
		return nil, nil
	}
	dir := filepath.Join(h.Dir, "nodes")
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	db := filepath.Join(dir, "db.sqlite")
	for _, suffix := range dbSuffixes {
		if err := copyFile(database+suffix, db+suffix); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	return readNodes(ctx, db)
}

func (h *Helper) removeSetup(ctx context.Context) error {
	raw, err := readRegular(h.setupPath())
	if os.IsNotExist(err) {
		return nil
	}
	var rec setupRecord
	if err != nil || json.Unmarshal(raw, &rec) != nil || rec.Container == "" {
		return final(errors.New("the record of the set-up is unreadable; nothing was removed"))
	}
	c, err := h.Docker.Inspect(ctx, rec.Container)
	switch {
	case errors.Is(err, ErrNoContainer):
	case err != nil:
		return err
	case c.Config == nil || c.Config.Labels[core.HeadscaleLabel] != core.HeadscaleLabelManaged:
		return final(fmt.Errorf("container %s is not the one the set-up created; nothing was removed", rec.Container))
	default:
		if err := h.Docker.Remove(ctx, c.ID); err != nil {
			return fmt.Errorf("remove container %s: %w", rec.Container, err)
		}
	}
	for _, dir := range rec.Dirs {
		// Only the directories this program creates, whatever the record says.
		if dir != h.ConfigDir && dir != h.DataDir {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if rec.Making == h.ConfigDir || rec.Making == h.DataDir {
		_ = os.Remove(rec.Making) // fails unless it is empty
	}
	return os.Remove(h.setupPath())
}

// Setup is the answer to preflight.
type Setup struct {
	Blocked   []Reason `json:"blocked"`
	Tailscale string   `json:"tailscale"` // the installed client's version ("": none)
}

// inTheWay is what on this machine a new Headscale would collide with.
func (h *Helper) inTheWay(ctx context.Context) []Reason {
	var out []Reason
	for _, name := range []string{h.Container, PreviousName(h.Container)} {
		if _, err := h.Docker.Inspect(ctx, name); err == nil {
			out = append(out, reason("container_exists", "A container named "+name+" already exists. If it is this platform's Headscale, configure the panel to use it instead of setting up a new one.", "container", name))
		} else if !errors.Is(err, ErrNoContainer) {
			out = append(out, reason("check_failed", "The check failed: "+err.Error()+".", "detail", err.Error()))
		}
	}
	for _, dir := range []string{h.ConfigDir, h.DataDir} {
		if _, err := os.Lstat(dir); err == nil {
			out = append(out, reason("directory_exists", dir+" already exists, perhaps an earlier Headscale's. Nothing is overwritten: move it away first.", "path", dir))
		} else if !os.IsNotExist(err) {
			out = append(out, reason("check_failed", "The check failed: "+err.Error()+".", "detail", err.Error()))
		}
	}
	if l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", Port)); err != nil {
		out = append(out, reason("port_in_use", "TCP port "+Port+" is in use on this machine.", "port", Port+"/tcp"))
	} else {
		l.Close()
	}
	if c, err := net.ListenPacket("udp", ":"+STUNPort); err != nil {
		out = append(out, reason("port_in_use", "UDP port "+STUNPort+" is in use on this machine.", "port", STUNPort+"/udp"))
	} else {
		c.Close()
	}
	return out
}

// Preflight checks whether this machine can get a new Headscale. It changes nothing.
func (h *Helper) Preflight(ctx context.Context) (*Setup, error) {
	if err := h.defaults(); err != nil {
		return nil, err
	}
	s := &Setup{Blocked: []Reason{}}
	s.Blocked = append(s.Blocked, h.inTheWay(ctx)...)
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		s.Blocked = append(s.Blocked, reason("no_tun", "/dev/net/tun is missing, so this machine cannot join a mesh."))
	}
	if as, err := h.LocalAddrs(); err == nil {
		if i := slices.IndexFunc(as, meshAddr); i >= 0 {
			s.Blocked = append(s.Blocked, reason("address_range_in_use", "This machine already has the address "+as[i].String()+" from the mesh's range ("+meshPrefix4.String()+"), from another VPN or another mesh.", "address", as[i].String()))
		}
	}
	if raw, err := os.ReadFile("/proc/net/route"); err == nil && routesInto(string(raw), meshPrefix4) {
		s.Blocked = append(s.Blocked, reason("address_range_in_use", "This machine has a route into the mesh's address range ("+meshPrefix4.String()+").", "address", meshPrefix4.String()))
	}
	if bin, err := exec.LookPath("tailscale"); err == nil {
		vctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(vctx, bin, "version").Output(); err == nil {
			s.Tailscale, _, _ = strings.Cut(strings.TrimSpace(string(out)), "\n")
		}
	}
	return s, nil
}

// routesInto reports whether /proc/net/route (little-endian hex) has a route, other than a
// default or wider one, that overlaps the prefix.
func routesInto(table string, p netip.Prefix) bool {
	for i, line := range strings.Split(table, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 8 {
			continue
		}
		dst, ok1 := hexAddr(f[1])
		mask, ok2 := hexAddr(f[7])
		if !ok1 || !ok2 {
			continue
		}
		bits := 0
		for _, b := range mask.As4() {
			for ; b&0x80 != 0; b <<= 1 {
				bits++
			}
		}
		if bits >= p.Bits() && p.Contains(dst) {
			return true
		}
	}
	return false
}

func hexAddr(s string) (netip.Addr, bool) {
	var v uint32
	if n, err := fmt.Sscanf(s, "%08X", &v); n != 1 || err != nil || len(s) != 8 {
		return netip.Addr{}, false
	}
	return netip.AddrFrom4([4]byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}), true
}

// Key is a new API key. It leaves this machine only over the agent's connection.
type Key struct {
	Key       string    `json:"key"`
	ExpiresAt time.Time `json:"expires_at"`
}

// APIKey has Headscale make an API key.
func (h *Helper) APIKey(ctx context.Context, in Input) (*Key, error) {
	if err := h.defaults(); err != nil {
		return nil, err
	}
	l, err := h.look(ctx, h.Container)
	if err != nil {
		return nil, err
	}
	if in.Fingerprint == "" || l.fingerprint() != in.Fingerprint {
		return nil, fmt.Errorf("container %s was changed outside Berth; nothing was touched", h.Container)
	}
	argv := []string{"headscale"}
	if c := configArg(slices.Concat(l.spec.Entrypoint, l.spec.Cmd)); c != "" {
		argv = append(argv, "--config", c)
	}
	ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	expires := h.Now().Add(keyValidity).UTC()
	out, stderr, exit, err := h.Docker.Exec(ectx, l.c.ID, append(argv, "apikeys", "create", "--expiration", fmt.Sprintf("%dh", int(keyValidity.Hours()))))
	if err != nil {
		return nil, err
	}
	if exit != 0 {
		return nil, fmt.Errorf("headscale apikeys create: exit code %d: %s", exit, stderr)
	}
	key := strings.TrimSpace(string(out))
	if key == "" || strings.ContainsAny(key, " \r\n\t") {
		return nil, errors.New("headscale apikeys create did not print a key")
	}
	return &Key{Key: key, ExpiresAt: expires}, nil
}
