package configsrv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// The object storage gateway (docs/ARCHITECTURE.md "Object storage gateway"): a TCP listener on
// an environment bridge's gateway address that forwards, unparsed, to the project's storage
// members. The bridge a connection arrives on names the environment, the environment names the
// member list the panel pushed (EnvStorage), and the members authenticate every request
// themselves (SigV4), so the gateway holds no credentials, terminates no TLS and rewrites
// nothing: whatever Host header the client signs is the one the member sees.
//
// A request that the chosen member never answers is not lost. Until the first byte of a
// response arrives, the client's bytes (up to s3ReplayBytes) are kept, and if the member
// fails before answering (refused, reset, closed, or marked down by the health probes) the
// connection moves to the next member and the bytes are replayed. S3 requests are
// idempotent, so a replay of one that a dying member half-processed is harmless. A request
// larger than the buffer, or a connection already answering, fails to the client as any proxy
// would, and the SDK retries it.

const (
	maxS3ConnsPerEnv = 512
	maxS3Members     = 16
	s3ReplayBytes    = 1 << 20
	s3ReplayPerEnv   = 8 << 20 // what one environment's waiting requests may keep in all
	s3DialTimeout    = 3 * time.Second
)

type s3Member struct {
	addr     netip.AddrPort
	node     string
	region   string
	service  string
	readOnly bool // a read standby: the read gateway only
}

// s3Key is a credential of a binding: the secret the panel holds for an access key that some
// member accepts or an application may still hold. It lives in memory with the rest of the
// config cache and is never logged.
type s3Key struct {
	access, secret string
	service        string // the member it is valid on; "": every member
	readOnly       bool
	binding        int
}

type s3Route struct {
	port     int
	readPort int // 0: no read gateway
	region   string
	members  []s3Member
	keys     map[string]*s3Key // by access key id
	bindings [][]*s3Key
}

func newS3Route(e *agentpb.EnvConfig) *s3Route {
	st := e.GetStorage()
	if st == nil {
		return nil
	}
	r := &s3Route{port: int(st.GetGatewayPort()), readPort: int(st.GetReadPort()), region: st.GetRegion()}
	seen := map[netip.AddrPort]bool{}
	for _, m := range st.GetMembers() {
		ap, _ := netip.ParseAddrPort(m.GetAddr()) // validated
		if seen[ap] {
			continue
		}
		seen[ap] = true
		r.members = append(r.members, s3Member{addr: ap, node: m.GetNodeId(), region: m.GetRegion(), service: m.GetServiceId(), readOnly: m.GetReadOnly()})
	}
	for i, b := range st.GetBindings() {
		var ks []*s3Key
		for _, k := range b.GetKeys() {
			if r.keys == nil {
				r.keys = map[string]*s3Key{}
			}
			if r.keys[k.GetAccessKey()] != nil {
				continue
			}
			x := &s3Key{access: k.GetAccessKey(), secret: k.GetSecretKey(), service: k.GetServiceId(), readOnly: k.GetReadOnly(), binding: i}
			r.keys[x.access] = x
			ks = append(ks, x)
		}
		r.bindings = append(r.bindings, ks)
	}
	return r
}

// keyFor is the key of in's binding the member accepts: the one of the same kind (a read-only
// key stays read-only), or on the read gateway the read-only one whatever the application
// signed with. The member's own key wins over one valid on every member.
func (r *s3Route) keyFor(in *s3Key, m s3Member, readGateway bool) *s3Key {
	want := in.readOnly || readGateway
	var any *s3Key
	for _, k := range r.bindings[in.binding] {
		if k.readOnly != want {
			continue
		}
		switch {
		case k.service != "" && k.service == m.service:
			return k
		case k.service == "":
			any = k
		}
	}
	return any
}

func (r *s3Route) has(addr string) bool {
	if r == nil {
		return false
	}
	return slices.ContainsFunc(r.members, func(m s3Member) bool { return m.addr.String() == addr })
}

const (
	maxS3Bindings    = 256
	maxS3KeysPerBind = 16
	maxS3KeyLen      = 256
)

func validS3Key(s string) bool {
	if s == "" || len(s) > maxS3KeyLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 0x7f || s[i] == '/' || s[i] == ',' {
			return false
		}
	}
	return true
}

