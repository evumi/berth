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
