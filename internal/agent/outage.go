package agent

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"google.golang.org/grpc/connectivity"

	"github.com/evumi/berth/internal/agent/mesh"
)

// Disconnect diagnostics. Twice in two days a node lost both panel paths (mesh and public) for
// minutes while the agent kept running, and the logs held only "no panel address ready". These
// records say what each path looked like during the outage (TCP to each panel address, gRPC
// state, tailscaled's view of the control node) and how long it lasted, so the next one can be
// pinned to the network, the relay, DNS or the panel.

const (
	// outageProbeEvery spaces probe records after the first outageProbeFirst rounds of an outage.
	outageProbeEvery  = time.Minute
	outageProbeFirst  = 3
	outageProbeBudget = 5 * time.Second
)

// outage is one stretch without a panel stream.
type outage struct {
	start     time.Time
	cause     string // why the last stream ended
	rounds    int    // dial rounds where no address answered
	firstErr  string
	lastErr   string
	lastProbe time.Time
}

// begin starts an outage after a stream that ended with err.
func (o *outage) begin(now time.Time, err error) {
	*o = outage{start: now}
	if err != nil {
		o.cause = err.Error()
	}
}

func (o *outage) active() bool { return !o.start.IsZero() }

// failedRound records a dial round where no address answered and reports whether this round
// gets a probe record.
func (o *outage) failedRound(now time.Time, err error) bool {
	if !o.active() {
		o.start = now
	}
	o.rounds++
	if err != nil {
		o.lastErr = err.Error()
		if o.firstErr == "" {
			o.firstErr = o.lastErr
		}
	}
	if o.rounds <= outageProbeFirst || now.Sub(o.lastProbe) >= outageProbeEvery {
		o.lastProbe = now
		return true
	}
	return false
}

// streamFailed notes a stream that opened but was never adopted: the outage goes on.
func (o *outage) streamFailed(err error) {
	if err != nil {
		o.lastErr = err.Error()
		if o.firstErr == "" {
			o.firstErr = o.lastErr
		}
	}
}

// restoredAttrs are the fields of the record that ends an outage.
func (o *outage) restoredAttrs(now time.Time) []any {
	return []any{
		"down", now.Sub(o.start).Round(time.Second), "since", o.start.UTC().Format(time.RFC3339),
		"cause", o.cause, "failed_rounds", o.rounds, "first_err", o.firstErr, "last_err", o.lastErr,
	}
}

// addrProbe is one panel address as seen from this node right now.
type addrProbe struct {
	Addr  string
	Grpc  string        // gRPC channel state
	TCP   string        // "ok", "timeout", "refused", "unreachable", or the error
	Took  time.Duration // until the TCP answer (or the budget)
	Error string        `json:",omitempty"`
}

// dialFunc opens a TCP connection (net.Dialer.DialContext; tests replace it).
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// probeAddrs dials every address at once with a plain TCP connect (no TLS, no stream): it
// separates "the path is down" (timeout, unreachable) from "the panel refuses" (refused) and
// from "TCP works, gRPC does not" (ok here while gRPC stays TRANSIENT_FAILURE: TLS, the
// listener or the panel itself).
func probeAddrs(ctx context.Context, dial dialFunc, addrs []string, state func(string) string) []addrProbe {
	ctx, cancel := context.WithTimeout(ctx, outageProbeBudget)
	defer cancel()
	out := make([]addrProbe, len(addrs))
	var wg sync.WaitGroup
	for i, addr := range addrs {
		wg.Go(func() {
			p := addrProbe{Addr: addr}
			if state != nil {
				p.Grpc = state(addr)
			}
			start := time.Now()
			c, err := dial(ctx, "tcp", addr)
			p.Took = time.Since(start).Round(time.Millisecond)
			p.TCP = classifyDial(err)
			if err != nil && p.TCP == "error" {
				p.Error = err.Error()
			}
			if c != nil {
				c.Close()
			}
			out[i] = p
		})
	}
	wg.Wait()
	return out
}

func classifyDial(err error) string {
	// A resolver timeout is a DNSError that is also a net.Error timeout: name DNS first.
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns"
	}
	var ne net.Error
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "unreachable"
	}
	return "error"
}