func validateStorage(e *agentpb.EnvConfig, reserved ...int) error {
	st := e.GetStorage()
	if st == nil {
		return nil
	}
	check := func(p int32, what string) error {
		if p < 1024 || p > 65535 {
			return fmt.Errorf("config: environment %s: invalid storage %s port", e.GetEnvId(), what)
		}
		for _, r := range reserved {
			if r > 0 && int32(r) == p {
				return fmt.Errorf("config: environment %s: storage %s port is reserved", e.GetEnvId(), what)
			}
		}
		for _, d := range e.GetDatabases() {
			if d.GetPort() == p {
				return fmt.Errorf("config: environment %s: storage %s port is a database gateway port", e.GetEnvId(), what)
			}
		}
		return nil
	}
	p := st.GetGatewayPort()
	if err := check(p, "gateway"); err != nil {
		return err
	}
	if rp := st.GetReadPort(); rp != 0 {
		if err := check(rp, "read gateway"); err != nil {
			return err
		}
		if rp == p {
			return fmt.Errorf("config: environment %s: storage read port equals the gateway port", e.GetEnvId())
		}
	}
	if len(st.GetMembers()) > maxS3Members || len(st.GetRegion()) > 64 {
		return fmt.Errorf("config: environment %s: invalid storage members", e.GetEnvId())
	}
	for _, m := range st.GetMembers() {
		ap, err := netip.ParseAddrPort(m.GetAddr())
		if err != nil || ap.Port() == 0 || ap.Addr().IsUnspecified() || ap.Addr().IsMulticast() || ap.Addr().IsLinkLocalUnicast() ||
			len(m.GetNodeId()) > 128 || len(m.GetRegion()) > 64 || len(m.GetServiceId()) > 128 {
			return fmt.Errorf("config: environment %s: invalid storage member", e.GetEnvId())
		}
	}
	if len(st.GetBindings()) > maxS3Bindings {
		return fmt.Errorf("config: environment %s: too many storage bindings", e.GetEnvId())
	}
	for _, b := range st.GetBindings() {
		if len(b.GetKeys()) > maxS3KeysPerBind || len(b.GetId()) > 128 {
			return fmt.Errorf("config: environment %s: invalid storage binding", e.GetEnvId())
		}
		for _, k := range b.GetKeys() {
			// The text of a key never goes into the error.
			if !validS3Key(k.GetAccessKey()) || k.GetSecretKey() == "" || len(k.GetSecretKey()) > maxS3KeyLen || len(k.GetServiceId()) > 128 {
				return fmt.Errorf("config: environment %s: invalid storage key", e.GetEnvId())
			}
		}
	}
	return nil
}

type s3Listener struct {
	network string
	port    int
	ln      net.Listener
}

// S3GatewayPorts lists the S3 gateway ports listened on per network.
func (s *Server) S3GatewayPorts() map[string][]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[string][]int{}
	seen := map[string]bool{}
	for _, l := range s.s3Listeners {
		k := l.network + "|" + strconv.Itoa(l.port)
		if !seen[k] {
			seen[k] = true
			out[l.network] = append(out[l.network], l.port)
		}
	}
	for n := range out {
		sort.Ints(out[n])
	}
	return out
}

// GatewayPorts lists every extra gateway port listened on per network (the shared preview
// database gateways and the S3 gateway): the isolation rules let a container reach exactly
// these on its own bridge's gateway.
func (s *Server) GatewayPorts() map[string][]int {
	out := s.DatabasePorts()
	for n, ps := range s.S3GatewayPorts() {
		out[n] = append(out[n], ps...)
		sort.Ints(out[n])
	}
	return out
}

// S3Gateway reports whether the gateway serves this node (the config listener runs); Hello's
// s3_gateway.
func (s *Server) S3Gateway() bool { return s.Enabled() }

