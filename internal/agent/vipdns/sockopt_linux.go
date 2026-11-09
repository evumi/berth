//go:build linux

package vipdns

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// bindToDevice makes a socket take only packets that arrive on dev (the environment's bridge):
// another bridge's container, or a host on the LAN that routes a container subnet via the
// node, finds no DNS server on this gateway even when no firewall rule stops it. "" unbinds.
func bindToDevice(c syscall.RawConn, dev string) error {
	var serr error
	err := c.Control(func(fd uintptr) {
		serr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, dev)
	})
	if err != nil {
		return err
	}
	return serr
}

// boundDevice reads SO_BINDTODEVICE back (tests).
func boundDevice(c syscall.RawConn) (string, error) {
	var dev string
	var serr error
	err := c.Control(func(fd uintptr) {
		dev, serr = unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE)
	})
	if err != nil {
		return "", err
	}
	return dev, serr
}
