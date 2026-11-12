package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/agent/atomicfile"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// trustedProxiesFile is the name, under the agent data dir, of the persisted CIDR list that
// Traefik's forwardedHeaders.trustedIPs must match (see WAF.md "Visitor IP and Cloudflare").
const trustedProxiesFile = "traefik-trusted-proxies"

// deriveTrustedProxies turns the platform client-IP policy into the set of CIDRs the node's
// Traefik must trust before X-Forwarded-For or X-Real-IP can be believed.
//
// CF-Connecting-IP, True-Client-IP and Fastly-Client-IP travel through Traefik untouched (it
// only ever strips/rewrites X-Forwarded-For and X-Real-IP), so only those two headers need
// Traefik to trust anything; every other mode (direct, cloudflare, or custom with a different
// header) needs no entrypoint change and reports an empty set.
func deriveTrustedProxies(c core.WAFClientIP) []string {
	if c.Mode != "custom" || (c.Header != "X-Forwarded-For" && c.Header != "X-Real-IP") {
		return nil
	}
	seen := make(map[string]bool, len(c.TrustedCIDRs))
	out := make([]string, 0, len(c.TrustedCIDRs))
	for _, s := range c.TrustedCIDRs {
		p, err := netip.ParsePrefix(strings.TrimSpace(s))
		if err != nil {
			continue
		}
		norm := p.Masked().String()
		if seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	sort.Strings(out)
	return out
}

// clientIPCarrier reads only the field every profile that ships the platform client-IP policy
// has in common (core.WAFProfile and core.GeoProfile).
type clientIPCarrier struct {
	ClientIP core.WAFClientIP `json:"client_ip"`
}

func validateRouteClientIP(req *agentpb.ApplyRoutes) error {
	if req.ClientIpPolicy == nil {
		return nil
	}
	var policy core.WAFClientIP
	if len(req.ClientIpPolicy) > 64<<10 {
		return errors.New("client IP policy too large")
	}
	if err := json.Unmarshal(req.ClientIpPolicy, &policy); err != nil {
		return fmt.Errorf("invalid client IP policy: %w", err)
	}
	if err := policy.Validate(); err != nil {
		return fmt.Errorf("invalid client IP policy: %w", err)
	}
	return nil
}

// clientIPFromRoutes extracts the platform client-IP policy carried by an ApplyRoutes push. The
// policy is a single platform-wide setting (core.WAFPlatform.ClientIP / the panel's shared
// waf.Manager.ClientIP), but it only reaches the agent inside each host's WAF and GeoIP profile
// (core.WAFProfile.ClientIP, core.GeoProfile.ClientIP); every host that carries either profile
// carries the same value, so the first one found is enough. No host carries either profile when
// WAF and GeoIP routing are both off everywhere on this node, in which case nothing here ever
// reads a forwarded header, and the zero value (mode "") correctly derives an empty trusted set.
func clientIPFromRoutes(req *agentpb.ApplyRoutes) core.WAFClientIP {
	if len(req.GetClientIpPolicy()) > 0 {
		var c core.WAFClientIP
		if json.Unmarshal(req.GetClientIpPolicy(), &c) == nil && c.Validate() == nil {
			return c
		}
		return core.WAFClientIP{}
	}
	for _, h := range req.GetEdge().GetHosts() {
		if c, ok := clientIPFromProfile(h.GetWafProfileJson()); ok {
			return c
		}
		if c, ok := clientIPFromProfile(h.GetGeoProfileJson()); ok {
			return c
		}
	}
	return core.WAFClientIP{}
}

func clientIPFromProfile(raw []byte) (core.WAFClientIP, bool) {
	if len(raw) == 0 || len(raw) > 64<<10 {
		return core.WAFClientIP{}, false
	}
	var c clientIPCarrier
	if json.Unmarshal(raw, &c) != nil {
		return core.WAFClientIP{}, false
	}
	return c.ClientIP, true
}

// trustedProxiesContent is the exact byte-for-byte file content for trusted (one CIDR per line,
// trailing newline; empty for an empty set).
func trustedProxiesContent(trusted []string) []byte {
	if len(trusted) == 0 {
		return nil
	}
	return []byte(strings.Join(trusted, "\n") + "\n")
}

// writeTrustedProxiesFile persists trusted to <dataDir>/traefik-trusted-proxies, atomically and
// only when the content actually changes; an empty set removes the file instead of leaving it
// empty. changed reports whether the file on disk was touched.
func writeTrustedProxiesFile(dataDir string, trusted []string) (changed bool, err error) {
	path := filepath.Join(dataDir, trustedProxiesFile)
	want := trustedProxiesContent(trusted)
	cur, readErr := os.ReadFile(path)
	switch {
	case readErr == nil:
		if bytes.Equal(cur, want) {
			return false, nil
		}
	case os.IsNotExist(readErr):
		if len(want) == 0 {
			return false, nil
		}
	default:
		return false, readErr
	}
	if len(want) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return false, err
		}
		return true, nil
	}
	if err := atomicfile.Write(path, want, 0644); err != nil {
		return false, err
	}
	return true, nil
}

// readTrustedProxiesFile reads back what writeTrustedProxiesFile persisted (nil when absent or
// empty). Used by the promotion path (ingress.go configureLocked), which creates Traefik fresh
// and so cannot rely on a running container to carry the flags forward.
func readTrustedProxiesFile(dataDir string) []string {
	b, err := os.ReadFile(filepath.Join(dataDir, trustedProxiesFile))
	if err != nil {
		return nil
	}
	var out []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}
