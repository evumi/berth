package otlpexport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/panel/outbound"
)

// ErrBlocked is returned when an OTLP endpoint resolves to a non-public or host-local IP.
// It wraps outbound.ErrPrivateAddress so callers checking either sentinel match.
var ErrBlocked = fmt.Errorf("OTLP endpoint resolves to a private or host-local address: %w", outbound.ErrPrivateAddress)

// Guard enforces SSRF protection using outbound.PublicGuard on both save-time
// host checks and every TCP dial after DNS resolution.
type Guard struct {
	// AllowPrivate disables SSRF IP blocking; ONLY for tests serving on loopback.
	AllowPrivate bool
	// LocalAddrs overrides host interface discovery (nil uses outbound.HostAddrs).
	LocalAddrs func() []netip.Addr
	// LookupIP overrides DNS resolution for CheckHost (nil uses net.DefaultResolver).
	LookupIP func(ctx context.Context, host string) ([]netip.Addr, error)
	// RootCAs overrides system TLS roots (primarily for tests).
	RootCAs *x509.CertPool
	// Timeout bounds dial and HTTP request duration (defaults to 10s).
	Timeout time.Duration
}

func (g Guard) timeout() time.Duration {
	if g.Timeout > 0 {
		return g.Timeout
	}
	return 10 * time.Second
}

func (g Guard) publicGuard() outbound.PublicGuard {
	return outbound.PublicGuard{LocalAddrs: g.LocalAddrs}
}

// BlockedIP reports whether ip is non-public or belongs to the local host.
func (g Guard) BlockedIP(ip netip.Addr) bool {
	if g.AllowPrivate {
		return false
	}
	return !g.publicGuard().Allowed(ip, 443)
}

// Control is a net.Dialer.Control hook invoked after DNS resolution for the
// exact remote IP:port being dialed.
func (g Guard) Control(network, address string, c syscall.RawConn) error {
	if g.AllowPrivate {
		return nil
	}
	if err := g.publicGuard().Control(network, address, c); err != nil {
		return ErrBlocked
	}
	return nil
}

// Dialer returns a net.Dialer guarded by g.Control.
func (g Guard) Dialer() *net.Dialer {
	return &net.Dialer{
		Timeout:   g.timeout(),
		KeepAlive: 30 * time.Second,
		Control:   g.Control,
	}
}

// HTTPClient returns a hardened *http.Client using g.Dialer() with Proxy disabled,
// TLS 1.2+ enforced, HTTP/2 enabled, and redirects disabled.
func (g Guard) HTTPClient() *http.Client {
	t := g.timeout()
	tr := &http.Transport{
		Proxy:                 nil, // environment proxy would bypass the dial guard
		DialContext:           g.Dialer().DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: g.RootCAs},
		TLSHandshakeTimeout:   min(t, 10*time.Second),
		ResponseHeaderTimeout: t,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   t,
		// A redirect could point at an internal address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// CheckHost resolves e's host and rejects it if any returned IP is non-public or local.
func (g Guard) CheckHost(ctx context.Context, e *Endpoint) error {
	if g.AllowPrivate {
		return nil
	}
	if e == nil || e.Host == "" {
		return &InputError{Field: "endpoint", Message: "endpoint is empty"}
	}
	host, _, err := net.SplitHostPort(e.Host)
	if err != nil {
		return &InputError{Field: "endpoint", Message: "endpoint has no valid host"}
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		lookup := g.LookupIP
		if lookup == nil {
			lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			}
		}
		ips, err = lookup(lctx, host)
		if err != nil || len(ips) == 0 {
			return &InputError{Field: "endpoint", Message: "the endpoint host does not resolve"}
		}
	}
	for _, ip := range ips {
		if g.BlockedIP(ip) {
			return &InputError{Field: "endpoint", Message: "the endpoint resolves to a private, loopback, link-local or mesh address"}
		}
	}
	return nil
}
