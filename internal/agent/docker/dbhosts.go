package docker

import (
	"net/netip"
	"regexp"
	"strings"
)

// Shared preview database hostnames (configsrv/dbgateway.go) resolve to the container's own
// bridge gateway through /etc/hosts. Only *.berth.internal names are accepted, so a request can
// never shadow a public name, and only IPv4 gateway addresses.
var dbHostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?){1,6}\.berth\.internal$`)

// ValidDatabaseHost reports whether h may be mapped to a database gateway.
func ValidDatabaseHost(h string) bool {
	return len(h) <= 253 && dbHostRE.MatchString(strings.ToLower(h))
}

// databaseExtraHosts turns "<host>:<ipv4>" entries into Docker ExtraHosts; anything else
// (an unresolved name from the panel, a bad address) is dropped.
func databaseExtraHosts(entries []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range entries {
		h, ip, ok := strings.Cut(e, ":")
		if !ok || !ValidDatabaseHost(h) || seen[strings.ToLower(h)] {
			continue
		}
		a, err := netip.ParseAddr(ip)
		if err != nil || !a.Is4() || a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() {
			continue
		}
		seen[strings.ToLower(h)] = true
		out = append(out, strings.ToLower(h)+":"+a.String())
	}
	return out
}