// grpcState is the connectivity state of the agent's connection to addr ("none" before the
// first dial).
func (p *panelConns) grpcState(addr string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.conns[addr]; ok {
		return c.GetState().String()
	}
	return connectivity.Idle.String() + " (not dialed)"
}

// meshProbe is tailscaled's view of the mesh and of the control node during an outage.
type meshProbe struct {
	Backend string   `json:",omitempty"` // BackendState
	Health  []string `json:",omitempty"`
	Self    string   `json:",omitempty"` // this node's home DERP region
	// The control node as a peer: online in the coordination server's view, the direct
	// address in use (empty: relayed or idle) and its home DERP region.
	ControlOnline  bool   `json:",omitempty"`
	ControlCurAddr string `json:",omitempty"`
	ControlRelay   string `json:",omitempty"`
	ControlFound   bool
	Error          string `json:",omitempty"`
}

// probeMesh reads `tailscale status` and picks the peer whose mesh IP is controlIP.
func probeMesh(ctx context.Context, j *mesh.Joiner, controlIP string) *meshProbe {
	if j == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, outageProbeBudget)
	defer cancel()
	st, err := j.Status(ctx)
	if err != nil {
		return &meshProbe{Error: err.Error()}
	}
	mp := &meshProbe{Backend: st.BackendState, Health: st.Health, Self: st.Self.Relay}
	for _, p := range st.Peer {
		if controlIP != "" && p.IPv4() == controlIP {
			mp.ControlFound, mp.ControlOnline, mp.ControlCurAddr, mp.ControlRelay = true, p.Online, p.CurAddr, p.Relay
			break
		}
	}
	return mp
}

// restoredLogger returns what runs when the panel adopts the stream about to be opened on addr:
// it marks adopted and, when an outage was running, writes the record that closes it.
func (a *agent) restoredLogger(ctx context.Context, down outage, addr string, adopted *atomic.Bool) func() {
	path := a.pathOf(addr)
	return func() {
		if !adopted.CompareAndSwap(false, true) || !down.active() {
			return
		}
		lvl := slog.LevelInfo // a stream that ended and came straight back
		if down.rounds > 0 {
			lvl = slog.LevelWarn
		}
		a.log.Log(ctx, lvl, "panel reachable again", append([]any{"panel", addr, "path", path}, down.restoredAttrs(time.Now())...)...)
	}
}

// logOutageProbe writes one diagnostics record for a failed dial round. The TCP probes and
// tailscaled's status run at the same time, so the record matches its round. peers is the mesh
// peer watcher's summary line (meshPeers.summary), taken by the caller: it shows whether this
// node still exchanged traffic with third nodes while the panel was unreachable.
func (a *agent) logOutageProbe(ctx context.Context, o outage, addrs []string, peers string) {
	var mp *meshProbe
	var meshIP string
	var relayed bool
	var wg sync.WaitGroup
	if a.mesh != nil {
		if _, meshIP, relayed = a.mesh.snapshot(); meshIP != "" {
			host, _, _ := net.SplitHostPort(a.endpoints.meshAddr())
			wg.Go(func() { mp = probeMesh(ctx, a.mesh.joiner, host) })
		}
	}
	var dialer net.Dialer
	probes := probeAddrs(ctx, dialer.DialContext, a.endpoints.probeList(addrs), a.conns.grpcState)
	wg.Wait()
	attrs := []any{"down", time.Since(o.start).Round(time.Second), "round", o.rounds, "cause", o.cause}
	for _, p := range probes {
		g := []any{"tcp", p.TCP, "took", p.Took, "grpc", p.Grpc}
		if p.Error != "" {
			g = append(g, "err", p.Error)
		}
		attrs = append(attrs, slog.Group(p.Addr, g...))
	}
	if meshIP != "" {
		attrs = append(attrs, "mesh_ip", meshIP, "mesh_relayed", relayed)
		if mp != nil {
			attrs = append(attrs, "tailscale", mp)
		}
		if peers == "" {
			peers = "none sampled yet"
		}
		attrs = append(attrs, "peers", peers)
	}
	a.log.Warn("panel unreachable: diagnostics", attrs...)
}
