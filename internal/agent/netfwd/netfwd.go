// Package netfwd is the agent's native TCP forwarder (docs/ARCHITECTURE.md §11, "East-west
// traffic and isolation", and §16b). It replaces the HAProxy containers Berth used to run for
// east-west traffic (the per-environment "envproxy") and in front of replicated Redis.
//
// Every route listens on one address (an environment's virtual IP and a service port, bound to
// the environment's bridge) and forwards each connection, unparsed, to a backend:
//
//   - an ordinary service: any reachable backend, round robin, a failed dial moving on to the
//     next one (what HAProxy's retries and redispatch did);
//   - a replicated Redis: the member that answers ROLE with "master" on a persistent probe
//     connection. A member that stops being the master, or stops answering, has its client
//     sessions closed (HAProxy's on-marked-down shutdown-sessions). With no master, a new
//     connection waits a bounded time for one, then is closed.
//
// Idleness never ends a connection: there are no idle deadlines. Dead peers are found by TCP
// keepalive on both legs and TCP_USER_TIMEOUT. Bytes move between the two *net.TCPConn with
// io.Copy, which splices in the kernel; a half-closed connection keeps its other direction for
// a bounded time.
package netfwd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Timing tunes the forwarder; zero values take the defaults noted.
type Timing struct {
	KeepAliveIdle     time.Duration // 30 s
	KeepAliveInterval time.Duration // 10 s
	KeepAliveCount    int           // 3
	// UserTimeout bounds unacknowledged data on both legs (TCP_USER_TIMEOUT), 60 s.
	UserTimeout time.Duration
	DialTimeout time.Duration // 2 s, per backend
	// FinTimeout bounds the inactivity of the direction left open after the other one ended
	// with a FIN (HAProxy's client-fin/server-fin), 30 s.
	FinTimeout time.Duration
	// Hold is how long a new Redis connection waits while no member is the master, 5 s.
	Hold          time.Duration
	ProbeInterval time.Duration // Redis ROLE probes, 250 ms
	ProbeTimeout  time.Duration // one probe exchange, 3 s
	// ProbeFall consecutive failed probes mark a member down (a ROLE reply that is not
	// "master" counts at once), 2.
	ProbeFall int
	// DownFor is how long a backend whose dial failed is tried last, 3 s.
	DownFor time.Duration
	// HandoffWait bounds each wait of Handoff: for connections still being dialled, then for
	// sessions to pause (a session whose peer stopped reading cannot), 5 s.
	HandoffWait time.Duration
}

func (t *Timing) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&t.KeepAliveIdle, 30*time.Second)
	set(&t.KeepAliveInterval, 10*time.Second)
	if t.KeepAliveCount <= 0 {
		t.KeepAliveCount = 3
	}
	set(&t.UserTimeout, 60*time.Second)
	set(&t.DialTimeout, 2*time.Second)
	set(&t.FinTimeout, 30*time.Second)
	set(&t.Hold, 5*time.Second)
	set(&t.ProbeInterval, 250*time.Millisecond)
	set(&t.ProbeTimeout, 3*time.Second)
	if t.ProbeFall <= 0 {
		t.ProbeFall = 2
	}
	set(&t.DownFor, 3*time.Second)
	set(&t.HandoffWait, 5*time.Second)
}

// Config wires a Forwarder.
type Config struct {
	Timing Timing
	Log    *slog.Logger
	// Rewrite maps a listed backend to the address to dial (a container on this node is dialled
	// on its bridge address, skipping the published port's NAT). nil: as listed.
	Rewrite func(netip.AddrPort) netip.AddrPort
	// Listen opens a route's listener (tests, socket handover). nil: TCP on spec.Listen, bound to
	// spec.Device.
	Listen func(spec RouteSpec) (net.Listener, error)
	// MaxConns bounds one route's open client connections (default 20000, HAProxy's maxconn).
	MaxConns int
	// MaxHandshakes bounds the TLS server flights (key exchange and signature) being computed
	// at once across every TLS route (default 64): a flood of handshakes costs a bounded amount
	// of CPU; the others wait for a slot within their handshake timeout.
	MaxHandshakes int
	// MaxPendingHandshakes bounds total concurrent TLS handshakes in flight across every TLS
	// route (default 512, or MaxHandshakes if larger): excess sockets are rejected immediately
	// instead of piling up in pre-ClientHello state up to MaxConns.
	MaxPendingHandshakes int
}

