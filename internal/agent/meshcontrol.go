package agent

// Control plane over the mesh (docs/CONTROL-PLANE-OVER-MESH.md): once this node is in the
// mesh, the control stream moves from the public panel address to the control plane's own
// mesh address. The old stream stays until the new path is verified and the panel adopted
// the new stream.

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/evumi/berth/internal/agent/mesh"
)

// controlState is what Hello and Heartbeat report about the control stream, and the probe
// backoff that outlives one session (a short mesh session counts as a failed attempt).
type controlState struct {
	min, max time.Duration // probe backoff bounds (Config.MeshProbeMin/Max)

	mu       sync.Mutex
	dialAddr string // the panel address the current stream was dialed to
	lastErr  string // why the last switch to the mesh address failed; "" none
	attempt  int    // failed switch attempts since the last stable mesh session
	// holdUntil: after a failed switch or a short mesh session the mesh address is left out of
	// the dial order until then (public serves meanwhile), unless nothing else answers.
	holdUntil time.Time
	now       func() time.Time
}

func (c *controlState) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *controlState) snapshot() (dialAddr, lastErr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dialAddr, c.lastErr
}

func (c *controlState) dialed(addr string) {
	c.mu.Lock()
	c.dialAddr = addr
	c.mu.Unlock()
}

// noted records why the mesh is not usable without counting it as a failed attempt (the node
// is simply not in the mesh yet).
func (c *controlState) noted(err error) {
	c.mu.Lock()
	c.lastErr = err.Error()
	c.mu.Unlock()
}

func (c *controlState) failed(err error) {
	c.mu.Lock()
	c.lastErr = err.Error()
	c.attempt++
	c.holdUntil = c.clock().Add(backoff(c.attempt, c.min, c.max))
	c.mu.Unlock()
}

func (c *controlState) switched(addr string) {
	c.mu.Lock()
	c.dialAddr, c.lastErr, c.attempt = addr, "", 0
	c.mu.Unlock()
}

// endedMeshSession feeds the backoff: a mesh session that stayed up over a minute resets it,
// a shorter one counts as one more failed attempt. From the second short session in a row the
// mesh address is held out of the dial order for the backoff, so a flapping mesh degrades to
// the public path instead of looping; a single short one (a panel restart) still reconnects
// over the mesh first.
func (c *controlState) endedMeshSession(lasted time.Duration, why error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if lasted > time.Minute {
		c.attempt = 0
		return
	}
	c.lastErr = fmt.Sprintf("mesh stream ended after %s: %v", lasted.Round(time.Second), why)
	c.attempt++
	if c.attempt >= 2 {
		c.holdUntil = c.clock().Add(backoff(c.attempt, c.min, c.max))
	}
}

// heldOff reports whether the mesh address is left out of the dial order for now.
func (c *controlState) heldOff() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clock().Before(c.holdUntil)
}

// releaseHold lets the next dial round include the mesh address again (nothing else answered).
func (c *controlState) releaseHold() {
	c.mu.Lock()
	c.holdUntil = time.Time{}
	c.mu.Unlock()
}

func (c *controlState) attempts() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.attempt
}

// switchRequest is a verified mesh address the prober hands to the session; the session
// reports the takeover's outcome on done.
type switchRequest struct {
	addr string
	done chan error
}

// meshProber runs for the session's lifetime. While the stream is not on the mesh control
// address (none known yet, on the public entrance, or on a mesh address the panel has since
// replaced) it waits, verifies the mesh path and asks the session to take the stream over;
// a failed verification or takeover is recorded (Heartbeat.control_switch_error) and
// retried with backoff. cur reports the address the stream is on now.
func (a *agent) meshProber(ctx context.Context, cur func() string, requests chan<- *switchRequest) {
	first := true
	for {
		addr := a.endpoints.meshAddr()
		if addr == "" || addr == cur() {
			// Nothing to switch to: look again later (a push can change that any time).
			if !sleepCtx(ctx, a.cfg.MeshProbeMin) {
				return
			}
			continue
		}
		delay := a.cfg.MeshProbeInitial
		if !first || a.control.attempts() > 0 {
			delay = backoff(a.control.attempts(), a.cfg.MeshProbeMin, a.cfg.MeshProbeMax)
		}
		first = false
		if !sleepCtx(ctx, delay) {
			return
		}
		if addr = a.endpoints.meshAddr(); addr == "" || addr == cur() {
			continue
		}
		if err := a.verifyMeshControl(ctx, addr); err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errNotInMesh) {
				a.control.noted(err)
				continue
			}
			a.control.failed(err)
			a.log.Warn("control plane mesh address not usable yet", "addr", addr, "err", err)
			continue
		}
		req := &switchRequest{addr: addr, done: make(chan error, 1)}
		select {
		case requests <- req:
		case <-ctx.Done():
			return
		}
		select {
		case err := <-req.done:
			if err == nil {
				first = true // on the mesh now; a later address change starts afresh
				continue
			}
			a.control.failed(err)
			a.log.Warn("switch to the control plane mesh address failed; staying on the current path", "addr", addr, "err", err)
		case <-ctx.Done():
			return
		}
	}
}

// errNotInMesh: the node has not joined (yet); not a failure of the private path.
var errNotInMesh = errors.New("mesh: this node has no mesh address yet")

// verifyMeshControl checks the private path before any stream moves: this node is in the
// mesh, the control address belongs to this node or an online tailscale peer, a TCP connection and a
// strict TLS handshake succeed (the ACL lets the flow through and the certificate covers the
// mesh address), and gRPC gets READY. Each failure names its stage.
func (a *agent) verifyMeshControl(ctx context.Context, addr string) error {
	_, meshIP, _ := a.mesh.snapshot()
	if meshIP == "" {
		return errNotInMesh
	}
	host := hostOnly(addr)
	if err := a.meshPeerOnline(ctx, host); err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, a.cfg.MeshVerifyTimeout)
	defer cancel()
	d := tls.Dialer{NetDialer: &net.Dialer{}, Config: a.id.clientTLS(host, true)}
	c, err := d.DialContext(tctx, "tcp", addr)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return fmt.Errorf("tcp %s: timed out (no mesh route, or the ACL denies it)", addr)
		}
		return fmt.Errorf("tls %s: %w", addr, err)
	}
	c.Close()
	if _, err := a.conns.ready(ctx, []string{addr}, 0, a.cfg.DialBudget, -1, 0); err != nil {
		return fmt.Errorf("grpc %s: %w", addr, err)
	}
	return nil
}

// meshPeerOnline checks that tailscaled knows the control address locally or as an online peer.
func (a *agent) meshPeerOnline(ctx context.Context, host string) error {
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	st, err := a.mesh.joiner.Status(sctx)
	if err != nil {
		return err
	}
	if st.BackendState != "Running" {
		return fmt.Errorf("tailscale is %s", st.BackendState)
	}
	// A colocated panel is Self, not a Peer. Running is the local readiness signal;
	// TCP, strict TLS and gRPC are still verified before switching the stream.
	if peerHasIP(st.Self, host) {
		return nil
	}
	for _, p := range st.Peer {
		if !peerHasIP(p, host) {
			continue
		}
		if !p.Online {
			return fmt.Errorf("mesh: control node %s is offline", host)
		}
		return nil
	}
	return fmt.Errorf("mesh: control node %s is not a tailscale peer of this node", host)
}

func peerHasIP(p mesh.Peer, ip string) bool {
	for _, a := range p.TailscaleIPs {
		if a == ip {
			return true
		}
	}
	return false
}
