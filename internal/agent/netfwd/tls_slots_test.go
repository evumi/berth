package netfwd

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Connections that never start a handshake must not keep other clients, of this port or of
// another tenant's, from completing one.
func TestTLSSilentClientsDoNotHoldHandshakeSlots(t *testing.T) {
	m0 := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast, MaxHandshakes: 1})
	defer f.Close()
	idle, busy := freeAddr(t), freeAddr(t)
	c, k, pool := testCert(t, "one")
	route := func(key string, l netip.AddrPort, pg bool) RouteSpec {
		return RouteSpec{Key: key, Listen: l, Backends: []netip.AddrPort{m0.addr()},
			TLS: &TLSSpec{CertPEM: c, KeyPEM: k, HandshakeTimeout: 30 * time.Second, Postgres: pg}}
	}
	if err := f.Apply([]RouteSpec{route("a", idle, true), route("b", busy, false)}); err != nil {
		t.Fatal(err)
	}
	// One says nothing; one stops halfway through its first TLS record.
	for _, hello := range [][]byte{nil, {0x16, 0x03, 0x01, 0x00, 0xff, 0x01}} {
		s, err := net.Dial("tcp", idle.String())
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := s.Write(hello); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		tc, err := dialTLS(busy, pool, 0)
		if err == nil {
			err = echo(t, tc, "in")
			tc.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the handshake waited behind clients that never sent theirs")
	}
}

// A resumed session skips the certificate but not the key exchange.
func TestTLSResumedHandshakeTakesASlot(t *testing.T) {
	m0 := newFakeRedis(t, "master", "")
	f := New(Config{Timing: fast, MaxHandshakes: 1})
	defer f.Close()
	l := freeAddr(t)
	c, k, pool := testCert(t, "one")
	if err := f.Apply([]RouteSpec{{Key: "k", Listen: l, Backends: []netip.AddrPort{m0.addr()}, TLS: &TLSSpec{CertPEM: c, KeyPEM: k}}}); err != nil {
		t.Fatal(err)
	}
	cfg := &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", ClientSessionCache: tls.NewLRUClientSessionCache(1)}
	dial := func() *tls.Conn {
		t.Helper()
		tc, err := tls.Dial("tcp", l.String(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tc.Close() })
		if err := echo(t, tc, "in"); err != nil { // reads the session ticket along the way
			t.Fatal(err)
		}
		return tc
	}
	dial()
	f.handshakes <- struct{}{}
	free := time.AfterFunc(150*time.Millisecond, func() { <-f.handshakes })
	defer free.Stop()
	start := time.Now()
	resumed := dial()
	if !resumed.ConnectionState().DidResume {
		t.Fatal("the second session was not resumed")
	}
	if waited := time.Since(start); waited < 150*time.Millisecond {
		t.Fatalf("the resumed handshake did not wait for a slot (%v)", waited)
	}
	waitFor(t, "the slots to come back", time.Second, func() bool { return len(f.handshakes) == 0 })
}

type memPipeAddr struct{}

func (memPipeAddr) Network() string { return "mem" }
func (memPipeAddr) String() string  { return "mem" }

type memPipeBuf struct {
	mu     sync.Mutex
	buf    []byte
	closed bool
	notify chan struct{}
}

func newMemPipeBuf() *memPipeBuf {
	return &memPipeBuf{notify: make(chan struct{})}
}

func (b *memPipeBuf) write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, io.ErrClosedPipe
	}
	b.buf = append(b.buf, p...)
	close(b.notify)
	b.notify = make(chan struct{})
	return len(p), nil
}

func (b *memPipeBuf) close() {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.notify)
	}
	b.mu.Unlock()
}

// memPipeConn is a buffered full-duplex in-memory net.Conn (like TCP socket buffers, avoiding
// net.Pipe's zero-buffer deadlock on simultaneous TLS 1.3 HRR dummy CCS + ClientHello2 writes).
type memPipeConn struct {
	r, w      *memPipeBuf
	mu        sync.Mutex
	rDeadline time.Time
	wDeadline time.Time
	rWake     chan struct{}
	closed    atomic.Bool
}

func memPipe() (net.Conn, net.Conn) {
	a2b, b2a := newMemPipeBuf(), newMemPipeBuf()
	a := &memPipeConn{r: b2a, w: a2b, rWake: make(chan struct{})}
	b := &memPipeConn{r: a2b, w: b2a, rWake: make(chan struct{})}
	return a, b
}

