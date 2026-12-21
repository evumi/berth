//go:build !linux

package tcpstat

import (
	"errors"
	"net"
)

// Read is Linux-only.
func Read(net.Conn) (Info, error) { return Info{}, errors.ErrUnsupported }
