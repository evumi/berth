package panelmove

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Runtime is how the running old panel was started: what the target needs to run the same
// panel. It comes from the process itself (its arguments and environment), so it is what the
// panel really runs with, whatever files those came from.
type Runtime struct {
	Version, Arch string
	Exe           string   // os.Executable()
	User          string   // the user the panel runs as
	DataDir       string   // --data-dir
	Args          []string // os.Args[1:]
	Environ       []string // os.Environ()
	// AgentBinDir is where the panel serves agents from (/downloads/, agent upgrades).
	AgentBinDir string
}

// Bundle is the old panel's configuration for the target: arguments, BERTH_* environment and
// the files they name outside the data directory (key files under /etc/berth). It is sealed
// with a key derived from the snapshots' key; the data itself travels in the snapshots.
type Bundle struct {
	// MoveID names the move: the target marks what it restores with it, so a data directory
	// left by an earlier panel on that machine is never taken for this move's.
	MoveID  string            `json:"move_id"`
	Version string            `json:"version"`
	Arch    string            `json:"arch"`
	User    string            `json:"user"`
	DataDir string            `json:"data_dir"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	Files   []BundleFile      `json:"files"`
	// The target as the old panel knows it: the address the other nodes reach it at, its
	// public address, and the agent endpoint the nodes were told.
	TargetMeshIP   string `json:"target_mesh_ip"`
	TargetPublicIP string `json:"target_public_ip"`
	GRPCEndpoint   string `json:"grpc_endpoint"`
	// Registry is the old panel's image registry (nil: it runs none): the target copies its
	// images into its own, which takes the same credential (it is in the snapshots, sealed).
	Registry *RegistryInfo `json:"registry,omitempty"`
	// Headscale is the Headscale that moves with the panel (nil: it stays where it is, or
	// there is none): the target runs the same container from the old one's image and data.
	Headscale *HeadscaleInfo `json:"headscale,omitempty"`
	// AgentBinaries are the agents the old panel serves (file name -> SHA-256): they are not
	// in the snapshots, so the target downloads them from the old panel and checks them, or
	// node installs and agent upgrades on the new panel find nothing to serve.
	AgentBinaries map[string]string `json:"agent_binaries,omitempty"`
}

// AgentBinDirFor is where the panel on the target serves agents from: its --agent-binaries,
// moved under the target's data directory like every path there, else the default.
func (b *Bundle) AgentBinDirFor(dataDir string) string {
	if args, err := b.TargetArgs(dataDir); err == nil {
		if v, ok := flagValue(args, "agent-binaries"); ok && v != "" {
			return v
		}
	}
	return filepath.Join(dataDir, "agent-binaries")
}

// BundleFile is one file an argument or environment value names.
type BundleFile struct {
	Path string `json:"path"`
	Mode uint32 `json:"mode"`
	Data []byte `json:"data"`
}

const maxBundleFile = 1 << 20

// bundle collects the runtime's configuration. Files inside the data directory are left out
// (the snapshot carries what a panel needs of it); anything else an argument or a BERTH_*
// value names as an absolute path to a small regular file is included.
func (rt *Runtime) bundle(sc *sidecar) (*Bundle, error) {
	b := &Bundle{MoveID: sc.ID, Version: rt.Version, Arch: rt.Arch, User: rt.User, DataDir: rt.DataDir, Args: slices.Clone(rt.Args), Env: map[string]string{},
		TargetMeshIP: sc.TargetMeshIP, TargetPublicIP: sc.TargetPublicIP, GRPCEndpoint: sc.GRPCEndpoint}
	var values []string
	for _, a := range rt.Args {
		if _, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(a, "-") {
			a = v
		}
		values = append(values, a)
	}
	for _, kv := range rt.Environ {
		k, v, _ := strings.Cut(kv, "=")
		// The service's own settings; never the unit's PATH, HOME or systemd variables.
		if !strings.HasPrefix(k, "BERTH_") || k == "BERTH_PANEL_ARGS" || k == "BERTH_PANEL_EXTRA_ARGS" || k == "BERTH_STANDBY" {
			continue
		}
		b.Env[k] = v
		values = append(values, v)
	}
	seen := map[string]bool{}
	for _, v := range values {
		if !filepath.IsAbs(v) || seen[v] || v == rt.Exe || rt.DataDir != "" && (v == rt.DataDir || strings.HasPrefix(v, rt.DataDir+"/")) {
			continue
		}
		seen[v] = true
		st, err := os.Stat(v) // a key file is often a symlink
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		if st.Size() > maxBundleFile {
			return nil, fmt.Errorf("%s is too large to send to the target (%d bytes); the panel's configuration names it", v, st.Size())
		}
		data, err := os.ReadFile(v)
		if err != nil {
			return nil, fmt.Errorf("read %s for the target: %w", v, err)
		}
		b.Files = append(b.Files, BundleFile{Path: v, Mode: uint32(st.Mode().Perm()), Data: data})
	}
	if rt.AgentBinDir != "" {
		ents, _ := os.ReadDir(rt.AgentBinDir)
		for _, e := range ents {
			isNodeBin := strings.HasPrefix(e.Name(), "berth-agent-linux-") || strings.HasPrefix(e.Name(), "berth-builder-linux-")
			if !e.Type().IsRegular() || !isNodeBin || strings.Contains(e.Name(), ".") {
				continue
			}
			f, err := os.Open(filepath.Join(rt.AgentBinDir, e.Name()))
			if err != nil {
				continue
			}
			h := sha256.New()
			_, err = io.Copy(h, f)
			f.Close()
			if err == nil {
				if b.AgentBinaries == nil {
					b.AgentBinaries = map[string]string{}
				}
				b.AgentBinaries[e.Name()] = hex.EncodeToString(h.Sum(nil))
			}
		}
	}
	return b, nil
}

func bundleKey(snapshotKey []byte) []byte {
	sum := sha256.Sum256(append([]byte("berth-panel-move-config\n"), snapshotKey...))
	return sum[:]
}

// sealBundle encrypts the bundle (AES-256-GCM, nonce first) under the snapshots' key.
func sealBundle(b *Bundle, snapshotKey []byte) ([]byte, error) {
	plain, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	aead, err := bundleAEAD(snapshotKey)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plain, []byte("berth-panel-move-config")), nil
}

// ValidAgentBinaryName reports whether name is an allowlisted node binary file name served
// under /downloads/ (no path separators, dots, or traversal).
func ValidAgentBinaryName(name string) bool {
	switch name {
	case "berth-agent-linux-amd64", "berth-agent-linux-arm64",
		"berth-builder-linux-amd64", "berth-builder-linux-arm64":
		return true
	default:
		return false
	}
}

// OpenBundle decrypts what the old panel served, with the key the token gives.
func OpenBundle(sealed, snapshotKey []byte) (*Bundle, error) {
	aead, err := bundleAEAD(snapshotKey)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize() {
		return nil, errors.New("the panel configuration is truncated")
	}
	plain, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte("berth-panel-move-config"))
	if err != nil {
		return nil, errors.New("the panel configuration does not decrypt with this token")
	}
	var b Bundle
	if err := json.Unmarshal(plain, &b); err != nil {
		return nil, err
	}
	for name := range b.AgentBinaries {
		if !ValidAgentBinaryName(name) {
			return nil, fmt.Errorf("invalid agent binary name %q in panel bundle", name)
		}
	}
	return &b, nil
}

func bundleAEAD(snapshotKey []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(bundleKey(snapshotKey))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// TargetArgs is the old panel's argument list as the target runs it: its own data directory
// and addresses instead of the old machine's, everything else as it was.
func (b *Bundle) TargetArgs(dataDir string) ([]string, error) {
	args := slices.Clone(b.Args)
	for _, a := range args {
		if strings.ContainsAny(a, " \t\n\"'\\$") {
			return nil, fmt.Errorf("panel argument %q cannot be written to the service's environment file; configure the target by hand (docs/RECOVERY.md)", a)
		}
	}
	// Paths under the old data directory follow the new one (--agent-binaries).
	for i, a := range args {
		name, v, inline := strings.Cut(a, "=")
		if !inline {
			v, name = a, ""
		}
		if b.DataDir != "" && strings.HasPrefix(v, b.DataDir+"/") {
			v = dataDir + strings.TrimPrefix(v, b.DataDir)
			if inline {
				args[i] = name + "=" + v
			} else {
				args[i] = v
			}
		}
	}
	args = setFlag(args, "data-dir", dataDir)
	if b.GRPCEndpoint != "" {
		args = setFlag(args, "advertise-grpc", b.GRPCEndpoint)
	}
	if b.TargetPublicIP != "" {
		if _, ok := flagValue(args, "public-ip"); ok {
			args = setFlag(args, "public-ip", b.TargetPublicIP)
		}
	}
	// A Headscale that moves with the panel answers on the target where it answered on the
	// old machine: nothing changes. One that stays on the old machine: a panel that called it
	// on loopback calls it where the nodes log in; the nodes keep logging in there, so that
	// address is named too (it defaulted to the API address). The API key is in the
	// environment, sealed with the rest.
	if mc := b.MeshControl(); b.Headscale == nil && mc.Plan().Kind == MeshRemote {
		login := mc.LoginServer
		args = setFlag(args, "headscale-url", mc.Plan().URL)
		args = setFlag(args, "headscale-login-server", login)
	}
	// The registry is published on this machine's mesh address. Named, not left to be found:
	// the panel finds its mesh address through Headscale, which it may not reach from here.
	if addr := b.TargetRegistryAddr(); addr != "" {
		args = setFlag(args, "registry-addr", addr)
	}
	// A panel that listened on loopback was reached by its own machine's ingress only. The new
	// one is reached by the other nodes' relays, over the mesh. A specific address (a private
	// LAN's backend IP) is the old machine's own and cannot be bound on the target either:
	// only the wildcard stays.
	http, ok := flagValue(args, "http")
	if !ok {
		http = "127.0.0.1:7000"
	}
	if host, port, err := net.SplitHostPort(http); err == nil && b.TargetMeshIP != "" {
		if addr, err := netip.ParseAddr(host); err == nil && !addr.IsUnspecified() {
			args = setFlag(args, "http", net.JoinHostPort(b.TargetMeshIP, port))
		}
	}
	return args, nil
}

func flagName(arg string) (name string, inline bool) {
	if !strings.HasPrefix(arg, "-") {
		return "", false
	}
	n, _, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
	return n, inline
}

func flagValue(args []string, name string) (string, bool) {
	for i, a := range args {
		if n, inline := flagName(a); n == name {
			if inline {
				_, v, _ := strings.Cut(a, "=")
				return v, true
			}
			if i+1 < len(args) {
				return args[i+1], true
			}
		}
	}
	return "", false
}

// setFlag replaces the flag's value in either form ("--name v", "--name=v"), or appends it.
func setFlag(args []string, name, value string) []string {
	for i, a := range args {
		if n, inline := flagName(a); n == name {
			if inline {
				args[i] = "--" + name + "=" + value
			} else if i+1 < len(args) {
				args[i+1] = value
			} else {
				args = append(args, value)
			}
			return args
		}
	}
	return append(args, "--"+name, value)
}

// TargetRegistryAddr is where the target's registry answers: its mesh address with the old
// registry's port ("" without a registry or a mesh address).
func (b *Bundle) TargetRegistryAddr() string {
	if b.Registry == nil || b.TargetMeshIP == "" {
		return ""
	}
	_, port, err := net.SplitHostPort(b.Registry.Addr)
	if err != nil {
		return ""
	}
	return net.JoinHostPort(b.TargetMeshIP, port)
}