func (c *memPipeConn) Read(p []byte) (int, error) {
	for {
		c.r.mu.Lock()
		if len(c.r.buf) > 0 {
			n := copy(p, c.r.buf)
			c.r.buf = c.r.buf[n:]
			c.r.mu.Unlock()
			return n, nil
		}
		if c.r.closed || c.closed.Load() {
			c.r.mu.Unlock()
			return 0, io.EOF
		}
		notify := c.r.notify
		c.r.mu.Unlock()

		c.mu.Lock()
		dl := c.rDeadline
		wake := c.rWake
		c.mu.Unlock()

		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer := time.NewTimer(d)
			select {
			case <-notify:
				timer.Stop()
			case <-wake:
				timer.Stop()
			case <-timer.C:
				return 0, os.ErrDeadlineExceeded
			}
		} else {
			select {
			case <-notify:
			case <-wake:
			}
		}
	}
}

func (c *memPipeConn) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	c.mu.Lock()
	dl := c.wDeadline
	c.mu.Unlock()
	if !dl.IsZero() && !time.Now().Before(dl) {
		return 0, os.ErrDeadlineExceeded
	}
	return c.w.write(p)
}

func (c *memPipeConn) Close() error {
	c.closed.Store(true)
	c.r.close()
	c.w.close()
	c.mu.Lock()
	close(c.rWake)
	c.rWake = make(chan struct{})
	c.mu.Unlock()
	return nil
}

func (c *memPipeConn) LocalAddr() net.Addr  { return memPipeAddr{} }
func (c *memPipeConn) RemoteAddr() net.Addr { return memPipeAddr{} }

func (c *memPipeConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.rDeadline = t
	close(c.rWake)
	c.rWake = make(chan struct{})
	c.mu.Unlock()
	return nil
}

func (c *memPipeConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.wDeadline = t
	c.mu.Unlock()
	return nil
}

func (c *memPipeConn) SetDeadline(t time.Time) error {
	_ = c.SetWriteDeadline(t)
	return c.SetReadDeadline(t)
}

