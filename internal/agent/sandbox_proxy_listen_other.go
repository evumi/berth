//go:build !linux

package agent

import (
	"net"
	"net/netip"
	"strconv"
)

func listenSandboxProxy(gw netip.Addr, port int) (net.Listener, error) {
	return net.Listen("tcp", net.JoinHostPort(gw.String(), strconv.Itoa(port)))
}
