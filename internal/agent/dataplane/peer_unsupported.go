//go:build !linux && !darwin

package dataplane

import (
	"errors"
	"syscall"
)

func peerUID(syscall.RawConn) (int, error) { return -1, errors.New("peer credentials unavailable") }