func newTestTLSRoute(t *testing.T, cfg Config, timeout time.Duration) (*Forwarder, *route, *x509.CertPool) {
	t.Helper()
	c, k, pool := testCert(t, "one")
	f := New(cfg)
	t.Cleanup(f.Close)
	ts, err := newTLSState(RouteSpec{
		Key: "k",
		TLS: &TLSSpec{CertPEM: c, KeyPEM: k, HandshakeTimeout: timeout},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, &route{f: f, key: "k", tls: ts}, pool
}

// flightGateConn wraps the server side of a net.Pipe: when the server writes a message matching
// trigger (e.g. TLS 1.3 HRR or TLS 1.2 ServerHelloDone), it closes triggered and pauses the next
// Read until allowRead closes, letting tests inspect slot state between flights deterministically.
type flightGateConn struct {
	net.Conn
	trigger   func([]byte) bool
	triggered chan struct{}
	allowRead chan struct{}
	once      sync.Once
	mu        sync.Mutex
	gateNext  bool
}

func (g *flightGateConn) Write(p []byte) (int, error) {
	if g.trigger(p) {
		g.mu.Lock()
		g.gateNext = true
		g.mu.Unlock()
		g.once.Do(func() { close(g.triggered) })
	}
	return g.Conn.Write(p)
}

func (g *flightGateConn) Read(p []byte) (int, error) {
	g.mu.Lock()
	gate := g.gateNext
	if gate {
		g.gateNext = false
	}
	g.mu.Unlock()
	if gate {
		<-g.allowRead
	}
	return g.Conn.Read(p)
}

// Excess stalled pre-ClientHello connections must be rejected immediately once
// MaxPendingHandshakes is reached instead of piling up to MaxConns.
func TestTLSPendingHandshakeCapRejectsExcess(t *testing.T) {
	f, r, pool := newTestTLSRoute(t, Config{MaxHandshakes: 2, MaxPendingHandshakes: 3}, 5*time.Second)

	stalled := make([]net.Conn, 3)
	done := make([]chan bool, 3)
	for i := range 3 {
		cli, srv := memPipe()
		stalled[i] = cli
		done[i] = make(chan bool, 1)
		go func(c net.Conn, ch chan bool) {
			tc, ok := r.handshake(c)
			if ok {
				tc.Close()
			} else {
				c.Close()
			}
			ch <- ok
		}(srv, done[i])
	}
	defer func() {
		for i, c := range stalled {
			if c != nil {
				c.Close()
				<-done[i]
			}
		}
	}()

	waitFor(t, "pending slots filled", time.Second, func() bool { return len(f.pendingHandshakes) == 3 })
	if n := len(f.handshakes); n != 0 {
		t.Fatalf("silent connections held %d CPU handshake slots, want 0", n)
	}

	// 4th connection must fail fast without waiting for HandshakeTimeout.
	cli4, srv4 := memPipe()
	defer cli4.Close()
	start := time.Now()
	tc, ok := r.handshake(srv4)
	_ = srv4.Close()
	if ok || tc != nil {
		t.Fatal("4th connection succeeded past MaxPendingHandshakes")
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("excess pending handshake blocked for %v instead of failing fast", d)
	}

	// Closing one stalled connection frees a pending slot so a real TLS 1.3 handshake succeeds.
	stalled[0].Close()
	stalled[0] = nil
	<-done[0]
	waitFor(t, "pending slot freed", time.Second, func() bool { return len(f.pendingHandshakes) == 2 })

	cli, srv := memPipe()
	srvDone := make(chan bool, 1)
	go func() {
		tc, ok := r.handshake(srv)
		if ok {
			_, _ = io.WriteString(tc, "ok")
			tc.Close()
		} else {
			srv.Close()
		}
		srvDone <- ok
	}()
	c := tls.Client(cli, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"})
	if err := c.Handshake(); err != nil {
		c.Close()
		t.Fatalf("handshake after pending slot freed: %v", err)
	}
	var buf [2]byte
	if _, err := io.ReadFull(c, buf[:]); err != nil || string(buf[:]) != "ok" {
		c.Close()
		t.Fatalf("read after handshake: %q %v", buf[:], err)
	}
	c.Close()
	if !<-srvDone {
		t.Fatal("server handshake returned false")
	}
}

// Idle sockets that never send ClientHello time out at the tight pre-ClientHello deadline, while
// clients that sent ClientHello and wait in the MaxHandshakes queue keep the full HandshakeTimeout.
func TestTLSPreClientHelloDeadline(t *testing.T) {
	old := clientHelloTimeout
	clientHelloTimeout = 120 * time.Millisecond
	t.Cleanup(func() { clientHelloTimeout = old })

	f, r, pool := newTestTLSRoute(t, Config{MaxHandshakes: 1, MaxPendingHandshakes: 4}, 5*time.Second)

	// Silent socket times out well before HandshakeTimeout (5s).
	cliSilent, srvSilent := memPipe()
	defer cliSilent.Close()
	start := time.Now()
	if tc, ok := r.handshake(srvSilent); ok {
		tc.Close()
		t.Fatal("silent socket succeeded")
	}
	_ = srvSilent.Close()
	if d := time.Since(start); d >= time.Second {
		t.Fatalf("silent pre-ClientHello took %v, expected ~%v", d, clientHelloTimeout)
	}
	if len(f.pendingHandshakes) != 0 || len(f.handshakes) != 0 {
		t.Fatalf("leaked slots: pending=%d cpu=%d", len(f.pendingHandshakes), len(f.handshakes))
	}

	// Active client that sends ClientHello immediately survives waiting in MaxHandshakes past clientHelloTimeout.
	f.handshakes <- struct{}{}
	free := time.AfterFunc(220*time.Millisecond, func() { <-f.handshakes })
	defer free.Stop()

	cli, srv := memPipe()
	srvDone := make(chan bool, 1)
	go func() {
		tc, ok := r.handshake(srv)
		if ok {
			_, _ = io.WriteString(tc, "ok")
			tc.Close()
		} else {
			srv.Close()
		}
		srvDone <- ok
	}()
	c := tls.Client(cli, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1"})
	if err := c.Handshake(); err != nil {
		c.Close()
		t.Fatalf("queued client failed during slot wait: %v", err)
	}
	var buf [2]byte
	if _, err := io.ReadFull(c, buf[:]); err != nil {
		c.Close()
		t.Fatal(err)
	}
	c.Close()
	if !<-srvDone {
		t.Fatal("server handshake failed")
	}
}

// TLS 1.3 HelloRetryRequest (both full handshake and PSK session resumption where GetCertificate
// is never invoked) must release the MaxHandshakes slot while waiting for the 2nd ClientHello and
// re-acquire it before executing 2nd-flight key exchange (serverSharedSecret) and checkForResumption.
func TestTLSHRRFullAndPSKResumptionGatedByMaxHandshakes(t *testing.T) {
	f, r, pool := newTestTLSRoute(t, Config{MaxHandshakes: 1, MaxPendingHandshakes: 8}, 5*time.Second)

	// Prime a TLS 1.3 session ticket in cache (Go clients read NewSessionTicket on first Read).
	cache := tls.NewLRUClientSessionCache(4)
	{
		cli, srv := memPipe()
		srvDone := make(chan bool, 1)
		go func() {
			tc, ok := r.handshake(srv)
			if ok {
				_, _ = io.WriteString(tc, "x")
				tc.Close()
			} else {
				srv.Close()
			}
			srvDone <- ok
		}()
		c := tls.Client(cli, &tls.Config{
			RootCAs:            pool,
			ServerName:         "127.0.0.1",
			MinVersion:         tls.VersionTLS13,
			ClientSessionCache: cache,
		})
		if err := c.Handshake(); err != nil {
			c.Close()
			t.Fatalf("seed handshake: %v", err)
		}
		var b [1]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			c.Close()
			t.Fatalf("seed read ticket: %v", err)
		}
		c.Close()
		if !<-srvDone {
			t.Fatal("seed server handshake failed")
		}
	}

	for _, tc := range []struct {
		name       string
		wantResume bool
		cache      tls.ClientSessionCache
	}{
		{name: "full_HRR", wantResume: false, cache: nil},
		{name: "PSK_resumption_HRR", wantResume: true, cache: cache},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli, srv := memPipe()
			gate := &flightGateConn{
				Conn:      srv,
				trigger:   isHelloRetryRequest,
				triggered: make(chan struct{}),
				allowRead: make(chan struct{}),
			}
			srvDone := make(chan bool, 1)
			go func() {
				sconn, ok := r.handshake(gate)
				if ok {
					_, _ = io.WriteString(sconn, "y")
					sconn.Close()
				} else {
					gate.Close()
				}
				srvDone <- ok
			}()

			// SecP256r1MLKEM768 sorts before X25519 in Go's client preference order, so the client
			// sends only a SecP256r1MLKEM768 key share. Our server enables only X25519MLKEM768,
			// X25519, and CurveP256, guaranteeing a real TLS 1.3 HelloRetryRequest for X25519.
			clientConn := tls.Client(cli, &tls.Config{
				RootCAs:            pool,
				ServerName:         "127.0.0.1",
				MinVersion:         tls.VersionTLS13,
				CurvePreferences:   []tls.CurveID{tls.SecP256r1MLKEM768, tls.X25519},
				ClientSessionCache: tc.cache,
			})
			cliDone := make(chan error, 1)
			go func() {
				err := clientConn.Handshake()
				if err == nil {
					var b [1]byte
					_, err = io.ReadFull(clientConn, b[:])
				}
				cliDone <- err
			}()

			select {
			case <-gate.triggered:
			case <-time.After(2 * time.Second):
				t.Fatal("server did not send HelloRetryRequest")
			}

			// While the client has not yet sent ClientHello #2, the CPU slot must be free.
			waitFor(t, "slot released on HRR", time.Second, func() bool { return len(f.handshakes) == 0 })

			// Occupy the only CPU slot before releasing ClientHello #2: the 2nd flight MUST wait.
			f.handshakes <- struct{}{}
			free := time.AfterFunc(150*time.Millisecond, func() { <-f.handshakes })
			defer free.Stop()
			start := time.Now()
			close(gate.allowRead)

			if err := <-cliDone; err != nil {
				clientConn.Close()
				t.Fatalf("client handshake failed: %v", err)
			}
			waited := time.Since(start)
			st := clientConn.ConnectionState()
			clientConn.Close()
			if !<-srvDone {
				t.Fatal("server handshake returned false")
			}
			if st.Version != tls.VersionTLS13 {
				t.Fatalf("version = %x, want TLS 1.3", st.Version)
			}
			if st.DidResume != tc.wantResume {
				t.Fatalf("DidResume = %v, want %v", st.DidResume, tc.wantResume)
			}
			if waited < 140*time.Millisecond {
				t.Fatalf("post-HRR flight bypassed MaxHandshakes slot (completed in %v)", waited)
			}
			waitFor(t, "all slots returned", time.Second, func() bool {
				return len(f.handshakes) == 0 && len(f.pendingHandshakes) == 0
			})
		})
	}
}

// TLS 1.2 full handshakes must also release the CPU slot while waiting for ClientKeyExchange
// and re-acquire it before executing processClientKeyExchange.
func TestTLS12ClientKeyExchangeGatedByMaxHandshakes(t *testing.T) {
	f, r, pool := newTestTLSRoute(t, Config{MaxHandshakes: 1, MaxPendingHandshakes: 8}, 5*time.Second)

	cli, srv := memPipe()
	gate := &flightGateConn{
		Conn:      srv,
		trigger:   isTLS12ServerHelloDoneFlight,
		triggered: make(chan struct{}),
		allowRead: make(chan struct{}),
	}
	srvDone := make(chan bool, 1)
	go func() {
		sconn, ok := r.handshake(gate)
		if ok {
			_, _ = io.WriteString(sconn, "z")
			sconn.Close()
		} else {
			gate.Close()
		}
		srvDone <- ok
	}()

	clientConn := tls.Client(cli, &tls.Config{
		RootCAs:    pool,
		ServerName: "127.0.0.1",
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS12,
	})
	cliDone := make(chan error, 1)
	go func() {
		err := clientConn.Handshake()
		if err == nil {
			var b [1]byte
			_, err = io.ReadFull(clientConn, b[:])
		}
		cliDone <- err
	}()

	select {
	case <-gate.triggered:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not send TLS 1.2 ServerHelloDone flight")
	}
	waitFor(t, "slot released on ServerHelloDone", time.Second, func() bool { return len(f.handshakes) == 0 })

	f.handshakes <- struct{}{}
	free := time.AfterFunc(150*time.Millisecond, func() { <-f.handshakes })
	defer free.Stop()
	start := time.Now()
	close(gate.allowRead)

	if err := <-cliDone; err != nil {
		clientConn.Close()
		t.Fatalf("TLS 1.2 client handshake failed: %v", err)
	}
	waited := time.Since(start)
	ver := clientConn.ConnectionState().Version
	clientConn.Close()
	if !<-srvDone {
		t.Fatal("TLS 1.2 server handshake returned false")
	}
	if ver != tls.VersionTLS12 {
		t.Fatalf("version = %x, want TLS 1.2", ver)
	}
	if waited < 140*time.Millisecond {
		t.Fatalf("TLS 1.2 ClientKeyExchange bypassed MaxHandshakes slot (completed in %v)", waited)
	}
	waitFor(t, "all slots returned", time.Second, func() bool {
		return len(f.handshakes) == 0 && len(f.pendingHandshakes) == 0
	})
}

// Slow curves (P-384, P-521) are refused so attackers cannot amplify server key-exchange CPU,
// while fast curves (X25519MLKEM768, X25519, CurveP256) remain supported.
func TestTLSCurvePreferencesRejectsSlowCurves(t *testing.T) {
	_, r, pool := newTestTLSRoute(t, Config{MaxHandshakes: 4, MaxPendingHandshakes: 8}, 5*time.Second)

	for _, tc := range []struct {
		name    string
		curve   tls.CurveID
		wantOK  bool
		version uint16
	}{
		{name: "X25519MLKEM768", curve: tls.X25519MLKEM768, wantOK: true, version: tls.VersionTLS13},
		{name: "X25519", curve: tls.X25519, wantOK: true, version: tls.VersionTLS13},
		{name: "CurveP256", curve: tls.CurveP256, wantOK: true, version: tls.VersionTLS13},
		{name: "CurveP384_rejected", curve: tls.CurveP384, wantOK: false, version: tls.VersionTLS13},
		{name: "CurveP521_rejected", curve: tls.CurveP521, wantOK: false, version: tls.VersionTLS13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli, srv := memPipe()
			srvDone := make(chan bool, 1)
			go func() {
				sconn, ok := r.handshake(srv)
				if ok {
					sconn.Close()
				} else {
					srv.Close()
				}
				srvDone <- ok
			}()
			c := tls.Client(cli, &tls.Config{
				RootCAs:          pool,
				ServerName:       "127.0.0.1",
				MinVersion:       tc.version,
				MaxVersion:       tc.version,
				CurvePreferences: []tls.CurveID{tc.curve},
			})
			err := c.Handshake()
			c.Close()
			ok := <-srvDone
			if tc.wantOK && (err != nil || !ok) {
				t.Fatalf("curve %v failed: err=%v serverOK=%v", tc.curve, err, ok)
			}
			if !tc.wantOK && (err == nil || ok) {
				t.Fatalf("slow curve %v was unexpectedly accepted", tc.curve)
			}
		})
	}
}
