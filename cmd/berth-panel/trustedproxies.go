package main

import (
	"context"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/evumi/berth/internal/core"
)

// ---- ingress nodes as trusted proxies (owner: integrator wiring; the policy is in auth) ----

// ingressProxyTTL bounds how stale the resolved set may be: a node that just connected is
// trusted within it, one that left is distrusted within it. It keeps the store read off the
// login path most of the time.
const ingressProxyTTL = 10 * time.Second

type nodeLister interface {
	ListNodes(context.Context) ([]core.Node, error)
}

// ingressProxies resolves the mesh addresses of the online, connected ingress nodes. Their
// Traefik forwards panel requests from another host, so X-Forwarded-For from them names the
// client (login limits, device cookies); without this every user behind one ingress shared
// that node's address and one of them could exhaust the others' login attempts. Workers,
// disconnected nodes and loopback or unspecified backend addresses are never trusted this
// way (loopback is trusted by default already, for Traefik on the panel host).
type ingressProxies struct {
	nodes     nodeLister
	connected func(nodeID string) bool
	now       func() time.Time

	mu     sync.Mutex
	at     time.Time
	cached []netip.Prefix
}

// ingressProxySource is the api.Deps.TrustedProxySource for the --trusted-proxy value: nil
// when the operator trusts no proxy at all ("none"), which this must not override.
func ingressProxySource(trustedProxyFlag string, nodes nodeLister, connected func(string) bool) func() []netip.Prefix {
	if strings.EqualFold(strings.TrimSpace(trustedProxyFlag), "none") {
		return nil
	}
	return (&ingressProxies{nodes: nodes, connected: connected, now: time.Now}).Prefixes
}

// Prefixes returns one host prefix per trusted ingress node. A store error keeps the last set
// (and retries on the next call) rather than opening or closing the gate at random.
func (p *ingressProxies) Prefixes() []netip.Prefix {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if !p.at.IsZero() && now.Sub(p.at) < ingressProxyTTL {
		return p.cached
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	nodes, err := p.nodes.ListNodes(ctx)
	if err != nil {
		return p.cached
	}
	var out []netip.Prefix
	for _, n := range nodes {
		if !n.Ingress || n.Status != core.NodeOnline || (p.connected != nil && !p.connected(n.ID)) {
			continue
		}
		ip, err := netip.ParseAddr(n.BackendIP)
		if err != nil {
			continue
		}
		ip = ip.Unmap()
		if ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
	}
	p.cached, p.at = out, now
	return out
}

// ---- end ingress nodes as trusted proxies ----
