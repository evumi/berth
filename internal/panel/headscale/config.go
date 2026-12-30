package headscale

import (
	"crypto/ecdh"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"

	"github.com/evumi/berth/internal/panel/panelmove"
)

func cleanAbs(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p && p != "/" }

// settings is what Berth reads of Headscale's own configuration. Paths are the container's.
type settings struct {
	ConfigPath string
	ServerURL  string
	ListenAddr string
	NoiseKey   string
	DERPKey    string // "": the embedded DERP is off
	Database   string // "sqlite", "postgres"
	DBPath     string
	PolicyMode string
	TLSCert    string
	TLSKey     string
	ACMEHost   string // Headscale gets its own certificate
}

// readSettings reads the configuration the container's Headscale starts with: the file its
// arguments, HEADSCALE_CONFIG or the default directory name, and HEADSCALE_… overrides.
func readSettings(spec panelmove.HeadscaleSpec) (settings, error) {
	env := map[string]string{}
	for _, e := range spec.Env {
		if k, v, ok := strings.Cut(e, "="); ok {
			env[k] = v
		}
	}
	s := settings{ConfigPath: configArg(slices.Concat(spec.Entrypoint, spec.Cmd))}
	if s.ConfigPath == "" {
		s.ConfigPath = env["HEADSCALE_CONFIG"]
	}
	var raw []byte
	var err error
	if s.ConfigPath != "" {
		raw, err = readMounted(spec, s.ConfigPath)
	} else {
		for _, name := range []string{"config.yaml", "config.yml"} {
			s.ConfigPath = "/etc/headscale/" + name
			if raw, err = readMounted(spec, s.ConfigPath); err == nil {
				break
			}
		}
	}
	if err != nil {
		return s, fmt.Errorf("its configuration %s cannot be read from the host: %w", s.ConfigPath, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		// The parser's message quotes the file, which may hold secrets.
		return s, fmt.Errorf("its configuration %s is not valid YAML", s.ConfigPath)
	}
	get := func(key string) string {
		if v, ok := env["HEADSCALE_"+strings.ToUpper(strings.ReplaceAll(key, ".", "_"))]; ok && v != "" {
			return v
		}
		var cur any = doc
		for part := range strings.SplitSeq(key, ".") {
			m, ok := cur.(map[string]any)
			if !ok {
				return ""
			}
			cur = m[part]
		}
		if cur == nil {
			return ""
		}
		return fmt.Sprint(cur)
	}
	file := func(key string) string {
		p := get(key)
		if p != "" && !path.IsAbs(p) {
			p = path.Join(path.Dir(s.ConfigPath), p) // as Headscale resolves it
		}
		return p
	}
	s.ServerURL, s.ListenAddr, s.PolicyMode = get("server_url"), get("listen_addr"), get("policy.mode")
	if s.PolicyMode == "" {
		s.PolicyMode = "file"
	}
	s.NoiseKey, s.TLSCert, s.TLSKey, s.ACMEHost = file("noise.private_key_path"), file("tls_cert_path"), file("tls_key_path"), get("tls_letsencrypt_hostname")
	if get("derp.server.enabled") == "true" {
		s.DERPKey = file("derp.server.private_key_path")
	}
	switch s.Database = get("database.type"); s.Database {
	case "sqlite3", "sqlite":
		s.Database, s.DBPath = "sqlite", file("database.sqlite.path")
	}
	return s, nil
}

func configArg(argv []string) string {
	for i, a := range argv {
		if v, ok := strings.CutPrefix(a, "--config="); ok {
			return v
		}
		if (a == "-c" || a == "--config") && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

// hostPath is where a path of the container lies on the host. single: the mount is that one
// file, so replacing the file on the host does not reach a running container.
func hostPath(spec panelmove.HeadscaleSpec, p string) (host string, single, ok bool) {
	p = path.Clean(p)
	best := -1
	for i, m := range spec.Mounts {
		t := path.Clean(m.Target)
		if (p == t || strings.HasPrefix(p, strings.TrimSuffix(t, "/")+"/")) && (best < 0 || len(t) > len(path.Clean(spec.Mounts[best].Target))) {
			best = i
		}
	}
	if best < 0 {
		return "", false, false
	}
	m := spec.Mounts[best]
	if p == path.Clean(m.Target) {
		return m.Source, true, true
	}
	return filepath.Join(m.Source, strings.TrimPrefix(p, path.Clean(m.Target))), false, true
}

const maxFile = 1 << 20

func readRegular(p string) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	return io.ReadAll(io.LimitReader(f, maxFile))
}

func readMounted(spec panelmove.HeadscaleSpec, p string) ([]byte, error) {
	host, _, ok := hostPath(spec, p)
	if !ok {
		return nil, fmt.Errorf("%s is not in a mounted directory", p)
	}
	return readRegular(host)
}

// noisePublicKey is the public half of the key file, as Headscale's /key gives it
// ("mkey:<hex>"). The private half goes nowhere.
func noisePublicKey(raw []byte) (string, error) {
	h, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "privkey:")
	b, err := hex.DecodeString(h)
	if !ok || err != nil {
		return "", errors.New("the noise key file is not a Headscale key")
	}
	k, err := ecdh.X25519().NewPrivateKey(b)
	if err != nil {
		return "", errors.New("the noise key file is not a Headscale key")
	}
	return "mkey:" + hex.EncodeToString(k.PublicKey().Bytes()), nil
}

// endpointOf is where this machine reaches the container's Headscale.
func endpointOf(spec panelmove.HeadscaleSpec, s settings) (Endpoint, error) {
	ep := Endpoint{Scheme: "http"}
	if s.TLSCert != "" || s.ACMEHost != "" {
		ep.Scheme = "https"
	}
	if u, err := url.Parse(s.ServerURL); err == nil {
		ep.ServerName = u.Hostname()
	}
	_, port, err := net.SplitHostPort(s.ListenAddr)
	if err != nil || port == "" {
		return ep, fmt.Errorf("its listen_addr %q has no port", s.ListenAddr)
	}
	if spec.Network == "host" {
		ep.Addr = net.JoinHostPort("127.0.0.1", port)
		return ep, nil
	}
	for _, p := range spec.Ports {
		if p.Container != port+"/tcp" {
			continue
		}
		host := p.HostIP
		if a, err := netip.ParseAddr(host); host == "" || (err == nil && a.IsUnspecified()) {
			host = "127.0.0.1"
		}
		ep.Addr = net.JoinHostPort(host, p.HostPort)
		return ep, nil
	}
	return ep, fmt.Errorf("its port %s is not published on this machine", port)
}
