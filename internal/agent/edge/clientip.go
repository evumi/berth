package edge

import (
	"slices"

	"github.com/evumi/berth/internal/core"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// These are Cloudflare's published IPv4 and IPv6 proxy ranges; keep in sync with
// the panel's built-in ranges when Cloudflare publishes changes.
var cloudflareClientIP = core.WAFClientIP{Mode: "cloudflare", TrustedCIDRs: []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22", "141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20", "197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13", "104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22", "2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32", "2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}}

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
		for _, c := range slices.Backward(chain) {
			a, e := netip.ParseAddr(strings.TrimSpace(c))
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
