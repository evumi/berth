package backups

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"
)

// The backup target is tenant input that the panel itself dials (retention), so an endpoint
// must never point at the panel's own network: loopback, RFC 1918, CGNAT/the node mesh,
// link-local (cloud metadata), ULA, or one of the panel host's addresses. The check runs when
// the target is saved and again on every dial, after DNS, so a name that rebinds to an
// internal address is refused too.

// ErrUnreachable is what users see for any endpoint the panel refuses or cannot reach; the
// details stay in the server log.
var ErrUnreachable = &InputError{Field: "endpoint", Msg: "backup storage is not reachable", Code: CodeUnreachable}

// CodeUnreachable is the stable error code of ErrUnreachable (API `code`, backup `error`
// prefix).
const CodeUnreachable = "storage_unreachable"

var errBlocked = errors.New("backup endpoint resolves to a private or panel-local address")

var blockedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15", "224.0.0.0/4", "240.0.0.0/4",
		"::/128", "::1/128", "fc00::/7", "fe80::/10", "ff00::/8", "64:ff9b::/96",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// blockedIP reports whether ip is internal or one of local's addresses.
func blockedIP(ip netip.Addr, local []netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsValid() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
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

// checkHost resolves host and refuses it when any address is blocked (save time).
func (m *Manager) checkHost(ctx context.Context, host string) error {
	if m.cfg.AllowPrivate {
		return nil
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ips, err = m.cfg.LookupIP(ctx, host)
		if err != nil {
			return err
		}
	}
	if len(ips) == 0 {
		return errors.New("no addresses")
	}
	local := m.localAddrs()
	for _, ip := range ips {
		if blockedIP(ip, local) {
			return errBlocked
		}
	}
	return nil
}

func defaultLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// transport is the panel's S3 transport: no environment proxy (it would dial on our behalf),
// and every connection's resolved address is checked before connecting. The S3 client never
// follows redirects (minio-go returns the last response).
func (m *Manager) transport() *http.Transport {
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if !m.cfg.AllowPrivate {
		d.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || blockedIP(ap.Addr(), m.localAddrs()) {
				return errBlocked
			}
			return nil
		}
	}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           d.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 2 * time.Minute,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	}
}