// syncS3ListenersLocked opens a listener for every (gateway, port) a cached environment needs
// and closes the others. It reports whether the set changed (the isolation rules follow it).
func (s *Server) syncS3ListenersLocked() bool {
	if s.closed {
		return false
	}
	want := map[string]s3Listener{}
	for _, e := range s.envs {
		if e.s3 == nil {
			continue
		}
		for _, gw := range s.netGWs[e.network] {
			want[net.JoinHostPort(gw, strconv.Itoa(e.s3.port))] = s3Listener{network: e.network, port: e.s3.port}
			if e.s3.readPort > 0 {
				want[net.JoinHostPort(gw, strconv.Itoa(e.s3.readPort))] = s3Listener{network: e.network, port: e.s3.readPort}
			}
		}
	}
	changed := false
	for k, l := range s.s3Listeners {
		if w, ok := want[k]; ok && w.network == l.network {
			continue
		}
		_ = l.ln.Close()
		delete(s.s3Listeners, k)
		changed = true
	}
	failed := map[string]bool{}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if s.s3Listeners[k] != nil {
			continue
		}
		w := want[k]
		ln, err := net.Listen("tcp", k)
		if err != nil {
			s.failed[w.network] = "s3 gateway: " + err.Error()
			failed[w.network] = true
			s.cfg.Log.Warn("s3 gateway listener", "network", w.network, "addr", k, "err", err)
			continue
		}
		l := &s3Listener{network: w.network, port: w.port, ln: ln}
		s.s3Listeners[k] = l
		changed = true
		go s.acceptS3(l)
	}
	for n, msg := range s.failed {
		if strings.HasPrefix(msg, "s3 gateway: ") && !failed[n] {
			delete(s.failed, n)
		}
	}
	return changed
}

func (s *Server) acceptS3(l *s3Listener) {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.cfg.Log.Warn("s3 gateway accept", "network", l.network, "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go s.proxyS3(c, l.network, l.port)
	}
}

func (s *Server) dialS3(ctx context.Context, addr string) (net.Conn, error) {
	if s.cfg.S3Dial != nil {
		return s.cfg.S3Dial(ctx, addr)
	}
	d := net.Dialer{Timeout: s3DialTimeout, KeepAliveConfig: tcpKeepAlive}
	return d.DialContext(ctx, "tcp", addr)
}

// ---- sessions ----

// s3Session is one client connection and the member it is currently attached to.
type s3Session struct {
	srv    *Server
	env    string
	client net.Conn
	read   bool        // accepted on the read gateway
	rw     *s3Rewriter // signs for the attached member (nil: bytes go as they are); wmu

	wmu sync.Mutex // serializes writes to the member against a failover's replay

	mu        sync.Mutex
	be        net.Conn
	addr      string
	buf       []byte        // what the client sent, kept until the first response byte
	keep      bool          // buf holds everything sent so far
	kept      *atomic.Int64 // bytes in the environment's replay buffers
	clientEOF bool
	closed    bool
	tried     map[string]bool

	responded atomic.Bool
	active    atomic.Int64 // unix nanos of the last byte either way
}

func (x *s3Session) touch() { x.active.Store(x.srv.cfg.Now().UnixNano()) }

// proxyS3 forwards one client connection to the best member of its environment.
func (s *Server) proxyS3(c net.Conn, network string, port int) {
	s.mu.Lock()
	id, ok := s.byNet[network]
	var r *s3Route
	if ok {
		r = s.envs[id].s3
	}
	if s.closed || r == nil || r.port != port && r.readPort != port || len(s.s3Conns[id]) >= maxS3ConnsPerEnv {
		s.mu.Unlock()
		_ = c.Close()
		return
	}
	x := &s3Session{srv: s, env: id, client: c, keep: true, tried: map[string]bool{}, read: r.readPort == port}
	x.touch()
	if s.s3Conns[id] == nil {
		s.s3Conns[id] = map[*s3Session]struct{}{}
		s.s3Kept[id] = &atomic.Int64{}
	}
	x.kept = s.s3Kept[id]
	s.s3Conns[id][x] = struct{}{}
	s.mu.Unlock()
	defer func() {
		x.close()
		s.mu.Lock()
		delete(s.s3Conns[id], x)
		if len(s.s3Conns[id]) == 0 {
			delete(s.s3Conns, id)
			delete(s.s3Kept, id)
		}
		s.mu.Unlock()
	}()
	tuneTCP(c)
	if !x.attach(nil) {
		return
	}
	go x.upstream()
	x.downstream()
}

