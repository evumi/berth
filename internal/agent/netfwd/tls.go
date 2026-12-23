package netfwd

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// defaultClientHelloTimeout bounds how long a socket may stay silent before sending its
	// initial ClientHello (or Postgres negotiation / follow-up handshake flight), so stalled
	// sockets do not hold pending handshake slots for the full HandshakeTimeout.
	defaultClientHelloTimeout = 3 * time.Second

	tlsMaxRecordPayload     = 16384
	tlsMaxCiphertextPayload = 16384 + 2048
	tlsMaxHandshakeMsg      = 65536
	tlsMaxHandshakeRecords  = 64
	tlsMaxUselessRecords    = 16
)

// clientHelloTimeout is a package var so tests can tighten the pre-ClientHello deadline.
var clientHelloTimeout = defaultClientHelloTimeout

// helloRetryRequestRandom is RFC 8446 §4.1.3 SHA-256("HelloRetryRequest"): Go's TLS 1.3
// server writes this fixed Random in ServerHello when issuing a HelloRetryRequest.
var helloRetryRequestRandom = []byte{
	0xCF, 0x21, 0xAD, 0x74, 0xE5, 0x9A, 0x61, 0x11,
	0xBE, 0x1D, 0x8C, 0x02, 0x1E, 0x65, 0xB8, 0x91,
	0xC2, 0xA2, 0x11, 0x16, 0x7A, 0xBB, 0x8C, 0x5E,
	0x07, 0x9E, 0x09, 0xE2, 0xC8, 0xA8, 0x33, 0x9C,
}

var (
	errUnexpectedTLSRecord = errors.New("netfwd: unexpected TLS handshake record")
	errFragmentedTLSRecord = errors.New("netfwd: overly fragmented TLS handshake message")
)

// TLSSpec is a TLS route's certificate (database external access, ARCHITECTURE §14). The same
// policy the HAProxy proxy used: TLS 1.2 or newer, no client certificates, the server's own
// cipher suite order (Go's defaults: ECDHE with AES-GCM or ChaCha20-Poly1305 first).
//
// The key is memory only: it never reaches a handoff state or a file, so a route restored from
// a handover accepts nothing until Apply supplies the certificate again.
type TLSSpec struct {
	CertPEM []byte `json:"-"` // leaf first, then any intermediates
	KeyPEM  []byte `json:"-"`
	// HandshakeTimeout bounds a client's handshake, from accept (waiting for a handshake slot
	// included), 10 s.
	HandshakeTimeout time.Duration `json:"-"`
	// Postgres makes the listener speak PostgreSQL's TLS negotiation: the client first sends an
	// SSLRequest (or GSSENCRequest, refused) in the clear and the server answers 'S' before the
	// handshake, or the client starts TLS at once with ALPN "postgresql" (PostgreSQL 17 direct
	// negotiation). A plaintext startup is refused with an error, never forwarded. It is not a
	// secret and survives a handover.
	Postgres bool `json:"postgres,omitempty"`
}

// stripTLS is what a route keeps of its spec: the marker that it is a TLS route.
func stripTLS(t *TLSSpec) *TLSSpec {
	if t == nil {
		return nil
	}
	return &TLSSpec{Postgres: t.Postgres}
}

// tlsState is a TLS route's current certificate.
type tlsState struct {
	cert    atomic.Pointer[tls.Certificate]
	pem     atomic.Pointer[[]byte] // CertPEM+KeyPEM of cert, to skip reparsing an unchanged one
	timeout atomic.Int64
	// postgres: the route negotiates TLS the PostgreSQL way (TLSSpec.Postgres), fixed for the
	// life of the route (a change reopens the listener).
	postgres bool
	config   *tls.Config

	once  sync.Once
	ready chan struct{} // closed once a certificate is loaded
}

func newTLSState(s RouteSpec) (*tlsState, error) {
	t := &tlsState{ready: make(chan struct{}), postgres: s.TLS.Postgres}
	if err := t.set(s); err != nil {
		return nil, err
	}
	return t, nil
}

