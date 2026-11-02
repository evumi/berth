package edge

import (
	"github.com/evumi/berth/internal/core"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

func resolveClientIP(r *http.Request, c core.WAFClientIP) (string, bool) {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remote = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(remote)
	if err != nil {
		return "", false
	}
	peer = peer.Unmap()
	// Only the node-local Traefik may supply the chain. Never trust an external caller of edge.
	if !peer.IsLoopback() {
		return peer.String(), false
	}
	chain := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	if len(chain) > 0 {
		if a, e := netip.ParseAddr(strings.TrimSpace(chain[len(chain)-1])); e == nil {
			peer = a.Unmap()
		} else {
			return peer.String(), false
		}
	}
	trusted := func(a netip.Addr) bool {
		for _, s := range c.TrustedCIDRs {
			p, e := netip.ParsePrefix(s)
			if e == nil && p.Contains(a) {
				return true
			}
		}
		return false
	}
	if c.Mode == "direct" || !trusted(peer) {
		return peer.String(), false
	}
	header := c.Header
	if c.Mode == "cloudflare" {
		header = "CF-Connecting-IP"
	}
	value := r.Header.Get(header)
	if header == "X-Forwarded-For" {
		for i := len(chain) - 1; i >= 0; i-- {
			a, e := netip.ParseAddr(strings.TrimSpace(chain[i]))
			if e != nil {
				return peer.String(), false
			}
			a = a.Unmap()
			if !trusted(a) {
				return a.String(), false
			}
		}
		return peer.String(), false
	}
	if len(r.Header.Values(header)) != 1 {
		return peer.String(), false
	}
	if a, e := netip.ParseAddr(strings.TrimSpace(value)); e == nil {
		return a.Unmap().String(), c.Mode == "cloudflare"
	}
	return peer.String(), false
}
