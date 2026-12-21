// Package tcpstat reads the kernel's view of a TCP connection and logs when the data this
// process sent stops being acknowledged. gRPC turns its keepalive timeout into TCP_USER_TIMEOUT,
// so the kernel aborts such a connection without either side saying why; these samples say
// which direction of the path was lost.
package tcpstat

import (
	"errors"
	"time"
)

// Info is the kernel's view of one TCP connection (Linux TCP_INFO).
type Info struct {
	State       string // "established", "close_wait", "close", ...
	RTT, RTO    time.Duration
	Unacked     uint32 // segments sent, not yet acknowledged
	Lost        uint32
	Retransmits uint8 // RTO retransmissions of the oldest unacknowledged segment; 0 once new data is acknowledged
	Backoff     uint8
	// TotalRetrans counts retransmitted segments over the connection's life.
	TotalRetrans uint32
	// Time since the last data sent, data received and ACK-flagged segment received. The last
	// one is not "our data was acknowledged": any incoming segment with the ACK flag moves it,
	// including the peer's data whose ack number does not cover ours.
	LastDataSent, LastDataRecv, LastAckRecv time.Duration
}

var errNotTCP = errors.New("tcpstat: not a *net.TCPConn")

var stateNames = [...]string{
	1: "established", 2: "syn_sent", 3: "syn_recv", 4: "fin_wait1", 5: "fin_wait2",
	6: "time_wait", 7: "close", 8: "close_wait", 9: "last_ack", 10: "listen", 11: "closing",
}

func stateName(n uint8) string {
	if int(n) < len(stateNames) && stateNames[n] != "" {
		return stateNames[n]
	}
	return "unknown"
}
