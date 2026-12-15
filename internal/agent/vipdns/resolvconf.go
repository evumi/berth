package vipdns

import (
	"bufio"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const resolvCacheTTL = 2 * time.Second

type resolvFileStat struct {
	exists  bool
	size    int64
	modTime int64 // unix nanos
}

type cachedUpstreams struct {
	key       [2]string
	checkedAt time.Time
	st1, st2  resolvFileStat
	upstreams []string
}

var (
	resolvCacheMu sync.Mutex
	resolvCache   = map[[2]string]*cachedUpstreams{}
	lastUpstreams atomic.Pointer[cachedUpstreams]
)

func statResolvFile(path string) resolvFileStat {
	if path == "" {
		return resolvFileStat{}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return resolvFileStat{}
	}
	return resolvFileStat{exists: true, size: fi.Size(), modTime: fi.ModTime().UnixNano()}
}

// HostUpstreams returns the agent's own forwarders: nameservers from resolvConf
// ("/etc/resolv.conf") as host:53. When it lists only loopback servers (e.g. the
// systemd-resolved stub) and systemdResolvConf has non-loopback ones, those are
// appended after them, as Docker does. Results are cached with stat checks throttled
// to once per 2 seconds to avoid reading two files from disk on every forwarded query.
func HostUpstreams(resolvConf, systemdResolvConf string) []string {
	now := time.Now()
	if c := lastUpstreams.Load(); c != nil && c.key[0] == resolvConf && c.key[1] == systemdResolvConf && now.Sub(c.checkedAt) < resolvCacheTTL {
		return c.upstreams
	}
	key := [2]string{resolvConf, systemdResolvConf}
	resolvCacheMu.Lock()
	defer resolvCacheMu.Unlock()
	if c := resolvCache[key]; c != nil {
		if now.Sub(c.checkedAt) < resolvCacheTTL {
			lastUpstreams.Store(c)
			return c.upstreams
		}
		st1 := statResolvFile(resolvConf)
		st2 := statResolvFile(systemdResolvConf)
		if st1 == c.st1 && st2 == c.st2 {
			updated := &cachedUpstreams{key: key, checkedAt: now, st1: st1, st2: st2, upstreams: c.upstreams}
			resolvCache[key] = updated
			lastUpstreams.Store(updated)
			return updated.upstreams
		}
		ups := loadHostUpstreams(resolvConf, systemdResolvConf)
		updated := &cachedUpstreams{key: key, checkedAt: now, st1: st1, st2: st2, upstreams: ups}
		resolvCache[key] = updated
		lastUpstreams.Store(updated)
		return ups
	}
	st1 := statResolvFile(resolvConf)
	st2 := statResolvFile(systemdResolvConf)
	ups := loadHostUpstreams(resolvConf, systemdResolvConf)
	entry := &cachedUpstreams{key: key, checkedAt: now, st1: st1, st2: st2, upstreams: ups}
	if len(resolvCache) >= 32 {
		clear(resolvCache)
	}
	resolvCache[key] = entry
	lastUpstreams.Store(entry)
	return ups
}

func loadHostUpstreams(resolvConf, systemdResolvConf string) []string {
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
