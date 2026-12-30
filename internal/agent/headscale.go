package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/selfupdate"
)

// The panel's machine runs the mesh's Headscale, and the panel manages it (PanelHeadscale).
// The agent does nothing itself: it checks that the program is the one the panel runs and
// starts its "headscale" command as root. What recreates or restarts the container runs as a
// systemd unit of its own: this agent may restart meanwhile (its update, for one).
const (
	headscaleOpsDir  = "/var/lib/berth/headscale-ops" // internal/panel/headscale.StateDir
	headscaleOpsUnit = "berth-headscale-op"           // internal/panel/headscale.Unit
	headscaleProgram = "berth-panel"                  // in headscaleOpsDir
	headscaleJournal = "op.json"
)

// headscaleOps is this machine's side of PanelHeadscale.
type headscaleOps struct {
	*panelMover
	dir string // headscaleOpsDir
	// named is told the container's name, for the memory report.
	named func(container string)
	env   func(string) string // os.Getenv
	began time.Time           // of this agent; input files from before it are leftovers

	mu     sync.Mutex  // one copy at a time
	have   os.FileInfo // the copy haveIs is the digest of
	haveIs string
}

// dockerEnv is what the program finds the engine by. A unit does not inherit this agent's
// environment, and without them it would act on another engine than the checks looked at.
var dockerEnv = []string{"DOCKER_HOST", "DOCKER_API_VERSION", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY"}

func newHeadscaleOps(p *panelMover, named func(string)) *headscaleOps {
	return &headscaleOps{panelMover: p, dir: headscaleOpsDir, named: named, env: os.Getenv, began: time.Now()}
}

func (h *headscaleOps) unitActive(ctx context.Context) bool {
	return h.run(ctx, "systemctl", "is-active", "--quiet", headscaleOpsUnit+".service") == nil
}

// unfinished reports whether the journal says an operation runs.
func (h *headscaleOps) unfinished() bool {
	b, err := os.ReadFile(filepath.Join(h.dir, headscaleJournal))
	var j struct {
		State string `json:"state"`
	}
	return err == nil && json.Unmarshal(b, &j) == nil && j.State == "running"
}

// resume settles an operation that died with the machine: once, when the agent starts. The
// panel may be unreachable without the mesh, so nothing waits for it.
func (h *headscaleOps) resume(ctx context.Context) {
	if !h.root() {
		return
	}
	if _, err := os.Lstat(h.dir); err != nil || h.unitActive(ctx) {
		return
	}
	h.dropInputs()
	if !h.unfinished() {
		return
	}
	if _, err := os.Stat(filepath.Join(h.dir, headscaleProgram)); err != nil {
		return
	}
	_ = h.startUnit(ctx, "recover", "", "")
}

// dropInputs deletes what a power loss left: input files nobody read, which can hold a private
// key, and half copies of the program.
func (h *headscaleOps) dropInputs() {
	files, _ := filepath.Glob(filepath.Join(h.dir, "input-*.json"))
	half, _ := filepath.Glob(filepath.Join(h.dir, "."+headscaleProgram+"-*"))
	for _, f := range append(files, half...) {
		if st, err := os.Lstat(f); err == nil && st.ModTime().Before(h.began) {
			_ = os.Remove(f)
		}
	}
}

func (h *headscaleOps) startUnit(ctx context.Context, op, container, input string) error {
	_ = h.run(ctx, "systemctl", "reset-failed", headscaleOpsUnit+".service")
	args := []string{"--unit", headscaleOpsUnit, "--collect", "--quiet"}
	for _, k := range dockerEnv {
		if v := h.env(k); v != "" {
			args = append(args, "--setenv="+k+"="+v)
		}
	}
	args = append(args, "--", filepath.Join(h.dir, headscaleProgram), "headscale", "--op", op)
	if container != "" {
		args = append(args, "--container", container)
	}
	if input != "" {
		args = append(args, "--input", input)
	}
	return h.run(ctx, "systemd-run", args...)
}

func (h *headscaleOps) handle(ctx context.Context, c *agentpb.PanelHeadscale) ([]byte, error) {
	if !h.root() {
		return nil, errors.New("this agent does not run as root on the host, so it cannot manage Headscale")
	}
	unit := false
	switch c.GetOp() {
	case "describe", "preflight", "status", "apikey", "cleanup":
	case "install", "upgrade", "rollback", "restart", "cert", "recover":
		unit = true
	default:
		return nil, errors.New("this agent does not know this Headscale operation; upgrade it")
	}
	if !headscaleContainerName.MatchString(c.GetContainer()) || len(c.GetBinarySha256()) != 64 || len(c.GetInput()) > 1<<20 {
		return nil, errors.New("invalid Headscale command")
	}
	if h.named != nil {
		h.named(c.GetContainer())
	}
	if err := h.privateDir(); err != nil {
		return nil, err
	}
	if unit && h.unitActive(ctx) {
		return nil, errors.New("another operation on Headscale is running")
	}
	program, err := h.program(c.GetBinarySha256())
	if err != nil {
		return nil, err
	}
	input := ""
	if len(c.GetInput()) > 0 {
		f, err := os.CreateTemp(h.dir, "input-*.json") // 0600
		if err != nil {
			return nil, err
		}
		input = f.Name()
		_, err = f.Write(c.GetInput())
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(input)
			return nil, err
		}
	}
	if unit {
		if err := h.startUnit(ctx, c.GetOp(), c.GetContainer(), input); err != nil {
			_ = os.Remove(input)
			return nil, fmt.Errorf("start the operation: %w", err)
		}
		return []byte("{}"), nil
	}
	defer func() {
		if input != "" {
			_ = os.Remove(input) // the program deletes it when it reads it
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	args := []string{"headscale", "--op", c.GetOp(), "--container", c.GetContainer()}
	if input != "" {
		args = append(args, "--input", input)
	}
	out, err := h.output(ctx, program, args...)
	if err != nil {
		return nil, err
	}
	if len(out) > 1<<20 {
		return nil, errors.New("the panel program printed too much")
	}
	return out, nil
}

// privateDir makes the operations' directory; only root may write or read there.
func (h *headscaleOps) privateDir() error {
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return err
	}
	st, err := os.Lstat(h.dir)
	if err != nil {
		return err
	}
	// What lies there runs as this user.
	if sys, ok := st.Sys().(*syscall.Stat_t); !st.IsDir() || !ok || int(sys.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is not a directory of this user", h.dir)
	}
	return os.Chmod(h.dir, 0o700)
}

// program is a verified copy of the panel's program next to the journal. Everything runs the
// copy, also resume after a reboot: the installed one belongs to the panel's user, who could
// replace it after the check, and an upgrade of the panel may have by then. The copy is read
// again only when the file changed: the panel asks for the status every few seconds.
func (h *headscaleOps) program(want string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	want = strings.ToLower(want)
	path := filepath.Join(h.dir, headscaleProgram)
	if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() {
		if h.have == nil || !os.SameFile(h.have, st) || h.have.Size() != st.Size() || !h.have.ModTime().Equal(st.ModTime()) {
			sum, err := selfupdate.FileSHA256(path)
			if err != nil {
				return "", err
			}
			h.have, h.haveIs = st, sum
		}
		if h.haveIs == want {
			return path, nil
		}
	}
	if err := h.takeProgram(want, path); err != nil {
		return "", err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	h.have, h.haveIs = st, want
	return path, nil
}

func (h *headscaleOps) takeProgram(want, path string) error {
	src, err := os.Open(h.bin)
	if err != nil {
		return fmt.Errorf("the panel program is not installed at %s on this node", h.bin)
	}
	defer src.Close()
	tmp, err := os.CreateTemp(h.dir, "."+headscaleProgram+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, sum), src)
	if err == nil {
		err = tmp.Chmod(0o700)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("copy the panel program: %w", err)
	}
	if hex.EncodeToString(sum.Sum(nil)) != want {
		return fmt.Errorf("the panel program at %s is not the one the panel runs", h.bin)
	}
	return os.Rename(tmp.Name(), path)
}