// set loads s's certificate. One without a key keeps the current certificate (the agent
// restarted and has not been sent the key again); an invalid one is an error and keeps it too.
func (t *tlsState) set(s RouteSpec) error {
	spec := s.TLS
	d := spec.HandshakeTimeout
	if d <= 0 {
		d = 10 * time.Second
	}
	t.timeout.Store(int64(d))
	if len(spec.KeyPEM) == 0 {
		if t.cert.Load() == nil {
			return fmt.Errorf("netfwd: route %s: no TLS certificate", s.Key)
		}
		return nil
	}
	both := append(append([]byte(nil), spec.CertPEM...), spec.KeyPEM...)
	if old := t.pem.Load(); old != nil && bytes.Equal(*old, both) {
		clear(both)
		return nil
	}
	cert, err := tls.X509KeyPair(spec.CertPEM, spec.KeyPEM)
	if err != nil {
		clear(both)
		// The parse error can quote neither the key nor the certificate: name the route only.
		return fmt.Errorf("netfwd: route %s: invalid TLS certificate or key", s.Key)
	}
	t.cert.Store(&cert)
	t.pem.Store(&both)
	t.once.Do(func() {
		t.config = &tls.Config{
			MinVersion: tls.VersionTLS12,
			// Fast key exchanges only (excludes slow P-384/P-521/SecP384r1MLKEM1024 CPU amplification).
			CurvePreferences: []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256},
			NextProtos:       pgALPN(t.postgres),
			// The first step after a complete ClientHello: before the key exchange, and the only
			// one that a resumed session goes through as well.
			GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				return nil, onClientHello(h)
			},
			GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
				if err := takeSlot(h); err != nil {
					return nil, err
				}
				if c := t.cert.Load(); c != nil {
					return c, nil
				}
				return nil, errors.New("no certificate")
			},
		}
		close(t.ready)
	})
	return nil
}

// wait blocks until a certificate is loaded (true) or the route closes (false): until then new
// connections wait in the kernel's accept queue.
func (t *tlsState) wait(closed <-chan struct{}) bool {
	select {
	case <-t.ready:
		return true
	default:
	}
	select {
	case <-t.ready:
		return true
	case <-closed:
		return false
	}
}

type awaitStage uint8

const (
	awaitNone awaitStage = iota
	awaitHRRClientHello
	awaitTLS12ClientFlight
)

// slotConn holds one of the forwarder's handshake slots across every server crypto flight
// (initial flight, TLS 1.3 post-HRR key exchange/PSK resumption, and TLS 1.2 ClientKeyExchange),
// while releasing the slot whenever waiting on network reads from the client.
type slotConn struct {
	net.Conn
	slots           chan struct{}
	ctx             context.Context
	overallDeadline time.Time
	helloTimeout    time.Duration

	held  atomic.Bool
	done  atomic.Bool
	await awaitStage
	rxBuf []byte
}

func onClientHello(h *tls.ClientHelloInfo) error {
	if s, ok := h.Conn.(*slotConn); ok {
		if err := h.Context().Err(); err != nil {
			return err
		}
		_ = s.Conn.SetDeadline(s.overallDeadline)
		return s.acquire(h.Context())
	}
	return nil
}

func takeSlot(h *tls.ClientHelloInfo) error {
	if s, ok := h.Conn.(*slotConn); ok {
		return s.acquire(h.Context())
	}
	return nil
}

