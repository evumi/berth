package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// The panel moves to this node (PanelMoveIn). The agent only gets the panel program here and
// starts it; "berth-panel move-in --auto" does the move, as its own systemd unit so it
// outlives this agent's restarts and the old panel's stop.
const (
	panelMoveBin     = "/opt/berth/berth-panel"
	panelMoveUnit    = "berth-panel-move-in"
	panelMoveToken   = "panel-move.token"
	panelMoveStatus  = "panel-move-status.json"
	panelMoveFrom    = "panel-move-from"
	panelMoveMaxSize = 512 << 20
)

// panelMover is the host side of a move-in; tests replace it.
type panelMover struct {
	dataDir string
	bin     string
	root    func() bool
	run     func(ctx context.Context, name string, args ...string) error
	// output runs a program and returns what it printed (move-headscale's answer).
	output func(ctx context.Context, name string, args ...string) ([]byte, error)
	client *http.Client
	fsRoot string        // "" on a real machine; tests remove under a directory
	retry  time.Duration // how long fetching the panel program keeps trying
}

func newPanelMover(dataDir string) *panelMover {
	return &panelMover{dataDir: dataDir, bin: panelMoveBin, retry: 30 * time.Second,
		// Root on a systemd host: the move-in is a transient unit and installs a service.
		root: func() bool {
			_, err := os.Stat("/run/systemd/system")
			return os.Geteuid() == 0 && err == nil
		},
		run: func(ctx context.Context, name string, args ...string) error {
			out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
			if err != nil {
				return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
			}
			return nil
		},
		output: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			var stdout, stderr strings.Builder
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				msg := strings.TrimSpace(stderr.String())
				if len(msg) > 2000 {
					msg = msg[len(msg)-2000:]
				}
				return nil, fmt.Errorf("%w: %s", err, msg)
			}
			return []byte(stdout.String()), nil
		},
		client: &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (p *panelMover) statusPath() string { return filepath.Join(p.dataDir, panelMoveStatus) }

