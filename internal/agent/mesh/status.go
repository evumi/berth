package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Peer is the part of `tailscale status --json` (ipnstate.PeerStatus) the agent reads.
type Peer struct {
	HostName     string   `json:"HostName"`
	TailscaleIPs []string `json:"TailscaleIPs"`
	Tags         []string `json:"Tags"`
	CurAddr      string   `json:"CurAddr"` // direct ip:port, empty when relayed or idle
	Relay        string   `json:"Relay"`   // home DERP region code
	Online       bool     `json:"Online"`

	// Traffic counters and handshake of the WireGuard peer; they reset when tailscaled
	// restarts or the peer's key changes.
	RxBytes       int64     `json:"RxBytes"`
	TxBytes       int64     `json:"TxBytes"`
	LastHandshake time.Time `json:"LastHandshake"` // zero ("0001-01-01T00:00:00Z") when none
	Active        bool      `json:"Active"`
}

// IPv4 returns the peer's tailnet IPv4.
func (p Peer) IPv4() string {
	for _, a := range p.TailscaleIPs {
		if ip, err := netip.ParseAddr(a); err == nil && ip.Is4() {
			return ip.String()
		}
	}
	return ""
}

// HasTag reports whether the peer carries tag.
func (p Peer) HasTag(tag string) bool {
	return slices.Contains(p.Tags, tag)
}

// Status is the part of `tailscale status --json` (ipnstate.Status) the agent reads.
type Status struct {
	Version      string          `json:"Version"`      // tailscaled's: "1.104.7-t0a1b2c3d4-g5e6f7a8b9"
	BackendState string          `json:"BackendState"` // Running when logged in and up
	Health       []string        `json:"Health"`       // tailscaled's own warnings (DERP, DNS, ...)
	Self         Peer            `json:"Self"`
	Peer         map[string]Peer `json:"Peer"`
}

// Tags the panel assigns through pre-auth keys (internal/panel/mesh).
const (
	TagWorker  = "tag:berth-worker"
	TagIngress = "tag:berth-ingress"
)

// Status runs `tailscale status --json`.
func (j *Joiner) Status(ctx context.Context) (*Status, error) {
	out, err := j.exec().Run(ctx, j.bin(), []string{"status", "--json"}, nil)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			j.setVersion("") // uninstalled; while tailscaled only restarts, the last version stands
		}
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, fmt.Errorf("tailscale status: %w: %s", err, msg)
	}
	var st Status
	if err := json.Unmarshal(out, &st); err != nil {
		return nil, fmt.Errorf("tailscale status: %w", err)
	}
	j.setVersion(clientVersion(st.Version))
	return &st, nil
}

func (j *Joiner) setVersion(v string) { j.version.Store(&v) }

// Version is the Tailscale version of the last status read ("1.104.7"). It runs nothing; ""
// means no status answered yet, or Tailscale is not installed.
func (j *Joiner) Version() string {
	if j == nil {
		return ""
	}
	if v := j.version.Load(); v != nil {
		return *v
	}
	return ""
}

// clientVersion cuts the commit suffixes: "1.104.7-t0a1b2c3d4-g5e6f7a8b9" is "1.104.7".
func clientVersion(v string) string {
	v, _, _ = strings.Cut(strings.TrimSpace(v), "-t")
	return v
}

// MeshIP returns this node's tailnet IPv4 when tailscaled is up.
func (j *Joiner) MeshIP(ctx context.Context) (string, error) {
	st, err := j.Status(ctx)
	if err != nil {
		return "", err
	}
	if st.BackendState != "Running" {
		return "", fmt.Errorf("tailscale is %s", st.BackendState)
	}
	if ip := st.Self.IPv4(); ip != "" {
		return ip, nil
	}
	return "", errors.New("tailscale has no IPv4 address")
}

var directPong = regexp.MustCompile(`(?m)^pong from .* via (\[[0-9a-fA-F:.]+\]|[0-9.]+):[0-9]+ in `)

// Relayed reports whether traffic to the peers that matter to this node only flows through
// DERP: peers tagged tag:berth-ingress (they dial this node's published ports and the control
// node runs one), or every Berth peer when this node is an ingress itself (it dials workers).
// A short `tailscale ping` per peer (which also tries to open a direct path) decides. checked
// is the number of peers that answered at all; relayed is false when none did.
func (j *Joiner) Relayed(ctx context.Context) (relayed bool, checked int, err error) {
	st, err := j.Status(ctx)
	if err != nil {
		return false, 0, err
	}
	selfIngress := st.Self.HasTag(TagIngress)
	for _, p := range st.Peer {
		if !p.Online {
			continue
		}
		wanted := p.HasTag(TagIngress) || (selfIngress && p.HasTag(TagWorker))
		ip := p.IPv4()
		if !wanted || ip == "" {
			continue
		}
		// Always ping: CurAddr keeps showing a direct path for a while after it broke.
		// The IP comes from tailscaled itself; "--" keeps it a positional regardless.
		out, _ := j.exec().Run(ctx, j.bin(), []string{"ping", "--c=3", "--timeout=3s", "--", ip}, nil)
		s := string(out)
		switch {
		case directPong.MatchString(s):
			checked++
		case strings.Contains(s, "via DERP("):
			checked++
			relayed = true
		}
	}
	return relayed, checked, nil
}
