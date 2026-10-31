package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// Standby panel origins: extra panel HTTP addresses ingress nodes send panel traffic to, next to
// the running panel (for example the new machine of a planned move). The list is a system setting.

const (
	panelBackendsKey = "panel_http_backends"
	// MaxPanelBackends bounds the standbys: each one is a server of the panel service.
	MaxPanelBackends = 8
)

// ValidPanelBackends normalizes origins (http or https, lower-case host, no userinfo, path,
// query or fragment; repeats dropped) or returns a core.ErrInvalid error. Plain http is
// accepted only toward a literal address on a network the operator controls (loopback, RFC
// 1918, link-local, the 100.64.0.0/10 tailnet range, fc00::/7 including Headscale's
// fd7a:115c:a1e0::/48): panel requests carry session cookies and revealed values, which must
// not cross the internet unencrypted because of a typo in this setting.
func ValidPanelBackends(origins []string) ([]string, error) {
	out := []string{}
	for _, raw := range origins {
		o, host, ok := normalizeOrigin(strings.TrimSpace(raw))
		if !ok {
			return nil, fmt.Errorf("%w: %q is not an http(s) origin such as http://100.64.0.9:7000", core.ErrInvalid, raw)
		}
		if strings.HasPrefix(o, "http://") && !PlainHTTPAllowed(host) {
			return nil, fmt.Errorf("%w: %q is plain http on an address that is not loopback, private (RFC 1918, fc00::/7), link-local or tailnet (100.64.0.0/10); use https there", core.ErrInvalid, raw)
		}
		if !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	if len(out) > MaxPanelBackends {
		return nil, fmt.Errorf("%w: at most %d panel backends", core.ErrInvalid, MaxPanelBackends)
	}
	return out, nil
}

// normalizeOrigin returns the origin and its bare host (no brackets or port).
func normalizeOrigin(raw string) (string, string, bool) {
	if strings.ContainsAny(raw, "?#") {
		return "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") {
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())
	if _, err := netip.ParseAddr(host); err != nil && !validHost.MatchString(host) {
		return "", "", false
	}
	hostport := host
	if strings.Contains(host, ":") {
		hostport = "[" + host + "]"
	}
	if p := u.Port(); p != "" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 {
			return "", "", false
		}
		hostport += ":" + strconv.FormatUint(n, 10)
	}
	return u.Scheme + "://" + hostport, host, true
}

// cgnatPrefix is the 100.64.0.0/10 range Headscale (and Tailscale) assign tailnet IPv4
// addresses from; netip's IsPrivate does not include it.
var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// PlainHTTPAllowed reports whether host is a literal address on an operator-controlled
// network, where an unencrypted panel origin is acceptable. A hostname is never: it cannot be
// told apart from a public one here.
func PlainHTTPAllowed(host string) bool {
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || cgnatPrefix.Contains(ip)
}

// PanelBackends is the stored list of standby panel origins (empty when unset).
func (r *Refresher) PanelBackends(ctx context.Context) ([]string, error) {
	return StoredPanelBackends(ctx, r.store.System())
}

// SettingReader is the slice of store.SystemStore StoredPanelBackends reads.
type SettingReader interface {
	SystemSetting(ctx context.Context, key string) ([]byte, error)
}

// StoredPanelBackends reads the standby panel origins (for the mesh policy, which must let
// ingress nodes reach them).
func StoredPanelBackends(ctx context.Context, sys SettingReader) ([]string, error) {
	b, err := sys.SystemSetting(ctx, panelBackendsKey)
	if errors.Is(err, core.ErrNotFound) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("panel backends setting: %w", err)
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// SetPanelBackends stores standby origins and attempts a push. Saved settings survive a failed
// push and are sent again on the next refresh or agent reconnect.
func (r *Refresher) SetPanelBackends(ctx context.Context, origins []string) ([]string, error) {
	origins, err := ValidPanelBackends(origins)
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(origins)
	if err := r.store.System().PutSystemSetting(ctx, panelBackendsKey, b); err != nil {
		return nil, err
	}
	err = r.RefreshRoutes(ctx)
	switch {
	case err == nil:
	case errors.Is(err, ErrUnconfirmed):
		r.log.Warn("panel backends stored; ingress nodes have not confirmed the new routes yet", "err", err)
	default:
		// Stored: the next refresh (any route change, an agent reconnecting) carries it.
		r.log.Warn("panel backends stored; pushing the routes failed and is retried with the next refresh", "err", err)
	}
	return origins, nil
}
