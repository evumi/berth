package analytics

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/outbound"
)

// IngressNodes lists the connected ingress nodes (the scheduler's view, as routing uses it).
type IngressNodes interface {
	IngressNodes(ctx context.Context) ([]core.Node, error)
}

// The ingress serves TLS on the default port only; a variable so tests can listen elsewhere.
var ingressPort = "443"

// localHostAddrs lists the panel host's own interface addresses; overridable in tests.
var localHostAddrs = outbound.HostAddrs

var errNoIngress = errors.New("no ingress node is connected")

// NewIngressClient reaches managed Evumi instances through Berth's own ingress. Every connection
// is dialed to a connected ingress node's backend address (preferring a local ingress on the
// panel host before trying remote mesh ingress nodes), advancing to the next node on either a
// TCP dial error or a TLS handshake failure. The TLS handshake uses the request host as SNI and
// certificate name, so the ingress routes the request to the domain's service exactly as for a
// browser. No public DNS is consulted and redirects are not followed.
func NewIngressClient(nodes IngressNodes) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DialTLSContext: func(ctx context.Context, _, target string) (net.Conn, error) {
				host, _, err := net.SplitHostPort(target)
				if err != nil {
					return nil, err
				}
				return dialIngressTLS(ctx, dialer, nodes, host, nil)
			},
			IdleConnTimeout: 30 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func dialIngressTLS(ctx context.Context, dialer *net.Dialer, nodes IngressNodes, host string, baseTLS *tls.Config) (net.Conn, error) {
	list, err := nodes.IngressNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("ingress nodes: %w", err)
	}
	ordered := orderIngressNodes(list, localHostAddrs())
	if len(ordered) == 0 {
		return nil, errNoIngress
	}
	var errs []error
	for i, n := range ordered {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		// Share one per-node timeout across TCP dial + TLS handshake and split any tight
		// parent deadline across remaining nodes so one blackholed ingress cannot starve others.
		attemptCtx, cancel := ingressAttemptContext(ctx, dialer.Timeout, len(ordered)-i)
		raw, err := dialer.DialContext(attemptCtx, "tcp", net.JoinHostPort(n.BackendIP, ingressPort))
		if err != nil {
			cancel()
			errs = append(errs, fmt.Errorf("ingress %s dial: %w", n.ID, err))
			continue
		}
		var cfg *tls.Config
		if baseTLS != nil {
			cfg = baseTLS.Clone()
		} else {
			cfg = &tls.Config{}
		}
		cfg.ServerName = host
		if cfg.MinVersion == 0 {
			cfg.MinVersion = tls.VersionTLS12
		}
		conn := tls.Client(raw, cfg)
		err = conn.HandshakeContext(attemptCtx)
		cancel()
		if err == nil {
			return conn, nil
		}
		_ = raw.Close()
		errs = append(errs, fmt.Errorf("ingress %s tls: %w", n.ID, err))
	}
	return nil, errors.Join(errs...)
}

func ingressAttemptContext(ctx context.Context, maxPerNode time.Duration, remainingNodes int) (context.Context, context.CancelFunc) {
	budget := maxPerNode
	if deadline, ok := ctx.Deadline(); ok {
		if rem := time.Until(deadline); rem > 0 {
			share := rem
			if remainingNodes > 1 {
				share = rem / time.Duration(remainingNodes)
			}
			if budget <= 0 || share < budget {
				budget = share
			}
		}
	}
	if budget > 0 {
		return context.WithTimeout(ctx, budget)
	}
	return ctx, func() {}
}

// orderIngressNodes drops nodes without a backend address and places any node running on the
// panel host itself (loopback or matching a local interface address) ahead of remote nodes,
// preserving deterministic order within each group.
func orderIngressNodes(list []core.Node, local []netip.Addr) []core.Node {
	localSet := make(map[netip.Addr]struct{}, len(local))
	for _, a := range local {
		a = a.Unmap().WithZone("")
		if a.IsValid() {
			localSet[a] = struct{}{}
		}
	}
	localNodes := make([]core.Node, 0, len(list))
	remoteNodes := make([]core.Node, 0, len(list))
	for _, n := range list {
		if n.BackendIP == "" {
			continue
		}
		ip, err := netip.ParseAddr(n.BackendIP)
		if err == nil {
			ip = ip.Unmap().WithZone("")
			if _, ok := localSet[ip]; ok || ip.IsLoopback() {
				localNodes = append(localNodes, n)
				continue
			}
		}
		remoteNodes = append(remoteNodes, n)
	}
	return append(localNodes, remoteNodes...)
}