// members are the environment's current members in this session's order of preference, minus
// those already tried by this session (and loopback addresses of other nodes).
func (x *s3Session) candidates() []s3Member {
	s := x.srv
	s.mu.RLock()
	e := s.envs[x.env]
	var r *s3Route
	if e != nil {
		r = e.s3
	}
	s.mu.RUnlock()
	if r == nil {
		return nil
	}
	var ms []s3Member
	x.mu.Lock()
	for _, m := range r.members {
		if x.tried[m.addr.String()] || m.addr.Addr().IsLoopback() && m.node != s.cfg.NodeID || m.readOnly && !x.read {
			continue
		}
		ms = append(ms, m)
	}
	x.mu.Unlock()
	if x.read {
		return orderS3Tiers(ms, s.s3State, readTier(s.cfg.NodeID, r.region), s.s3rot.Add(1))
	}
	return orderS3(ms, s.s3State, s.cfg.NodeID, r.region, s.s3rot.Add(1))
}

// attach connects the session to the first member that accepts a connection, and sends it
// replay (what the client already sent). It reports false when none does.
func (x *s3Session) attach(replay []byte) bool {
	s := x.srv
	for _, m := range x.candidates() {
		addr := m.addr.String()
		x.mu.Lock()
		if x.closed {
			x.mu.Unlock()
			return false
		}
		x.tried[addr] = true
		x.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), s3DialTimeout)
		b, err := s.dialS3(ctx, addr)
		cancel()
		if err != nil {
			s.s3DialFailed(addr)
			s.s3Count(x.env, addr).fails.Add(1)
			s.cfg.Log.Debug("s3 gateway dial", "environment", x.env, "node", m.node, "err", err)
			continue
		}
		tuneTCP(b)
		rw := newS3Rewriter(func() *s3Route { return s.s3Route(x.env) }, m, x.read)
		if len(replay) > 0 {
			out := replay
			if rw != nil {
				var refuse bool
				if out, refuse = rw.process(replay); refuse {
					_ = b.Close()
					x.refuse()
					return false
				}
			}
			_ = b.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := b.Write(out); err != nil {
				_ = b.Close()
				s.s3DialFailed(addr)
				s.s3Count(x.env, addr).fails.Add(1)
				continue
			}
			_ = b.SetWriteDeadline(time.Time{})
		}
		if !s.s3Attach(x, addr, b, rw) {
			_ = b.Close()
			continue
		}
		return true
	}
	return false
}

func (s *Server) s3Route(env string) *s3Route {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if e := s.envs[env]; e != nil {
		return e.s3
	}
	return nil
}

