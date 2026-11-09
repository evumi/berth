//go:build linux

package netfwd

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// setUserTimeout bounds how long sent data may stay unacknowledged (and, with keepalive on, how
// long unanswered probes may run) before the kernel drops the connection: a peer that vanished
// without a FIN is reclaimed even while data is queued, which keepalive alone does not cover.
func setUserTimeout(c syscall.RawConn, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	var serr error
	err := c.Control(func(fd uintptr) {
		serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(d.Milliseconds()))
	})
	if err != nil {
		return err
	}
	return serr
}

// bindToDevice makes a listener accept only connections that arrive on dev (the environment's
// bridge): another bridge's traffic to the same address finds no socket and is reset.
func bindToDevice(c syscall.RawConn, dev string) error {
	if dev == "" {
		return nil
	}
	var serr error
	err := c.Control(func(fd uintptr) {
		serr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, dev)
	})
	if err != nil {
		return err
	}
	return serr
}

// boundIfIndex is the interface index the socket is bound to (SO_BINDTODEVICE), 0 if none.
func boundIfIndex(c syscall.RawConn) (int, error) {
	var v int
	var serr error
	err := c.Control(func(fd uintptr) {
		v, serr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BINDTOIFINDEX)
	})
	if err != nil {
		return 0, err
	}
	return v, serr
}

// userTimeout reads TCP_USER_TIMEOUT back (tests).
func userTimeout(c syscall.RawConn) (time.Duration, error) {
	var v int
	var serr error
	err := c.Control(func(fd uintptr) {
		v, serr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT)
	})
	if err != nil {
		return 0, err
	}
	return time.Duration(v) * time.Millisecond, serr
}

// keepAlive reads SO_KEEPALIVE, TCP_KEEPIDLE, TCP_KEEPINTVL and TCP_KEEPCNT back (tests).
func keepAlive(c syscall.RawConn) (on bool, idle, intvl time.Duration, cnt int, err error) {
	var serr error
	cerr := c.Control(func(fd uintptr) {
		var v int
		if v, serr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_KEEPALIVE); serr != nil {
			return
		}
		on = v != 0
		if v, serr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_KEEPIDLE); serr != nil {
			return
		}
		idle = time.Duration(v) * time.Second
		if v, serr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_KEEPINTVL); serr != nil {
			return
		}
		intvl = time.Duration(v) * time.Second
		cnt, serr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_KEEPCNT)
	})
	if cerr != nil {
		return false, 0, 0, 0, cerr
	}
	return on, idle, intvl, cnt, serr
}

// noDelay reads TCP_NODELAY back (tests).
func noDelay(c syscall.RawConn) (bool, error) {
	var v int
	var serr error
	err := c.Control(func(fd uintptr) {
		v, serr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NODELAY)
	})
	if err != nil {
		return false, err
	}
	return v != 0, serr
}