// RouteSpec is one listener and where it forwards.
type RouteSpec struct {
	// Key names the route across applies ("<env>|<alias>|<port>").
	Key string
	// Env is the environment the route belongs to (logs, metrics).
	Env string
	// Listen is the virtual IP and port clients dial.
	Listen netip.AddrPort
	// Device is the bridge the listener is bound to; "" leaves it unbound (tests).
	Device string
	// DeviceIndex is Device's interface index when the agent looked it up (0: unknown). A
	// bridge removed and recreated under the same name (Docker names it after the network) gets
	// a new index, and a listener bound to the old one never sees a packet again: a changed
	// index reopens the listener.
	DeviceIndex int `json:",omitempty"`
	// Backends are dialled in round-robin order (ordinary services).
	Backends []netip.AddrPort
	// Near are the Backends in the client's region: they are dialled first, round robin, and the
	// others only after every one of them failed or is marked down. Empty: all are equal.
	Near []netip.AddrPort `json:",omitempty"`
	// Balance selects the backend balancing policy for non-Redis routes: "" or "round_robin"
	// (default) or "least_conn" (prefer backend with fewest active forwarded connections).
	Balance string `json:",omitempty"`
	// ProxyProtocolV2, when true, writes a HAProxy PROXY protocol v2 binary header to the
	// backend carrying the accepted client's source/destination address and port before copying.
	ProxyProtocolV2 bool `json:",omitempty"`
	// MaxConns overrides Config.MaxConns for this route when > 0.
	MaxConns int `json:",omitempty"`
	// CloseSessionsOnRemove closes established sessions immediately when the route is removed
	// or closed (used for public TCP forwarded ports so deleting/closing a port terminates
	// active plaintext sessions while rolling backend updates still drain gracefully).
	CloseSessionsOnRemove bool `json:",omitempty"`
	// Redis, when set, makes the route follow the member reporting role:master instead.
	Redis *RedisSpec
	// TLS, when set, terminates TLS on the listener (a database's external port, §14): clients
	// complete a handshake with its certificate before anything is forwarded, and the backend
	// leg is plaintext. Such a route's sessions are never handed over (their TLS state lives in
	// this process), only its listener.
	TLS *TLSSpec `json:"tls,omitempty"`
}

// RedisSpec is a replicated Redis route.
type RedisSpec struct {
	// Members in the panel's order (recorded primary first).
	Members []netip.AddrPort
	// User and Password authenticate the probes (a ROLE/PING-only ACL user). Memory only: they
	// never reach the handoff state.
	User     string `json:"-"`
	Password string `json:"-"`
	// Primary is the member the panel records as the primary: used only while no probe has
	// answered yet (start-up, missing credentials), never against a probe's answer.
	Primary netip.AddrPort
	// Reader makes the route the read-only entry (RedisRoute.read_members): a new connection
	// goes to the first member, in the panel's order, that answered ROLE as a replica with its
	// replication link up, and to the master only while there is none. Reads are harmless on any
	// member, so sessions are closed only when their member stops answering, loses its link or
	// leaves the list, never because a nearer replica came back.
	Reader bool
}

func (s RouteSpec) validate() error {
	if s.Key == "" || !s.Listen.IsValid() || s.Listen.Port() == 0 {
		return fmt.Errorf("netfwd: route %q: invalid listen address", s.Key)
	}
	if s.Redis == nil && len(s.Backends) == 0 {
		return fmt.Errorf("netfwd: route %q: no backends", s.Key)
	}
	if s.Redis != nil && len(s.Redis.Members) == 0 {
		return fmt.Errorf("netfwd: route %q: no members", s.Key)
	}
	if s.TLS != nil && s.Device != "" {
		return fmt.Errorf("netfwd: route %q: a TLS route is not bound to a bridge", s.Key)
	}
	if s.Balance != "" && s.Balance != "round_robin" && s.Balance != "least_conn" {
		return fmt.Errorf("netfwd: route %q: invalid balance %q", s.Key, s.Balance)
	}
	if s.MaxConns < 0 {
		return fmt.Errorf("netfwd: route %q: negative max_conns %d", s.Key, s.MaxConns)
	}
	for _, b := range append(append([]netip.AddrPort(nil), s.Backends...), redisMembers(s.Redis)...) {
		if !b.IsValid() || b.Port() == 0 || b.Addr().IsUnspecified() {
			return fmt.Errorf("netfwd: route %q: invalid backend", s.Key)
		}
	}
	return nil
}

