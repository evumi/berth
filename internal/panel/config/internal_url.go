package config

import (
	"errors"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// InternalURL validates the explicitly trusted panel origin used when a node has no local
// config listener. It neither discovers routes nor trusts request IPs/forwarding headers.
// HTTPS is required because the fallback carries environment tokens. The operator supplies
// reachable private DNS, TLS termination and a listener; this setting creates none of them.
func InternalURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	valid := err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.Opaque == "" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" &&
		(u.EscapedPath() == "" || u.EscapedPath() == "/") &&
		!strings.ContainsAny(raw, "\\#\r\n\t ") && !strings.Contains(u.Hostname(), "%")
	if valid {
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if host == "localhost" || strings.HasSuffix(host, ".localhost") {
			valid = false
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			ip = ip.Unmap()
			if ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() {
				valid = false
			}
		}
		if port := u.Port(); port != "" {
			n, err := strconv.Atoi(port)
			valid = valid && err == nil && n > 0 && n <= 65535
		} else if strings.HasSuffix(u.Host, ":") {
			valid = false
		}
	}
	if !valid {
		// Never echo operator input: a malformed URL may contain a password or token.
		return "", errors.New("internal URL must be an HTTPS origin with a host and optional port, without credentials, path, query or fragment")
	}
	return "https://" + strings.ToLower(u.Host), nil
}
