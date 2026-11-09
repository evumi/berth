//go:build !linux

package netfwd

import (
	"net"
	"testing"
)

func checkSockopts(*testing.T, *net.TCPConn, Timing) {}
