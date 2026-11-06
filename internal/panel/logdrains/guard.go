package logdrains

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/panel/outbound"
)

// A drain endpoint is tenant input the panel dials, so it must never reach the panel's own
// networks: loopback, RFC 1918, CGNAT (the node mesh), link-local (cloud metadata), ULA,
// multicast, reserved ranges, NAT64, or one of the panel host's own addresses. The check runs
// when a drain is saved and again on every dial after DNS resolution, so a name that rebinds
// to an internal address is refused at connect time too.

var errBlocked = errors.New("log drain endpoint resolves to a private or panel-local address")

var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"224.0.0.0/4", "240.0.0.0/4", "255.255.255.255/32",
		"::/128", "::1/128", "fc00::/7", "fe80::/10", "ff00::/8", "64:ff9b::/96", "64:ff9b:1::/48", "2001:db8::/32",
		"100::/64",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// blockedIP reports whether ip is internal, reserved or one of local's addresses.
func blockedIP(ip netip.Addr, local []netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsValid() {
		return true
	}
	if outbound.DenyPrivate("tcp", net.JoinHostPort(ip.String(), "443"), nil) != nil {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	// 6to4 (2002::/16) embeds an IPv4 address; refuse it when that address is blocked.
	if ip.Is6() {
		b := ip.As16()
		if b[0] == 0x20 && b[1] == 0x02 {
			if blockedIP(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), local) {
				return true
			}
		}
	}
	for _, l := range local {
		if l.Unmap().WithZone("") == ip {
			return true
		}
	}
	return false
}

// hostAddrs lists the panel host's interface addresses.
func hostAddrs() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr())
		}
	}
	return out
}

func (m *Manager) localAddrs() []netip.Addr {
	if m.cfg.LocalAddrs != nil {
		return m.cfg.LocalAddrs()
	}
	return hostAddrs()
}

// control is the dialer hook: it runs after resolution, for the exact address being dialed.
func (m *Manager) control(_, address string, _ syscall.RawConn) error {
	if m.cfg.AllowPrivate {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errBlocked
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || blockedIP(ip, m.localAddrs()) {
		return errBlocked
	}
	return nil
}

// dialer returns a dialer whose every connection passes control.
func (m *Manager) dialer() *net.Dialer {
	return &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: m.control}
}

// endpoint is a validated drain endpoint.
type endpoint struct {
	url  *url.URL
	host string // host:port
}

// parseEndpoint validates the syntax of a drain endpoint and normalizes it: https only, no
// userinfo or fragment, an explicit port added; OTLP/HTTP without a path gets /v1/logs, and
// OTLP/gRPC takes no path or query.
func parseEndpoint(protocol, raw string) (*endpoint, error) {
	raw = strings.TrimSpace(raw)
	bad := func(msg string) error { return &InputError{Field: "endpoint", Message: msg} }
	if raw == "" || len(raw) > 2048 {
		return nil, bad("endpoint must be an https URL of at most 2048 characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return nil, bad("endpoint must be an https:// URL")
	}
	if u.User != nil {
		return nil, bad("endpoint must not contain credentials; use a header instead")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return nil, bad("endpoint must not contain a fragment")
	}
	host := u.Hostname()
	if host == "" || strings.ContainsAny(host, " %") {
		return nil, bad("endpoint has no valid host")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return nil, bad("endpoint has an invalid port")
	}
	lh := strings.TrimSuffix(strings.ToLower(host), ".")
	if lh == "localhost" || strings.HasSuffix(lh, ".localhost") || strings.HasSuffix(lh, ".internal") || strings.HasSuffix(lh, ".local") {
		return nil, bad("endpoint must be a public address")
	}
	switch protocol {
	case "http":
		if u.Path == "" || u.Path == "/" {
			u.Path = "/v1/logs"
		}
	case "grpc":
		if (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			return nil, bad("an OTLP/gRPC endpoint is https://host:port without a path")
		}
		u.Path = ""
	default:
		return nil, &InputError{Field: "protocol", Message: "protocol must be http or grpc"}
	}
	return &endpoint{url: u, host: net.JoinHostPort(host, port)}, nil
}

// checkHost resolves the endpoint host at save time and refuses it when any address is
// blocked; the dial hook repeats the check for every connection.
func (m *Manager) checkHost(ctx context.Context, e *endpoint) error {
	if m.cfg.AllowPrivate {
		return nil
	}
	host, _, _ := net.SplitHostPort(e.host)
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		lookup := m.cfg.LookupIP
		if lookup == nil {
			lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			}
		}
		ips, err = lookup(ctx, host)
		if err != nil || len(ips) == 0 {
			return &InputError{Field: "endpoint", Message: "the endpoint host does not resolve"}
		}
	}
	local := m.localAddrs()
	for _, ip := range ips {
		if blockedIP(ip, local) {
			return &InputError{Field: "endpoint", Message: "the endpoint resolves to a private, loopback, link-local or mesh address"}
		}
	}
	return nil
}
