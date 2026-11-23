package netfwd

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
)

func pgALPN(postgres bool) []string {
	if postgres {
		return []string{"postgresql"}
	}
	return nil
}

// PostgreSQL's pre-TLS packets: 8 bytes, a length of 8 and a request code where the protocol
// version would be.
const (
	pgSSLRequest    = 80877103
	pgGSSENCRequest = 80877104
	// pgNegotiationMax bounds the packets read: GSSENCRequest, then SSLRequest, one to spare.
	pgNegotiationMax = 3
)

// replayConn gives back bytes already read from the connection before reading it again.
type replayConn struct {
	net.Conn
	pre []byte
}

func (c *replayConn) Read(p []byte) (int, error) {
	if len(c.pre) > 0 {
		n := copy(p, c.pre)
		c.pre = c.pre[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}

// pgTLSRequired is an ErrorResponse (SQLSTATE 28000) for a client that asked for no TLS.
var pgTLSRequired = func() []byte {
	body := []byte("SFATAL\x00VFATAL\x00C28000\x00MSSL connection is required\x00\x00")
	out := make([]byte, 5, 5+len(body))
	out[0] = 'E'
	binary.BigEndian.PutUint32(out[1:], uint32(len(body)+4))
	return append(out, body...)
}()

// negotiatePostgres runs PostgreSQL's TLS negotiation on c and returns the connection to hand to
// the TLS server. A client that starts a TLS handshake right away (direct negotiation, first
// byte 0x16) is passed on as it is, the byte replayed. Otherwise 8-byte packets are read: an
// SSLRequest is answered 'S'; a GSSENCRequest 'N' (no GSS encryption), after which the client
// sends its SSLRequest; anything else (a plaintext StartupMessage, a CancelRequest in the clear)
// is refused: external access is TLS-only, so nothing is ever forwarded unencrypted. Exactly 8
// bytes are consumed per packet, so what a client pipelines behind its SSLRequest lands in the
// TLS handshake and fails it instead of reaching the server.
func negotiatePostgres(c net.Conn) (net.Conn, error) {
	var pkt [8]byte
	if _, err := io.ReadFull(c, pkt[:1]); err != nil {
		return nil, err
	}
	if pkt[0] == 0x16 { // a TLS record: direct negotiation
		return &replayConn{Conn: c, pre: []byte{pkt[0]}}, nil
	}
	have := 1
	for range pgNegotiationMax {
		if _, err := io.ReadFull(c, pkt[have:]); err != nil {
			return nil, err
		}
		have = 0
		if binary.BigEndian.Uint32(pkt[:4]) != 8 {
			_, _ = c.Write(pgTLSRequired)
			return nil, errors.New("not a TLS negotiation packet")
		}
		switch binary.BigEndian.Uint32(pkt[4:]) {
		case pgSSLRequest:
			if _, err := c.Write([]byte{'S'}); err != nil {
				return nil, err
			}
			return c, nil
		case pgGSSENCRequest:
			if _, err := c.Write([]byte{'N'}); err != nil {
				return nil, err
			}
		default:
			_, _ = c.Write(pgTLSRequired)
			return nil, errors.New("plaintext PostgreSQL startup refused")
		}
	}
	return nil, errors.New("too many negotiation packets")
}
