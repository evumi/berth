package panelmove

import (
	"archive/tar"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Headscale, the mesh's control plane, moves with the panel when it runs next to it as the
// container the deployment guide describes: the old machine may be shut down after a move,
// and a mesh without its control plane takes no node back. What moves is the container's
// image, how it is run, and the host directories it mounts (configuration, TLS material,
// database, noise and DERP keys). Only one Headscale ever serves: the old one is stopped
// before its data is copied, and the new one starts from that copy.
//
// The work on the machines is done by the panel program as root ("berth-panel
// move-headscale" on the old machine, started by its agent; "move-in --auto" on the new one).
// This file holds what both sides and the panel share.

const (
	// DefaultHeadscaleContainer is the container's name in the deployment guide.
	DefaultHeadscaleContainer = "berth-headscale"
	// MaxHeadscaleData bounds the mounted directories: they are sealed in memory.
	MaxHeadscaleData = 64 << 20

	headscaleInfoFile    = "headscale.json"         // HeadscaleInfo, written with the image
	headscaleImageFile   = "headscale-image.tar"    // the image, as Docker saves it
	headscaleFinalFile   = "headscale-final.sealed" // the mounted directories after the stop
	headscaleStoppedFile = "headscale-stopped.json" // the old container as it ran, for a rollback
	headscaleProbeFile   = "headscale-probe.json"   // where the target's copy would answer (HeadscaleProbe)
	headscaleLockFile    = "headscale.lock"         // serializes stop and start on the old machine

	// HeadscaleImageRepo is the repository a move-in tags the loaded image under: an image
	// loaded by its ID has no name, and node cleanup removes unused images without one.
	HeadscaleImageRepo = "berth-panel-move/headscale"
)

// HeadscaleProbe is where the target's copy of Headscale would answer from outside: the
// mesh's public names, dialled at the target's public addresses. "retire --undo" on the old
// machine asks there before it starts the old Headscale again.
type HeadscaleProbe struct {
	Names []string `json:"names"`
	Addrs []string `json:"addrs"`
}

// HeadscaleFile is the path of one of the move's Headscale files in the old panel's data
// directory: "info", "image", "final", "stopped", "probe" or "lock".
func HeadscaleFile(dataDir, which string) string {
	name := map[string]string{"info": headscaleInfoFile, "image": headscaleImageFile, "final": headscaleFinalFile, "stopped": headscaleStoppedFile,
		"probe": headscaleProbeFile, "lock": headscaleLockFile}[which]
	return filepath.Join(dataDir, archiveDir, name)
}

// HeadscaleMount is a host path the container mounts.
type HeadscaleMount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// HeadscalePort is a published port: Container is "8085/tcp".
type HeadscalePort struct {
	HostIP    string `json:"host_ip,omitempty"`
	HostPort  string `json:"host_port"`
	Container string `json:"container"`
}

// HeadscaleSpec is how the container runs, enough to run the same one elsewhere.
type HeadscaleSpec struct {
	Image      string            `json:"image"`    // as the container names it
	ImageID    string            `json:"image_id"` // what it resolves to on the old machine
	Entrypoint []string          `json:"entrypoint,omitempty"`
	Cmd        []string          `json:"cmd,omitempty"`
	Env        []string          `json:"env,omitempty"`
	User       string            `json:"user,omitempty"`
	WorkingDir string            `json:"working_dir,omitempty"`
	Mounts     []HeadscaleMount  `json:"mounts,omitempty"`
	Tmpfs      map[string]string `json:"tmpfs,omitempty"`
	Ports      []HeadscalePort   `json:"ports,omitempty"`
	ReadOnly   bool              `json:"read_only,omitempty"`
	Network    string            `json:"network,omitempty"` // "bridge" or "host"
	Restart    string            `json:"restart,omitempty"`
	RestartMax int               `json:"restart_max,omitempty"`
	CapAdd     []string          `json:"cap_add,omitempty"`
	CapDrop    []string          `json:"cap_drop,omitempty"`
	// Managed: Berth manages this Headscale (core.HeadscaleLabel), so the copy is labelled too.
	Managed bool `json:"managed,omitempty"`
}

// Roots are the host paths that move, without repeats.
func (s HeadscaleSpec) Roots() []string {
	var out []string
	for _, m := range s.Mounts {
		if !slices.Contains(out, m.Source) {
			out = append(out, m.Source)
		}
	}
	return out
}

// HeadscaleDescription is what the old machine's root found ("move-headscale --op describe").
type HeadscaleDescription struct {
	Container string         `json:"container"`
	Found     bool           `json:"found"`
	Running   bool           `json:"running"`
	Spec      *HeadscaleSpec `json:"spec,omitempty"`
	// Unsupported are the reasons this container cannot be run the same way elsewhere by a
	// move (named volumes, a network of its own, too much data, ...). Empty: it can.
	Unsupported []string `json:"unsupported,omitempty"`
	DataBytes   int64    `json:"data_bytes"`
	// LoopbackHosts are the names the machine's hosts file maps to a loopback address: the
	// guide has the panel call Headscale by its public name, resolved to loopback there.
	LoopbackHosts []string `json:"loopback_hosts,omitempty"`
	// StoppedByMove: a switch stopped this container and what it changed is not undone yet
	// (the record of how it ran exists, or its restart policy is still cleared), whether or
	// not it runs again by now.
	StoppedByMove bool `json:"stopped_by_move,omitempty"`
}

// Movable reports whether a move can take this Headscale along.
func (d *HeadscaleDescription) Movable() bool {
	return d != nil && d.Found && d.Spec != nil && len(d.Unsupported) == 0
}

// HeadscaleInfo is the Headscale a move takes along, as the target needs it. It is written
// next to the saved image and travels in the sealed configuration.
type HeadscaleInfo struct {
	Container   string        `json:"container"`
	Spec        HeadscaleSpec `json:"spec"`
	ImageSHA256 string        `json:"image_sha256"` // hex, of the saved image file
	ImageBytes  int64         `json:"image_bytes"`
	// LoopbackHosts: see HeadscaleDescription. The target maps the one the panel calls.
	LoopbackHosts []string `json:"loopback_hosts,omitempty"`
}

// ReadHeadscaleInfo is the Headscale this data directory's move takes along (nil: none).
func ReadHeadscaleInfo(dataDir string) *HeadscaleInfo {
	b, err := os.ReadFile(HeadscaleFile(dataDir, "info"))
	if err != nil {
		return nil
	}
	var info HeadscaleInfo
	if json.Unmarshal(b, &info) != nil || info.Container == "" || info.Spec.ImageID == "" {
		return nil
	}
	return &info
}

// HeadscaleProgress is the target's side of it, in the move-in's status file.
type HeadscaleProgress struct {
	// State: "image" (fetching and loading the image), "ready" (the image is loaded and
	// nothing on the node is in the way), "installing", "running", "failed".
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// ---------- the mounted directories, as one sealed archive ----------

// NestedHeadscaleRoots names two of the roots of which one lies inside the other ("" none).
// Such mounts cannot be written back one after the other: the archive would hold the inner
// one twice.
func NestedHeadscaleRoots(roots []string) (outer, inner string) {
	for _, a := range roots {
		for _, b := range roots {
			if a != b && strings.HasPrefix(b, strings.TrimSuffix(a, "/")+"/") {
				return a, b
			}
		}
	}
	return "", ""
}

// HeadscaleDataSize is the size of the regular files under the roots. It refuses what the
// archive does not carry: a symbolic link (it could lead outside the roots).
func HeadscaleDataSize(roots []string) (int64, error) {
	var total int64
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("%s is a symbolic link", path)
			}
			if e.Type().IsRegular() {
				st, err := e.Info()
				if err != nil {
					return err
				}
				total += st.Size()
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

// ArchiveHeadscale writes the roots (absolute host paths: directories or files) as a tar
// with their modes and owners. Sockets and other special files are left out.
func ArchiveHeadscale(w io.Writer, roots []string) error {
	if outer, inner := NestedHeadscaleRoots(roots); outer != "" {
		return fmt.Errorf("%s lies inside %s", inner, outer)
	}
	tw := tar.NewWriter(w)
	var total int64
	for _, root := range roots {
		if !filepath.IsAbs(root) || filepath.Clean(root) != root {
			return fmt.Errorf("%q is not a clean absolute path", root)
		}
		err := filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("%s is a symbolic link", path)
			}
			if !e.IsDir() && !e.Type().IsRegular() {
				return nil
			}
			st, err := e.Info()
			if err != nil {
				return err
			}
			hdr, err := tar.FileInfoHeader(st, "")
			if err != nil {
				return err
			}
			hdr.Name = strings.TrimPrefix(path, "/")
			hdr.Uname, hdr.Gname = "", "" // numeric owners: the container's users are not the host's
			if e.IsDir() {
				hdr.Name += "/"
				return tw.WriteHeader(hdr)
			}
			if total += st.Size(); total > MaxHeadscaleData {
				return fmt.Errorf("Headscale's directories hold more than %d MiB", MaxHeadscaleData>>20)
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			// Exactly the size in the header: the file belongs to a stopped Headscale.
			_, err = io.CopyN(tw, f, st.Size())
			return err
		})
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// ExtractHeadscale writes an archive's entries under fsRoot ("" on a real machine). Only
// entries under one of roots are accepted. chown: give the files their recorded owners
// (root only).
func ExtractHeadscale(r io.Reader, fsRoot string, roots []string, chown bool) error {
	tr := tar.NewReader(r)
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := "/" + strings.TrimSuffix(hdr.Name, "/")
		if filepath.Clean(name) != name || !underRoot(name, roots) {
			return fmt.Errorf("archive entry %q is outside Headscale's directories", hdr.Name)
		}
		dst := filepath.Join(fsRoot, name)
		mode := os.FileMode(hdr.Mode) & os.ModePerm
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if total += hdr.Size; total > MaxHeadscaleData {
				return errors.New("the Headscale archive is larger than a move carries")
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			_, err = io.CopyN(f, tr, hdr.Size)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("archive entry %q is neither a file nor a directory", hdr.Name)
		}
		if chown {
			if err := os.Lchown(dst, hdr.Uid, hdr.Gid); err != nil {
				return err
			}
		}
		if err := os.Chmod(dst, mode); err != nil {
			return err
		}
	}
}

func underRoot(path string, roots []string) bool {
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}

func headscaleAEAD(snapshotKey []byte) (cipher.AEAD, error) {
	sum := sha256.Sum256(append([]byte("berth-panel-move-headscale\n"), snapshotKey...))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// SealHeadscale archives the roots and encrypts the archive (AES-256-GCM, nonce first) under
// a key from the snapshots' key: the directories hold the mesh's private keys.
func SealHeadscale(roots []string, snapshotKey []byte) ([]byte, error) {
	var plain bytes.Buffer
	if err := ArchiveHeadscale(&plain, roots); err != nil {
		return nil, err
	}
	aead, err := headscaleAEAD(snapshotKey)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plain.Bytes(), []byte("berth-panel-move-headscale")), nil
}

// OpenHeadscale decrypts what SealHeadscale wrote, with the key the token gives.
func OpenHeadscale(sealed, snapshotKey []byte) ([]byte, error) {
	aead, err := headscaleAEAD(snapshotKey)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize() {
		return nil, errors.New("the Headscale archive is truncated")
	}
	plain, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte("berth-panel-move-headscale"))
	if err != nil {
		return nil, errors.New("the Headscale archive does not decrypt with this token")
	}
	return plain, nil
}
