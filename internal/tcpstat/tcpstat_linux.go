//go:build linux

package tcpstat

import (
	"net"
	"time"

	"golang.org/x/sys/unix"
)

// Read returns c's TCP_INFO. c must be a *net.TCPConn.
func Read(c net.Conn) (Info, error) {
	tc, ok := c.(*net.TCPConn)
	if !ok {
		return Info{}, errNotTCP
	}
	rc, err := tc.SyscallConn()
	if err != nil {
		return Info{}, err
	}
	var ti *unix.TCPInfo
	var serr error
	if err := rc.Control(func(fd uintptr) {
		ti, serr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	}); err != nil {
		return Info{}, err
	}
	if serr != nil {
		return Info{}, serr
	}
	ms := func(v uint32) time.Duration { return time.Duration(v) * time.Millisecond }
	us := func(v uint32) time.Duration { return time.Duration(v) * time.Microsecond }
	return Info{
		State: stateName(ti.State), RTT: us(ti.Rtt), RTO: us(ti.Rto),
		Unacked: ti.Unacked, Lost: ti.Lost, Retransmits: ti.Retransmits, Backoff: ti.Backoff,
		TotalRetrans: ti.Total_retrans,
		LastDataSent: ms(ti.Last_data_sent), LastDataRecv: ms(ti.Last_data_recv), LastAckRecv: ms(ti.Last_ack_recv),
	}, nil
}