// status is the progress file's content with whether the move-in is still running: a standby
// keeps answering after the unit that waits for the final snapshot is gone (the node
// restarted), and the panel must not switch to a node that no longer waits.
func (p *panelMover) status(ctx context.Context) []byte {
	st := map[string]any{}
	if b, err := os.ReadFile(p.statusPath()); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	if _, err := os.Stat(filepath.Join(p.dataDir, panelMoveToken)); err == nil || st["step"] != nil {
		st["running"] = p.run(ctx, "systemctl", "is-active", "--quiet", panelMoveUnit+".service") == nil
	}
	b, err := json.Marshal(st)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func (p *panelMover) step() string {
	var st struct {
		Step string `json:"step"`
	}
	if b, err := os.ReadFile(p.statusPath()); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st.Step
}

// resume starts the move-in again after this node restarted in the middle of a move: the
// token and the old panel's addresses are still here, and nothing else would fetch the final
// snapshot once the old panel switches. Called once when the agent starts.
func (p *panelMover) resume(ctx context.Context) {
	if !p.root() {
		return
	}
	tokenFile := filepath.Join(p.dataDir, panelMoveToken)
	from, err := os.ReadFile(filepath.Join(p.dataDir, panelMoveFrom))
	if _, terr := os.Stat(tokenFile); terr != nil || err != nil {
		return
	}
	if step := p.step(); step == "active" || step == "failed" {
		return
	}
	if p.run(ctx, "systemctl", "is-active", "--quiet", panelMoveUnit+".service") == nil {
		return
	}
	_ = p.start(ctx, tokenFile, strings.Fields(string(from)))
}

// start runs the move-in as its own transient unit: stopping or restarting the agent does not
// stop it. A unit left by an earlier attempt is replaced.
func (p *panelMover) start(ctx context.Context, tokenFile string, from []string) error {
	_ = p.run(ctx, "systemctl", "stop", panelMoveUnit+".service")
	_ = p.run(ctx, "systemctl", "reset-failed", panelMoveUnit+".service")
	args := []string{"--unit", panelMoveUnit, "--collect", "--quiet", "--", p.bin, "move-in", "--auto", "--token-file", tokenFile, "--status-file", p.statusPath()}
	for _, f := range from {
		args = append(args, "--from", f)
	}
	return p.run(ctx, "systemd-run", args...)
}

var errDigest = errors.New("the downloaded panel program is not the one the panel runs (digest mismatch)")

// moveBearer is what the old panel's snapshot endpoints take, derived from the token as the
// panel derives it (panelmove.TokenBearer).
func moveBearer(token string) string {
	sum := sha256.Sum256([]byte("berth-panel-move-auth\n" + token))
	return hex.EncodeToString(sum[:])
}

// moveSourceOK accepts an old panel base URL: https, or http to a private, mesh or loopback
// address (the bearer never crosses a public network in the clear).
func moveSourceOK(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	addr, err := netip.ParseAddr(u.Hostname())
	return u.Scheme == "http" && err == nil && (addr.IsLoopback() || addr.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(addr))
}

// cancelAck is the answer to a cancel (CommandResult.panel_move_json): the panel starts the
// old Headscale again only when this node says that nothing of the move's Headscale is left
// here. An agent from before this answers nothing, which the panel reads as "not said".
const cancelAck = `{"headscale_removed":true}`

func (p *panelMover) handle(ctx context.Context, c *agentpb.PanelMoveIn) error {
	if !p.root() {
		return errors.New("this agent does not run as root on the host, so it cannot install the panel service")
	}
	if c.GetCancel() {
		return p.cancel(ctx)
	}
	token := c.GetToken()
	if len(token) < 32 || strings.ContainsAny(token, " \n\t") || len(c.GetBinarySha256()) != 64 || len(c.GetFrom()) == 0 || len(c.GetFrom()) > 4 {
		return errors.New("invalid panel move command")
	}
	for _, f := range c.GetFrom() {
		if !moveSourceOK(f) {
			return errors.New("invalid old panel address")
		}
	}
	if err := p.fetchBinary(ctx, c.GetFrom(), moveBearer(token), c.GetBinarySha256()); err != nil {
		return err
	}
	tokenFile := filepath.Join(p.dataDir, panelMoveToken)
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	// The addresses, for resume after a restart of this node (validated above: no spaces).
	if err := os.WriteFile(filepath.Join(p.dataDir, panelMoveFrom), []byte(strings.Join(c.GetFrom(), "\n")+"\n"), 0o600); err != nil {
		return err
	}
	_ = os.Remove(p.statusPath())
	return p.start(ctx, tokenFile, c.GetFrom())
}

// cancel stops a move-in that has not taken the panel over. Once the final snapshot is
// restored here this node is, or is about to be, the panel: nothing is undone then.
func (p *panelMover) cancel(ctx context.Context) error {
	if step := p.step(); step == "restore" || step == "active" {
		return errors.New("the panel already moved to this node")
	}
	_ = p.run(ctx, "systemctl", "stop", panelMoveUnit+".service")
	// The Headscale that came with the panel, when the move is given up after the switch and
	// before the panel started here: its container, directories and hosts line, exactly as
	// the move-in recorded them. First, and a failure refuses the cancel: the old machine
	// starts its Headscale again on this answer, and two must never serve one mesh.
	if _, err := os.Stat(p.statusPath() + ".headscale"); err == nil {
		if err := p.run(ctx, p.bin, "move-in", "--undo-headscale", "--status-file", p.statusPath()); err != nil {
			return fmt.Errorf("the Headscale that moved to this node could not be removed: %w", err)
		}
	}
	// Only what the move-in recorded as its own is removed: the standby and its unit, the
	// environment file and key files with the panel's secrets, the standby's copy of the
	// database. A node that was never a move's target has no record and loses nothing.
	// The image registry the move-in started here, with the images it copied: the panel
	// program removes it (it knows whether the storage was this move's).
	if _, err := os.Stat(p.statusPath() + ".registry"); err == nil {
		_ = p.run(ctx, p.bin, "move-in", "--undo-registry", "--status-file", p.statusPath())
	}
	wrote, err := os.ReadFile(p.statusPath() + ".files")
	if err == nil {
		_ = p.run(ctx, "systemctl", "disable", "--now", "berth-panel.service")
		for _, path := range strings.Fields(string(wrote)) {
			if clean := filepath.Clean(path); filepath.IsAbs(clean) && strings.Count(clean, "/") >= 2 {
				_ = os.RemoveAll(filepath.Join(p.fsRoot, clean))
			}
		}
		_ = p.run(ctx, "systemctl", "daemon-reload")
	}
	for _, f := range []string{panelMoveToken, panelMoveFrom, panelMoveStatus, panelMoveStatus + ".files", panelMoveStatus + ".config"} {
		_ = os.Remove(filepath.Join(p.dataDir, f))
	}
	return nil
}

// fetchBinary downloads the panel program from the first address that has it and installs it
// only when its digest is the one the panel sent over the agent stream.
func (p *panelMover) fetchBinary(ctx context.Context, from []string, bearer, wantSHA string) error {
	if err := os.MkdirAll(filepath.Dir(p.bin), 0o755); err != nil {
		return err
	}
	// The old panel starts serving on its mesh address only moments after it prepared the
	// move, so one failed round is not the answer.
	deadline := time.Now().Add(p.retry)
	var last error
	for {
		for _, base := range from {
			last = p.fetchBinaryFrom(ctx, base, bearer, wantSHA)
			if last == nil {
				return nil
			}
			if errors.Is(last, errDigest) {
				return last
			}
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("fetch the panel program: %w", last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (p *panelMover) fetchBinaryFrom(ctx context.Context, base, bearer, wantSHA string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/api/v1/panel-move/binary", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := p.client.Do(req)
	if err != nil {
		return errors.New("the old panel is unreachable at one of its addresses")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the old panel answered HTTP %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp(filepath.Dir(p.bin), ".berth-panel-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, panelMoveMaxSize+1))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > panelMoveMaxSize || hex.EncodeToString(h.Sum(nil)) != strings.ToLower(wantSHA) {
		return errDigest
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p.bin)
}

var headscaleContainerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

// headscale is the old panel machine's part of taking Headscale along (PanelMoveHeadscale):
// describing the container, saving its image, stopping it and sealing its data, or starting
// it again. The panel program does it ("move-headscale"), as root, because Headscale's keys
// and Docker are root's; the agent only checks that the program is the panel's own and runs
// it by argv. It returns what the program printed.
func (p *panelMover) headscale(ctx context.Context, c *agentpb.PanelMoveHeadscale) ([]byte, error) {
	if !p.root() {
		return nil, errors.New("this agent does not run as root on the host, so it cannot move Headscale")
	}
	dir := c.GetDataDir()
	switch c.GetOp() {
	case "describe", "image", "stop", "start":
	default:
		return nil, errors.New("invalid Headscale move command")
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.HasPrefix(dir, "-") || !headscaleContainerName.MatchString(c.GetContainer()) || len(c.GetBinarySha256()) != 64 {
		return nil, errors.New("invalid Headscale move command")
	}
	f, err := os.Open(p.bin)
	if err != nil {
		return nil, fmt.Errorf("the panel program is not installed at %s on this node", p.bin)
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	f.Close()
	if err != nil || hex.EncodeToString(h.Sum(nil)) != strings.ToLower(c.GetBinarySha256()) {
		return nil, fmt.Errorf("the panel program at %s is not the one the panel runs", p.bin)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	out, err := p.output(ctx, p.bin, "move-headscale", "--op", c.GetOp(), "--data-dir", dir, "--container", c.GetContainer())
	if err != nil {
		return nil, fmt.Errorf("move-headscale %s: %w", c.GetOp(), err)
	}
	if len(out) > 1<<20 {
		return nil, errors.New("move-headscale printed too much")
	}
	return out, nil
}
