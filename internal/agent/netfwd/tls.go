package netfwd

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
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
			NextProtos: pgALPN(t.postgres),
			// The first step after a complete ClientHello: before the key exchange, and the only
			// one that a resumed session goes through as well.
			GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				return nil, takeSlot(h)
			},
			GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) {
				// Asking the client for another key share gave the slot back.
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

// slotConn holds one of the forwarder's handshake slots from the moment the server starts its
// own flight until that flight goes out (or the handshake ends).
type slotConn struct {
	net.Conn
	slots chan struct{}
	held  atomic.Bool
}

func takeSlot(h *tls.ClientHelloInfo) error {
	if s, ok := h.Conn.(*slotConn); ok {
		return s.acquire(h.Context())
	}
	return nil
}

// acquire is called once the ClientHello is complete. A slot taken any earlier would be held for
// as long as a client cared to stay silent, and a few of them would shut out every TLS port of
// the node.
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

// Write releases the slot first: the flight is computed, and waiting for the client is free.
func (c *slotConn) Write(p []byte) (int, error) {
	c.release()
	return c.Conn.Write(p)
}

// handshake runs the server side of the TLS handshake on c within the handshake timeout, with
// at most MaxHandshakes server flights being computed at a time across the forwarder.
func (r *route) handshake(c *net.TCPConn) (*tls.Conn, bool) {
	t := r.tls
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(t.timeout.Load()))
	defer cancel()
	var nc net.Conn = c
	if t.postgres {
		_ = c.SetDeadline(time.Now().Add(time.Duration(t.timeout.Load())))
		pc, err := negotiatePostgres(c)
		_ = c.SetDeadline(time.Time{})
		if err != nil {
			r.f.cfg.Log.Debug("forwarder postgres negotiation", "route", r.key, "err", err)
			return nil, false
		}
		nc = pc
	}
	slot := &slotConn{Conn: nc, slots: r.f.handshakes}
	defer slot.release()
	tc := tls.Server(slot, t.config)
	if err := tc.HandshakeContext(ctx); err != nil {
		r.f.cfg.Log.Debug("forwarder TLS handshake", "route", r.key, "err", err)
		return nil, false
	}
	return tc, true
}
