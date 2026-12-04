//go:build linux

package agent

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"syscall"
)

// listenSandboxProxy binds the per-bridge egress proxy listener on Linux with IP_FREEBIND for IPv4.
// Podman (netavark) creates a per-sandbox bridge interface and assigns its gateway IP lazily
// when the first container on that network starts; IP_FREEBIND lets the agent bind strictly
// to that exact gateway IP before ContainerCreate/Start so HTTP_PROXY and BERTH-SBX-IN can
// reference the concrete ephemeral port upfront.
func listenSandboxProxy(gw netip.Addr, port int) (net.Listener, error) {
	bindAddr := net.JoinHostPort(gw.String(), strconv.Itoa(port))
	if !gw.Is4() {
		return net.Listen("tcp6", bindAddr)
	}
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_FREEBIND, 1)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	return lc.Listen(context.Background(), "tcp4", bindAddr)
}