// acquire is called once the client's handshake flight is complete in memory. A slot taken any
// earlier would be held for as long as a client cared to stay silent, and a few of them would
// shut out every TLS port of the node.
func (c *slotConn) acquire(ctx context.Context) error {
	if c.held.Load() {
		return nil
	}
	select {
	case c.slots <- struct{}{}:
		c.held.Store(true)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *slotConn) release() {
	if c.held.CompareAndSwap(true, false) {
		<-c.slots
	}
}

func (c *slotConn) Read(p []byte) (int, error) {
	if len(c.rxBuf) > 0 {
		n := copy(p, c.rxBuf)
		c.rxBuf = c.rxBuf[n:]
		if len(c.rxBuf) == 0 {
			c.rxBuf = nil
		}
		return n, nil
	}
	if c.done.Load() || c.await == awaitNone {
		return c.Conn.Read(p)
	}
	stage := c.await
	c.await = awaitNone
	// Read the entire expected client flight into rxBuf BEFORE acquiring a CPU slot, so a
	// slow client after HRR or ServerHelloDone cannot hold a MaxHandshakes slot, while the
	// follow-up serverSharedSecret / checkForResumption / processClientKeyExchange cannot run
	// without acquiring one. Any unexpected record aborts immediately without a slot.
	var err error
	switch stage {
	case awaitHRRClientHello:
		err = c.readHandshakeMsg(0x01, true)
	case awaitTLS12ClientFlight:
		err = c.readTLS12ClientFlight()
	}
	if err != nil {
		c.rxBuf = nil
		return 0, err
	}
	if err := c.ctx.Err(); err != nil {
		c.rxBuf = nil
		return 0, err
	}
	_ = c.Conn.SetDeadline(c.overallDeadline)
	if err := c.acquire(c.ctx); err != nil {
		c.rxBuf = nil
		return 0, err
	}
	n := copy(p, c.rxBuf)
	c.rxBuf = c.rxBuf[n:]
	if len(c.rxBuf) == 0 {
		c.rxBuf = nil
	}
	return n, nil
}

// Write releases the slot first: the flight is computed, and waiting for the client (or a
// blocked TCP write) is free. If the flight triggers a second crypto round (TLS 1.3 HRR or
// TLS 1.2 ServerHelloDone), Read will buffer the client's next flight and re-acquire a slot
// before tls.Conn performs key exchange or PSK resumption.
func (c *slotConn) Write(p []byte) (int, error) {
	if c.done.Load() {
		return c.Conn.Write(p)
	}
	hrr := isHelloRetryRequest(p)
	tls12Full := !hrr && isTLS12ServerHelloDoneFlight(p)
	c.release()
	if hrr {
		c.await = awaitHRRClientHello
		_ = c.Conn.SetReadDeadline(minTime(c.overallDeadline, time.Now().Add(c.helloTimeout)))
	} else if tls12Full {
		c.await = awaitTLS12ClientFlight
		_ = c.Conn.SetReadDeadline(minTime(c.overallDeadline, time.Now().Add(c.helloTimeout)))
	}
	return c.Conn.Write(p)
}

func (c *slotConn) readRecordInto(maxPayload int) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(c.Conn, hdr[:]); err != nil {
		return 0, nil, err
	}
	recLen := int(hdr[3])<<8 | int(hdr[4])
	if recLen > maxPayload {
		return 0, nil, errUnexpectedTLSRecord
	}
	c.rxBuf = append(c.rxBuf, hdr[:]...)
	start := len(c.rxBuf)
	var buf [2048]byte
	rem := recLen
	for rem > 0 {
		n, err := c.Conn.Read(buf[:min(rem, len(buf))])
		if n > 0 {
			c.rxBuf = append(c.rxBuf, buf[:n]...)
			rem -= n
		}
		if err != nil {
			return 0, nil, err
		}
	}
	return hdr[0], c.rxBuf[start : start+recLen], nil
}

func (c *slotConn) readHandshakeMsg(wantType byte, allowLeadingCCS bool) error {
	var (
		useless int
		records int
		hsHdr   [4]byte
		hsHave  int
		hsNeed  = -1
	)
	for {
		typ, payload, err := c.readRecordInto(tlsMaxRecordPayload)
		if err != nil {
			return err
		}
		if allowLeadingCCS && hsHave == 0 && typ == 0x14 && len(payload) == 1 && payload[0] == 1 {
			useless++
			if useless > tlsMaxUselessRecords {
				return errUnexpectedTLSRecord
			}
			continue
		}
		if typ != 0x16 {
			return errUnexpectedTLSRecord
		}
		if len(payload) == 0 {
			useless++
			if useless > tlsMaxUselessRecords {
				return errUnexpectedTLSRecord
			}
			continue
		}
		records++
		if records > tlsMaxHandshakeRecords {
			return errFragmentedTLSRecord
		}
		if hsHave < 4 {
			n := copy(hsHdr[hsHave:], payload)
			hsHave += n
			if hsHave == 4 {
				if hsHdr[0] != wantType {
					return errUnexpectedTLSRecord
				}
				msgLen := int(hsHdr[1])<<16 | int(hsHdr[2])<<8 | int(hsHdr[3])
				if msgLen > tlsMaxHandshakeMsg {
					return errUnexpectedTLSRecord
				}
				hsNeed = 4 + msgLen
			}
			hsHave += len(payload) - n
		} else {
			hsHave += len(payload)
		}
		if hsNeed >= 0 && hsHave >= hsNeed {
			return nil
		}
	}
}