func redisMembers(r *RedisSpec) []netip.AddrPort {
	if r == nil {
		return nil
	}
	return r.Members
}

// Forwarder serves routes. It is safe for concurrent use.
type Forwarder struct {
	cfg Config
	t   Timing

	mu     sync.Mutex
	routes map[string]*route // key
	closed bool

	handshakes        chan struct{} // TLS crypto-flight concurrency slots (MaxHandshakes)
	pendingHandshakes chan struct{} // total concurrent TLS handshakes in flight (MaxPendingHandshakes)
}

// New builds a Forwarder; Apply starts serving.
func New(cfg Config) *Forwarder {
	cfg.Timing.defaults()
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = 20000
	}
	if cfg.MaxHandshakes <= 0 {
		cfg.MaxHandshakes = 64
	}
	if cfg.MaxPendingHandshakes <= 0 {
		cfg.MaxPendingHandshakes = max(512, cfg.MaxHandshakes)
	}
	return &Forwarder{
		cfg:               cfg,
		t:                 cfg.Timing,
		routes:            map[string]*route{},
		handshakes:        make(chan struct{}, cfg.MaxHandshakes),
		pendingHandshakes: make(chan struct{}, cfg.MaxPendingHandshakes),
	}
}

// Apply replaces the route set. Listeners of unchanged routes stay open; a route whose backends
// changed keeps its listener and its sessions. A removed ordinary route closes its listener and
// leaves its sessions to end on their own; a removed Redis route closes its sessions too (no
// probe follows the master for them any more). Routes that could not listen are reported and
// the others are served.
func (f *Forwarder) Apply(specs []RouteSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return errors.New("netfwd: closed")
	}
	want := map[string]RouteSpec{}
	listen := map[netip.AddrPort]string{}
	var errs []error
	for _, s := range specs {
		if err := s.validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		if k, dup := listen[s.Listen]; dup {
			errs = append(errs, fmt.Errorf("netfwd: routes %q and %q listen on %s", k, s.Key, s.Listen))
			continue
		}
		listen[s.Listen] = s.Key
		want[s.Key] = s
	}
	for k, r := range f.routes {
		s, ok := want[k]
		if ok && s.Listen == r.spec().Listen && s.Device == r.spec().Device && r.onDevice(s.DeviceIndex) && (s.Redis != nil) == (r.redis != nil) && (s.TLS != nil) == (r.tls != nil) && (s.TLS == nil || s.TLS.Postgres == r.tls.postgres) {
			continue
		}
		// Ordinary sessions keep going to the backend they reached; a Redis session loses the
		// probe that would close it on a demotion, so it is closed now, and so is a TLS session
		// or a public TCP port whose CloseSessionsOnRemove flag is set (a closed external port
		// must not keep serving).
		r.close(r.redis != nil || r.tls != nil || r.spec().CloseSessionsOnRemove)
		delete(f.routes, k)
	}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := want[k]
		if r := f.routes[k]; r != nil {
			if err := r.update(s); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		r, err := f.open(s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		f.routes[k] = r
	}
	return errors.Join(errs...)
}

// Close stops every route and closes every session.
func (f *Forwarder) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for k, r := range f.routes {
		r.close(true)
		delete(f.routes, k)
	}
}

// RouteStats is a route's counters.
type RouteStats struct {
	Key         string
	Active      int64
	Accepted    int64
	DialErrors  int64
	Refused     int64 // no backend, no master within Hold, or over MaxConns
	Master      string
	MasterKnown bool
	// TLS routes: handshakes that failed or timed out, and whether a certificate is loaded.
	HandshakeErrors int64
	TLSReady        bool
}

