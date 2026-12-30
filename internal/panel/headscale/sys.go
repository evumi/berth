package headscale

import (
	"net"
	"net/netip"
	"os"
	"syscall"
)

func ownedBySelf(st os.FileInfo) bool {
	sys, ok := st.Sys().(*syscall.Stat_t)
	return ok && int(sys.Uid) == os.Geteuid()
}

func ownerOf(st os.FileInfo) (uid, gid int, ok bool) {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(sys.Uid), int(sys.Gid), true
}

func freeBytes(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

func localAddrs() ([]netip.Addr, error) {
	as, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range as {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr().Unmap())
		}
	}
	return out, nil
}

var (
	meshPrefix4 = netip.MustParsePrefix("100.64.0.0/10")
	meshPrefix6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

func meshAddr(a netip.Addr) bool {
	a = a.Unmap()
	return meshPrefix4.Contains(a) || meshPrefix6.Contains(a)
}