func (c *slotConn) readTLS12ClientFlight() error {
	// ClientKeyExchange (0x10), then ChangeCipherSpec (0x14: [1]), then encrypted Finished (0x16).
	if err := c.readHandshakeMsg(0x10, false); err != nil {
		return err
	}
	typ, payload, err := c.readRecordInto(1)
	if err != nil {
		return err
	}
	if typ != 0x14 || len(payload) != 1 || payload[0] != 1 {
		return errUnexpectedTLSRecord
	}
	typ, payload, err = c.readRecordInto(tlsMaxCiphertextPayload)
	if err != nil {
		return err
	}
	if typ != 0x16 || len(payload) == 0 {
		return errUnexpectedTLSRecord
	}
	return nil
}

// isHelloRetryRequest reports whether p begins with a TLS 1.3 HelloRetryRequest ServerHello.
func isHelloRetryRequest(p []byte) bool {
	if len(p) < 43 || p[0] != 0x16 || p[5] != 0x02 {
		return false
	}
	recLen := int(p[3])<<8 | int(p[4])
	if recLen < 38 || 5+recLen > len(p) {
		return false
	}
	return bytes.Equal(p[11:43], helloRetryRequestRandom)
}

// isTLS12ServerHelloDoneFlight reports whether p is a TLS 1.2 full-handshake server flight
// (all 0x16 Handshake records starting with ServerHello and ending with ServerHelloDone).
func isTLS12ServerHelloDoneFlight(p []byte) bool {
	if len(p) < 9 || p[0] != 0x16 || p[5] != 0x02 {
		return false
	}
	var lastPayload []byte
	for off := 0; off < len(p); {
		if off+5 > len(p) || p[off] != 0x16 {
			return false
		}
		recLen := int(p[off+3])<<8 | int(p[off+4])
		end := off + 5 + recLen
		if end > len(p) {
			return false
		}
		lastPayload = p[off+5 : end]
		off = end
	}
	return len(lastPayload) >= 4 &&
		lastPayload[len(lastPayload)-4] == 0x0e &&
		lastPayload[len(lastPayload)-3] == 0x00 &&
		lastPayload[len(lastPayload)-2] == 0x00 &&
		lastPayload[len(lastPayload)-1] == 0x00
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// handshake runs the server side of the TLS handshake on c within the handshake timeout, with
// at most MaxPendingHandshakes total handshakes in flight and at most MaxHandshakes server
// crypto flights being computed at a time across the forwarder.
func (r *route) handshake(c net.Conn) (*tls.Conn, bool) {
	if r.f.pendingHandshakes != nil {
		select {
		case r.f.pendingHandshakes <- struct{}{}:
			defer func() { <-r.f.pendingHandshakes }()
		default:
			r.f.cfg.Log.Debug("forwarder TLS pending handshake limit reached", "route", r.key)
			return nil, false
		}
	}
	t := r.tls
	timeout := time.Duration(t.timeout.Load())
	now := time.Now()
	overallDeadline := now.Add(timeout)
	helloLimit := min(timeout, clientHelloTimeout)
	ctx, cancel := context.WithDeadline(context.Background(), overallDeadline)
	defer cancel()

	_ = c.SetDeadline(now.Add(helloLimit))
	var nc net.Conn = c
	if t.postgres {
		pc, err := negotiatePostgres(c)
		if err != nil {
			r.f.cfg.Log.Debug("forwarder postgres negotiation", "route", r.key, "err", err)
			return nil, false
		}
		nc = pc
		_ = nc.SetDeadline(minTime(overallDeadline, time.Now().Add(helloLimit)))
	}
	slot := &slotConn{
		Conn:            nc,
		slots:           r.f.handshakes,
		ctx:             ctx,
		overallDeadline: overallDeadline,
		helloTimeout:    helloLimit,
	}
	defer slot.release()
	tc := tls.Server(slot, t.config)
	if err := tc.HandshakeContext(ctx); err != nil {
		r.f.cfg.Log.Debug("forwarder TLS handshake", "route", r.key, "err", err)
		return nil, false
	}
	slot.done.Store(true)
	slot.release()
	_ = c.SetDeadline(time.Time{})
	return tc, true
}