// Stats lists the routes' counters, sorted by key.
func (f *Forwarder) Stats() []RouteStats {
	f.mu.Lock()
	rs := make([]*route, 0, len(f.routes))
	for _, r := range f.routes {
		rs = append(rs, r)
	}
	f.mu.Unlock()
	out := make([]RouteStats, 0, len(rs))
	for _, r := range rs {
		st := RouteStats{Key: r.key, Active: r.active.Load(), Accepted: r.accepted.Load(), DialErrors: r.dialErrors.Load(), Refused: r.refused.Load(),
			HandshakeErrors: r.handshakeErrors.Load()}
		if r.tls != nil {
			st.TLSReady = r.tls.cert.Load() != nil
		}
		if g := r.redis; g != nil {
			if m := g.current(); m != nil {
				st.Master, st.MasterKnown = m.addr.String(), true
			}
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (f *Forwarder) keepAlive() net.KeepAliveConfig {
	return net.KeepAliveConfig{Enable: true, Idle: f.t.KeepAliveIdle, Interval: f.t.KeepAliveInterval, Count: f.t.KeepAliveCount}
}

func (f *Forwarder) listen(s RouteSpec) (net.Listener, error) {
	if f.cfg.Listen != nil {
		return f.cfg.Listen(s)
	}
	lc := net.ListenConfig{
		KeepAliveConfig: f.keepAlive(),
		Control: func(_, _ string, c syscall.RawConn) error {
			if err := bindToDevice(c, s.Device); err != nil {
				return err
			}
			// Accepted sockets inherit it; prepare() sets it again in case they do not.
			return setUserTimeout(c, f.t.UserTimeout)
		},
	}
	return lc.Listen(context.Background(), "tcp", listenAddr(s.Listen))
}

// listenAddr is the address string to listen on. The IPv6 wildcard (an external port's
// listener) becomes a wildcard with no address: Go then opens a dual-stack socket, or an IPv4
// one on a host booted without IPv6, where an explicit [::] fails with EAFNOSUPPORT (Docker,
// which published these ports before, binds 0.0.0.0 there). listensOn accepts either.
func listenAddr(a netip.AddrPort) string {
	if a.Addr().Is6() && a.Addr().IsUnspecified() {
		return ":" + strconv.Itoa(int(a.Port()))
	}
	return a.String()
}

// dial connects to a backend with keepalive, TCP_USER_TIMEOUT and (Go's default) TCP_NODELAY.
func (f *Forwarder) dial(ctx context.Context, addr netip.AddrPort) (*net.TCPConn, error) {
	if f.cfg.Rewrite != nil {
		addr = f.cfg.Rewrite(addr)
	}
	d := net.Dialer{
		Timeout:         f.t.DialTimeout,
		KeepAliveConfig: f.keepAlive(),
		Control: func(_, _ string, c syscall.RawConn) error {
			return setUserTimeout(c, f.t.UserTimeout)
		},
	}
	c, err := d.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return nil, err
	}
	tc, ok := c.(*net.TCPConn)
	if !ok {
		_ = c.Close()
		return nil, errors.New("netfwd: not a TCP connection")
	}
	return tc, nil
}

func (f *Forwarder) open(s RouteSpec) (*route, error) {
	var tc *tlsState
	if s.TLS != nil {
		var err error
		if tc, err = newTLSState(s); err != nil {
			return nil, err
		}
	}
	ln, err := f.listen(s)
	if err != nil {
		return nil, fmt.Errorf("netfwd: route %s: listen %s: %w", s.Key, s.Listen, err)
	}
	return f.start(s, ln, netip.AddrPort{}, tc), nil
}

// start serves s on ln. seed is a Redis master handed over by the previous process; tc is a TLS
// route's certificate state (nil: plaintext, or a TLS route restored without its key, which
// accepts nothing until Apply supplies one).
func (f *Forwarder) start(s RouteSpec, ln net.Listener, seed netip.AddrPort, tc *tlsState) *route {
	r := &route{f: f, key: s.Key, env: s.Env, ln: ln, sessions: map[*session]struct{}{}, down: map[netip.AddrPort]time.Time{}, backendConns: map[netip.AddrPort]int64{}, serveDone: make(chan struct{}), stop: make(chan struct{})}
	if s.TLS != nil && tc == nil {
		tc = &tlsState{ready: make(chan struct{}), postgres: s.TLS.Postgres}
	}
	r.tls = tc
	s.TLS = stripTLS(s.TLS)
	r.cur.Store(&s)
	if s.Redis != nil {
		r.redis = newRedisGroup(f, r, *s.Redis, seed)
	}
	go r.serve()
	return r
}

// route is one listener.
type route struct {
	f   *Forwarder
	key string
	env string
	ln  net.Listener
	cur atomic.Pointer[RouteSpec]

	redis *redisGroup // nil: ordinary service
	tls   *tlsState   // nil: plaintext

	rr atomic.Uint64

	mu           sync.Mutex
	sessions     map[*session]struct{}
	down         map[netip.AddrPort]time.Time // backend -> skipped until
	backendConns map[netip.AddrPort]int64     // backend -> active sessions (least_conn)
	closed       bool

	active, accepted, dialErrors, refused, handshakeErrors atomic.Int64

	serveDone chan struct{} // closed when serve returns
	stop      chan struct{} // closed by stopAccepting: wakes a serve still waiting for its key
	stopOnce  sync.Once
	setup     sync.WaitGroup // accepted connections not registered (or dropped) yet
}

func (r *route) spec() RouteSpec { return *r.cur.Load() }

// onDevice reports whether the listener is still bound to the interface with index want (0:
// unknown, nothing to compare). The socket's own binding is read where possible, so a listener
// restored from a process that did not record the index is checked too.
func (r *route) onDevice(want int) bool {
	if want == 0 {
		return true
	}
	if sc, ok := r.ln.(syscall.Conn); ok {
		if raw, err := sc.SyscallConn(); err == nil {
			if got, err := boundIfIndex(raw); err == nil {
				return got == want
			}
		}
	}
	have := r.spec().DeviceIndex
	return have == 0 || have == want
}

// update takes a changed spec for the same listener. A TLS route's new certificate serves the
// next handshakes; established sessions keep theirs.
func (r *route) update(s RouteSpec) error {
	var err error
	if r.tls != nil && s.TLS != nil {
		err = r.tls.set(s)
	}
	s.TLS = stripTLS(s.TLS)
	r.cur.Store(&s)
	if r.redis != nil && s.Redis != nil {
		r.redis.update(*s.Redis)
	}
	return err
}

// stopAccepting closes the listener and ends serve, including a TLS route's serve that is
// still waiting for a certificate (it never reaches Accept, so closing the listener alone
// would not wake it).
func (r *route) stopAccepting() {
	_ = r.ln.Close()
	r.stopOnce.Do(func() { close(r.stop) })
}

// close stops accepting. With sessions, every open connection is closed as well.
func (r *route) close(sessions bool) {
	r.stopAccepting()
	if r.redis != nil {
		r.redis.stop()
	}
	r.mu.Lock()
	r.closed = true
	var ss []*session
	if sessions {
		for s := range r.sessions {
			ss = append(ss, s)
		}
	}
	r.mu.Unlock()
	for _, s := range ss {
		s.close()
	}
}

func (r *route) serve() {
	defer close(r.serveDone)
	if r.tls != nil && !r.tls.wait(r.stop) {
		return
	}
	for {
		c, err := r.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			r.f.cfg.Log.Warn("forwarder accept", "route", r.key, "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		r.setup.Add(1)
		go r.handle(c)
	}
}

func (r *route) handle(c net.Conn) {
	setupDone := sync.OnceFunc(r.setup.Done)
	defer setupDone()
	r.accepted.Add(1)
	client, ok := c.(*net.TCPConn)
	if !ok {
		_ = c.Close()
		return
	}
	spec := r.spec()
	maxConns := spec.MaxConns
	if maxConns <= 0 {
		maxConns = r.f.cfg.MaxConns
	}
	if n := r.active.Add(1); n > int64(maxConns) {
		r.active.Add(-1)
		r.refused.Add(1)
		_ = client.Close()
		return
	}
	defer r.active.Add(-1)
	// A listener handed over by the previous process has no keepalive configuration of its own.
	_ = client.SetKeepAliveConfig(r.f.keepAlive())
	if raw, err := client.SyscallConn(); err == nil {
		_ = setUserTimeout(raw, r.f.t.UserTimeout)
	}
	var front halfConn = client
	if r.tls != nil {
		tc, ok := r.handshake(client)
		if !ok {
			r.handshakeErrors.Add(1)
			_ = client.Close()
			return
		}
		front = tc
	}
	var (
		server *net.TCPConn
		picked netip.AddrPort
		m      *member
	)
	if r.redis != nil {
		server, m = r.redis.connect()
	} else {
		server, picked = r.dialAny()
	}
	if server == nil {
		r.refused.Add(1)
		_ = front.Close()
		return
	}
	if spec.ProxyProtocolV2 {
		var src, dst netip.AddrPort
		if a, ok := client.RemoteAddr().(*net.TCPAddr); ok {
			src = a.AddrPort()
		}
		if a, ok := client.LocalAddr().(*net.TCPAddr); ok {
			dst = a.AddrPort()
		}
		_ = server.SetWriteDeadline(time.Now().Add(r.f.t.DialTimeout))
		err := WriteProxyV2(server, src, dst)
		_ = server.SetWriteDeadline(time.Time{})
		if err != nil {
			r.dialErrors.Add(1)
			r.refused.Add(1)
			r.f.cfg.Log.Debug("forwarder proxy protocol v2 write", "route", r.key, "err", err)
			_ = server.Close()
			_ = front.Close()
			return
		}
	}
	s := newSession(front, server, m)
	s.backend = picked
	if !r.register(s) {
		setupDone()
		s.close()
		return
	}
	setupDone()
	r.run(s)
}

// run copies s until it ends, then forgets and closes it; a session Handoff paused is left
// open for Handoff.
func (r *route) run(s *session) {
	paused := s.run(r.f.t.FinTimeout)
	close(s.halted)
	if paused {
		return
	}
	r.unregister(s)
	s.close()
}

// dialAny tries every backend once: first the near ones that are not marked down, then the
// others that are not, then the ones whose last dial failed (near first). Within each group it
// starts at the next in round-robin order, or orders by fewest active sessions when Balance is
// "least_conn" (breaking ties via round-robin).
func (r *route) dialAny() (*net.TCPConn, netip.AddrPort) {
	spec := r.spec()
	bs := spec.Backends
	if len(bs) == 0 {
		return nil, netip.AddrPort{}
	}
	turn := int(r.rr.Add(1) - 1)
	now := time.Now()
	leastConn := spec.Balance == "least_conn"
	var nearUp, farUp, nearDown, farDown []netip.AddrPort
	var counts map[netip.AddrPort]int64
	if leastConn {
		counts = make(map[netip.AddrPort]int64, len(bs))
	}
	r.mu.Lock()
	for _, b := range bs {
		if leastConn {
			counts[b] = r.backendConns[b]
		}
		near := slices.Contains(spec.Near, b)
		down := false
		if until, ok := r.down[b]; ok && now.Before(until) {
			down = true
		}
		switch {
		case near && !down:
			nearUp = append(nearUp, b)
		case !near && !down:
			farUp = append(farUp, b)
		case near:
			nearDown = append(nearDown, b)
		default:
			farDown = append(farDown, b)
		}
	}
	r.mu.Unlock()
	// Rotate each group by its own length: a start taken over all backends would hand the near
	// ones uneven shares ([far far far n1 n2] would send n1 four of five connections).
	orderGroup := func(g []netip.AddrPort) []netip.AddrPort {
		if len(g) < 2 {
			return g
		}
		k := turn % len(g)
		g = slices.Concat(g[k:], g[:k])
		if leastConn {
			sort.SliceStable(g, func(i, j int) bool {
				return counts[g[i]] < counts[g[j]]
			})
		}
		return g
	}
	nearUp, farUp, nearDown, farDown = orderGroup(nearUp), orderGroup(farUp), orderGroup(nearDown), orderGroup(farDown)
	order := slices.Concat(nearUp, farUp, nearDown, farDown)
	for _, b := range order {
		c, err := r.f.dial(context.Background(), b)
		if err == nil {
			r.mu.Lock()
			delete(r.down, b)
			r.mu.Unlock()
			return c, b
		}
		r.dialErrors.Add(1)
		r.f.cfg.Log.Debug("forwarder dial", "route", r.key, "backend", b.String(), "err", err)
		r.mu.Lock()
		r.down[b] = time.Now().Add(r.f.t.DownFor)
		r.mu.Unlock()
	}
	return nil, netip.AddrPort{}
}

func (r *route) register(s *session) bool {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return false
	}
	r.sessions[s] = struct{}{}
	if s.backend.IsValid() {
		r.backendConns[s.backend]++
	}
	r.mu.Unlock()
	if r.redis != nil && s.member != nil && !r.redis.register(s) {
		// The master changed between the dial and now: the session never runs, so it must not
		// stay listed (Handoff waits for every listed session to halt).
		r.mu.Lock()
		delete(r.sessions, s)
		if s.backend.IsValid() {
			if n := r.backendConns[s.backend] - 1; n > 0 {
				r.backendConns[s.backend] = n
			} else {
				delete(r.backendConns, s.backend)
			}
		}
		r.mu.Unlock()
		close(s.halted)
		return false
	}
	return true
}

func (r *route) unregister(s *session) {
	r.mu.Lock()
	delete(r.sessions, s)
	if s.backend.IsValid() {
		if n := r.backendConns[s.backend] - 1; n > 0 {
			r.backendConns[s.backend] = n
		} else {
			delete(r.backendConns, s.backend)
		}
	}
	r.mu.Unlock()
	if r.redis != nil && s.member != nil {
		r.redis.unregister(s)
	}
}

// halfConn is one leg of a session: a TCP connection, or the TLS connection over one.
type halfConn interface {
	net.Conn
	CloseWrite() error
}

// session is one forwarded connection.
type session struct {
	client  halfConn // *net.TCPConn, or *tls.Conn on a TLS route
	server  *net.TCPConn
	backend netip.AddrPort // ordinary route: backend chosen by dialAny
	member  *member        // Redis: the member it was sent to
	halted  chan struct{}  // closed when its copying stopped
	once    sync.Once

	mu sync.Mutex
	// upDone: the client's FIN was passed on to the server (client->server ended);
	// downDone: the other way round. closing: either one, so the rest is bounded by fin.
	upDone, downDone, closing bool
	handoff                   bool // Handoff is pausing the copy
	closed                    bool
}

func newSession(client halfConn, server *net.TCPConn, m *member) *session {
	return &session{client: client, server: server, member: m, halted: make(chan struct{})}
}

func (s *session) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.once.Do(func() {
		_ = s.client.Close()
		_ = s.server.Close()
	})
}

var errPaused = errors.New("netfwd: paused for handoff")

// run copies both directions until both ended, or one failed. A direction that ends with a
// FIN is passed on as a FIN (CloseWrite); the other keeps going while it moves data at least
// every fin, as HAProxy's client-fin/server-fin did. No other deadline exists: an idle
// connection is never closed here. An error in either direction closes both at once.
//
// Handoff interrupts both directions with an expired read deadline; run then returns true and
// leaves the session open. No byte is lost or repeated: io.Copy between two TCP connections
// splices (Go's poll.Splice) and only its read side, splice(socket -> pipe), waits on the read
// deadline; whatever it moved into the pipe is written out completely (splicePump ignores read
// deadlines) before the next read observes the deadline. The fallback, a userspace copy,
// likewise writes what one Read returned before it looks at the error. Nothing ever sets a
// write deadline here.
func (s *session) run(fin time.Duration) (paused bool) {
	half := func(dst, src halfConn, done *bool) error {
		for {
			n, err := io.Copy(dst, src)
			s.mu.Lock()
			if err == nil {
				// src sent a FIN: pass it on and bound what is left of the other direction,
				// whose source is dst.
				_ = dst.CloseWrite()
				*done, s.closing = true, true
				if !s.handoff {
					_ = dst.SetReadDeadline(time.Now().Add(fin))
				}
				s.mu.Unlock()
				return nil
			}
			var ne net.Error
			timeout := errors.As(err, &ne) && ne.Timeout()
			if timeout && s.handoff {
				s.mu.Unlock()
				return errPaused
			}
			if timeout && s.closing && n > 0 {
				_ = src.SetReadDeadline(time.Now().Add(fin))
				s.mu.Unlock()
				continue
			}
			s.mu.Unlock()
			s.close()
			return err
		}
	}
	s.mu.Lock()
	up, down := !s.upDone, !s.downDone
	s.mu.Unlock()
	var upErr, downErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		if up {
			upErr = half(s.server, s.client, &s.upDone)
		}
	}()
	if down {
		downErr = half(s.client, s.server, &s.downDone)
	}
	<-done
	return errors.Is(upErr, errPaused) || errors.Is(downErr, errPaused)
}

// pause makes run return soon without closing anything.
func (s *session) pause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handoff = true
	past := time.Unix(1, 0)
	_ = s.client.SetReadDeadline(past)
	_ = s.server.SetReadDeadline(past)
}
