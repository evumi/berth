package vipdns

import (
	"bufio"
	"net/netip"
	"os"
	"strings"
)

// HostUpstreams returns the agent's own forwarders: nameservers from resolvConf
// ("/etc/resolv.conf") as host:53. When it lists only loopback servers (e.g. the
// systemd-resolved stub) and systemdResolvConf has non-loopback ones, those are
// appended after them, as Docker does.
func HostUpstreams(resolvConf, systemdResolvConf string) []string {
	servers := readNameservers(resolvConf)
	if !hasNonLoopback(servers) {
		servers = append(servers, nonLoopback(readNameservers(systemdResolvConf))...)
	}
	out := make([]string, 0, len(servers))
	for _, a := range servers {
		out = append(out, hostPort53(a))
	}
	return out
}

// ContainerFallback returns the non-loopback IPv4 nameservers a container may list
// after its gateway so public names still resolve while the agent is down: from
// resolvConf, else from systemdResolvConf when resolvConf has only loopback servers.
func ContainerFallback(resolvConf, systemdResolvConf string) []netip.Addr {
	servers := readNameservers(resolvConf)
	if !hasNonLoopback(servers) {
		servers = readNameservers(systemdResolvConf)
	}
	var out []netip.Addr
	for _, a := range nonLoopback(servers) {
		if a.Is4() {
			out = append(out, a)
		}
	}
	return out
}

func readNameservers(path string) []netip.Addr {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return parseNameservers(string(data))
}

func parseNameservers(data string) []netip.Addr {
	var out []netip.Addr
	seen := map[netip.Addr]bool{}
	sc := bufio.NewScanner(strings.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexAny(line, "#;"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		a, err := netip.ParseAddr(f[1])
		if err != nil {
			continue
		}
		a = a.Unmap()
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

// isLocal reports addresses only reachable from the host's own namespace;
// 0.0.0.0 and :: mean "this host" to resolvers.
func isLocal(a netip.Addr) bool {
	return a.IsLoopback() || a.IsUnspecified()
}

func hasNonLoopback(as []netip.Addr) bool {
	for _, a := range as {
		if !isLocal(a) {
			return true
		}
	}
	return false
}

func nonLoopback(as []netip.Addr) []netip.Addr {
	var out []netip.Addr
	for _, a := range as {
		if !isLocal(a) {
			out = append(out, a)
		}
	}
	return out
}
