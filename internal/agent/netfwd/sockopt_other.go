//go:build !linux

package netfwd

import (
	"errors"
	"syscall"
	"time"
)

func setUserTimeout(syscall.RawConn, time.Duration) error { return nil }

func bindToDevice(_ syscall.RawConn, dev string) error {
	if dev == "" {
		return nil
	}
	return errors.New("netfwd: binding a listener to a device needs Linux")
}

func boundIfIndex(syscall.RawConn) (int, error) {
	return 0, errors.New("netfwd: needs Linux")
}