// refuse answers a request the read gateway does not take and ends the connection.
func (x *s3Session) refuse() {
	const body = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>This endpoint serves GET and HEAD only; send writes to BERTH_S3_ENDPOINT or BERTH_S3_INTERNAL_ENDPOINT.</Message></Error>`
	_ = x.client.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(x.client, "HTTP/1.1 403 Forbidden\r\nContent-Type: application/xml\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\nConnection: close\r\n\r\n"+body)
	x.close()
}

// s3Attach installs b as the session's backend if the environment still lists the member.
func (s *Server) s3Attach(x *s3Session, addr string, b net.Conn, rw *s3Rewriter) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e := s.envs[x.env]
	if e == nil || !e.s3.has(addr) {
		return false
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return false
	}
	if x.be != nil {
		s.s3Detach(x, x.addr)
	}
	x.be, x.addr, x.rw = b, addr, rw
	if x.clientEOF {
		closeWrite(b)
	}
	s.hmu.Lock()
	s.s3HealthLocked(addr).sessions[x] = struct{}{}
	s.hmu.Unlock()
	s.s3Count(x.env, addr).picks.Add(1)
	return true
}

func (s *Server) s3Detach(x *s3Session, addr string) {
	s.hmu.Lock()
	if h := s.s3h[addr]; h != nil {
		delete(h.sessions, x)
	}
	s.hmu.Unlock()
}

func closeWrite(c net.Conn) {
	if tc, ok := c.(interface{ CloseWrite() error }); ok {
		_ = tc.CloseWrite()
	}
}

// upstream copies the client's bytes to the current member, keeping them while a replay is
// still possible.
func (x *s3Session) upstream() {
	p := make([]byte, 32<<10)
	for {
		n, err := x.client.Read(p)
		if n > 0 {
			x.touch()
			x.wmu.Lock()
			x.mu.Lock()
			if x.keep {
				switch {
				case len(x.buf)+n > s3ReplayBytes:
					x.dropReplayLocked()
				case x.kept.Add(int64(n)) > s3ReplayPerEnv:
					x.kept.Add(-int64(n))
					x.dropReplayLocked()
				default:
					x.buf = append(x.buf, p[:n]...)
				}
			}
			be, rw := x.be, x.rw
			x.mu.Unlock()
			out := p[:n]
			var refuse bool
			if rw != nil {
				out, refuse = rw.process(out)
			}
			var werr error
			if be != nil && !refuse && len(out) > 0 {
				_, werr = be.Write(out)
			}
			x.wmu.Unlock()
			if refuse {
				x.refuse()
				return
			}
			if werr != nil {
				// The member is gone: the downstream read fails too and moves the session (or ends
				// it). Closing makes sure a half-dead connection cannot hold the write.
				_ = be.Close()
			}
		}
		if err != nil {
			x.mu.Lock()
			if errors.Is(err, io.EOF) {
				x.clientEOF = true
				if x.be != nil {
					closeWrite(x.be)
				}
				x.mu.Unlock()
				return
			}
			x.mu.Unlock()
			x.close() // the client vanished
			return
		}
	}
}

// dropReplayLocked gives the session's replay buffer back; x.mu is held.
func (x *s3Session) dropReplayLocked() {
	x.kept.Add(-int64(len(x.buf)))
	x.keep, x.buf = false, nil
}

// downstream copies the member's bytes to the client and handles failover. It returns when the
// session is over.
func (x *s3Session) downstream() {
	p := make([]byte, 32<<10)
	for {
		x.mu.Lock()
		be := x.be
		x.mu.Unlock()
		var err error
		for {
			var n int
			n, err = be.Read(p)
			if n > 0 {
				x.touch()
				if !x.responded.Load() {
					x.responded.Store(true)
					x.mu.Lock()
					x.dropReplayLocked()
					x.mu.Unlock()
				}
				if _, werr := x.client.Write(p[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				break
			}
		}
		if x.isClosed() || x.responded.Load() || !x.failover(be) {
			return
		}
	}
}

func (x *s3Session) isClosed() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.closed
}

// failover replaces the failed member with the next one and replays what the client sent.
func (x *s3Session) failover(old net.Conn) bool {
	_ = old.Close() // a blocked upstream write ends, freeing wmu
	x.wmu.Lock()
	defer x.wmu.Unlock()
	x.mu.Lock()
	if x.closed || !x.keep || x.responded.Load() {
		x.mu.Unlock()
		return false
	}
	failed := x.addr
	replay := slices.Clone(x.buf)
	x.mu.Unlock()
	x.srv.cfg.Log.Debug("s3 gateway failover", "environment", x.env, "member", failed, "replayed_bytes", len(replay))
	return x.attach(replay)
}

// dropBackend closes the connection to addr when it cannot be saved: it has not answered yet
// (the failover replays it) or it has been silent for stall.
func (x *s3Session) dropBackend(addr string, stall time.Duration, now time.Time) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.be == nil || x.addr != addr {
		return
	}
	if x.responded.Load() && now.Sub(time.Unix(0, x.active.Load())) < stall {
		return
	}
	_ = x.be.Close()
}

func (x *s3Session) close() {
	x.mu.Lock()
	if x.closed {
		x.mu.Unlock()
		return
	}
	x.closed = true
	x.dropReplayLocked()
	be, addr := x.be, x.addr
	x.mu.Unlock()
	_ = x.client.Close()
	if be != nil {
		_ = be.Close()
		x.srv.s3Detach(x, addr)
	}
}

// closeS3ConnsLocked ends the environment's connections that a new route no longer serves: all
// of them when the gateway moved or went away, else those on a member the route dropped.
func (s *Server) closeS3ConnsLocked(env string, old, cur *s3Route) {
	if old == nil {
		return
	}
	for x := range s.s3Conns[env] {
		x.mu.Lock()
		addr := x.addr
		x.mu.Unlock()
		if cur == nil || cur.port != old.port || cur.readPort != old.readPort || (len(cur.keys) > 0) != (len(old.keys) > 0) || addr != "" && !cur.has(addr) {
			x.close()
		}
	}
}

func (s *Server) closeAllS3ConnsLocked(env string) {
	for x := range s.s3Conns[env] {
		x.close()
	}
}
