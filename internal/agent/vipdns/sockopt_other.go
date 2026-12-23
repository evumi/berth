//go:build !linux

package vipdns

import (
	"errors"
	"syscall"
)

func bindToDevice(_ syscall.RawConn, dev string) error {
	if dev == "" {
		return nil
	}
	return errors.New("vipdns: binding a listener to a device needs Linux")
}

func boundIfIndex(syscall.RawConn) (int, error) {
	return 0, errors.New("vipdns: reading a socket's device needs Linux")
}
