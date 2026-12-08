package staticstore

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	"github.com/evumi/berth/internal/panel/outbound"
)

var errBlocked = errors.New("static storage endpoint resolves to a private or panel-local address")

func blockedIP(ip netip.Addr, local []netip.Addr) bool {
	if outbound.NonPublic(ip) {
		return true
	}
	ip = ip.Unmap().WithZone("")
	for _, l := range local {
		if l.Unmap().WithZone("") == ip {
			return true
		}
	}
	return false
}

func (m *Manager) localAddrs() []netip.Addr {
	if m.cfg.LocalAddrs != nil {
		return m.cfg.LocalAddrs()
	}
	return outbound.HostAddrs()
}

func (m *Manager) lookupIP(ctx context.Context, host string) ([]netip.Addr, error) {
	if m.cfg.LookupIP != nil {
		return m.cfg.LookupIP(ctx, host)
	}
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

func (m *Manager) checkHost(ctx context.Context, host string) error {
	if m.cfg.AllowPrivate {
		return nil
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ips, err = m.lookupIP(lctx, host)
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

// transport returns a shared S3 HTTP transport that never uses environment proxies and checks
// every resolved destination IP before connecting, preventing DNS-rebinding SSRF.
func (m *Manager) transport() *http.Transport {
	m.trOnce.Do(func() {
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
		m.tr = &http.Transport{
			Proxy:                 nil,
			DialContext:           d.DialContext,
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
			MaxIdleConns:          8,
			IdleConnTimeout:       30 * time.Second,
		}
	})
	return m.tr
}
