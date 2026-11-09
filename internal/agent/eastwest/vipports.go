package eastwest

import (
	"bufio"
	"encoding/hex"
	"errors"
	"hash/fnv"
	"io"
	"net/netip"
	"os"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/agent/netfwd"
)

// Where forwarder listeners bind (ChainVIPNAT moves the service port there): Linux's (and
// Docker's) ephemeral range. No platform listener uses a fixed port there, the panel never gives
// it to a database external port (dbexternal.EphemeralMin..Max), and Docker's publishes in it are
// on specific addresses, which never collide with a VIP.
const (
	VIPPortMin = 32768
	VIPPortMax = 60999
)

func vipPortInRange(p uint16) bool { return p >= VIPPortMin && p <= VIPPortMax }

// listenPorts picks the port each route's listener binds on its VIP when the nat table is
// available. A route keeps the port its listener has (so a Redis route's sessions are never
// closed by a move), a route new to this process keeps an untranslated listener it finds bound
// (handed over by an agent that bound service ports), and otherwise the port is a hash of the
// route key, probed past ports with a wildcard listener on the host and ports already taken on
// the same VIP.
type listenPorts struct {
	wild  map[uint16]bool         // TCP ports with a host listener on 0.0.0.0 or ::
	exact map[netip.AddrPort]bool // listeners on a specific address
	used  map[netip.Addr]map[uint16]bool
	prev  map[string]netfwd.RouteSpec
	first bool // no route applied yet in this process
}

func newListenPorts(host []netip.AddrPort, prev map[string]netfwd.RouteSpec) *listenPorts {
	lp := &listenPorts{wild: map[uint16]bool{}, exact: map[netip.AddrPort]bool{}, used: map[netip.Addr]map[uint16]bool{}, prev: prev, first: prev == nil}
	for _, a := range host {
		if a.Addr().IsUnspecified() {
			lp.wild[a.Port()] = true
		} else {
			lp.exact[netip.AddrPortFrom(a.Addr().Unmap(), a.Port())] = true
		}
	}
	return lp
}

func (lp *listenPorts) free(ip netip.Addr, p uint16) bool {
	return p != 0 && !lp.wild[p] && !lp.used[ip][p]
}

func (lp *listenPorts) take(ip netip.Addr, p uint16) uint16 {
	if lp.used[ip] == nil {
		lp.used[ip] = map[uint16]bool{}
	}
	lp.used[ip][p] = true
	return p
}

// pick returns the listener port of route key (service port port on ip).
func (lp *listenPorts) pick(key string, ip netip.Addr, port uint16) uint16 {
	if old, ok := lp.prev[key]; ok && old.Listen.Addr() == ip {
		p := old.Listen.Port()
		if lp.free(ip, p) && (vipPortInRange(p) || lp.exact[old.Listen]) {
			return lp.take(ip, p)
		}
	}
	if lp.first && lp.exact[netip.AddrPortFrom(ip, port)] && lp.free(ip, port) {
		return lp.take(ip, port)
	}
	h := fnv.New32a()
	_, _ = io.WriteString(h, key)
	const size = VIPPortMax - VIPPortMin + 1
	start := h.Sum32() % size
	for i := uint32(0); i < size; i++ {
		p := uint16(VIPPortMin + (start+i)%size)
		if lp.free(ip, p) {
			return lp.take(ip, p)
		}
	}
	return lp.take(ip, port) // every port taken: cannot happen with a few ports per VIP
}

// ProcListeners lists the host's listening TCP sockets (/proc/net/tcp and tcp6 of the
// agent's, the host's, network namespace).
func ProcListeners() ([]netip.AddrPort, error) {
	var out []netip.AddrPort
	var errs []error
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		fh, err := os.Open(f)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		ls, err := parseProcListeners(fh)
		_ = fh.Close()
		if err != nil {
			errs = append(errs, err)
		}
		out = append(out, ls...)
	}
	return out, errors.Join(errs...)
}

// parseProcListeners reads the LISTEN (state 0A) sockets of a /proc/net/tcp{,6} table.
func parseProcListeners(r io.Reader) ([]netip.AddrPort, error) {
	var out []netip.AddrPort
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	header := true
	for sc.Scan() {
		if header {
			header = false
			continue
		}
		fs := strings.Fields(sc.Text())
		if len(fs) < 4 || fs[3] != "0A" {
			continue
		}
		host, port, ok := strings.Cut(fs[1], ":")
		if !ok {
			continue
		}
		p, err := strconv.ParseUint(port, 16, 16)
		if err != nil {
			continue
		}
		b, err := hex.DecodeString(host)
		if err != nil || (len(b) != 4 && len(b) != 16) {
			continue
		}
		// Each 32-bit word is in host (little-endian) byte order.
		for i := 0; i+4 <= len(b); i += 4 {
			b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
		}
		a, _ := netip.AddrFromSlice(b)
		out = append(out, netip.AddrPortFrom(a.Unmap(), uint16(p)))
	}
	return out, sc.Err()
}
